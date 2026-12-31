package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/events"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
	"zoiko.io/contract-lifecycle-svc/internal/outbox"
)

// ExecutionStore is CTO directive Q11: versioned execution policies, external execution evidence and its independent
// review. It is a separate, optional interface (like LifecycleExtStore) so existing handler doubles are untouched.
type ExecutionStore interface {
	// CreateExecutionPolicy drafts a policy; if p.PolicyKey already exists this is its next policy_version.
	CreateExecutionPolicy(ctx context.Context, p *domain.ExecutionPolicy, a Audit) error
	GetExecutionPolicy(ctx context.Context, id string) (*domain.ExecutionPolicy, error)
	ListExecutionPolicies(ctx context.Context, f ExecutionPolicyFilter) ([]domain.ExecutionPolicy, error)
	// ApproveExecutionPolicy (DRAFT -> APPROVED, approver != author) and RetireExecutionPolicy honour the
	// expected_version carried by ctx; the approved policy supersedes (retires) the one it replaces.
	ApproveExecutionPolicy(ctx context.Context, id, note string, a Audit) (*domain.ExecutionPolicy, error)
	RetireExecutionPolicy(ctx context.Context, id, reason string, a Audit) (*domain.ExecutionPolicy, error)
	// ApprovedPoliciesFor returns the APPROVED policies of the contract's type x governing-law jurisdiction.
	ApprovedPoliciesFor(ctx context.Context, ct domain.ContractType, jurisdiction string) ([]domain.ExecutionPolicy, error)

	// SubmitExecutionEvidence records external execution evidence (status EXECUTION_EVIDENCE_SUBMITTED); the contract
	// is not executed. ReviewExecutionEvidence ACCEPTs (the contract records execution) or REJECTs.
	SubmitExecutionEvidence(ctx context.Context, contractID string, v *domain.ValidatedSubmission, a Audit) (*domain.ExecutionSubmission, *domain.Contract, error)
	ReviewExecutionEvidence(ctx context.Context, contractID, submissionID, decision, note string, a Audit) (*domain.ExecutionSubmission, *domain.Contract, error)
	GetExecutionSubmission(ctx context.Context, contractID, submissionID string) (*domain.ExecutionSubmission, error)
	ListExecutionSubmissions(ctx context.Context, contractID string) ([]domain.ExecutionSubmission, error)
	// GetExecutionRecord returns how the contract was executed, or nil when it has not been.
	GetExecutionRecord(ctx context.Context, contractID string) (*domain.ExecutionRecord, error)
}

var _ ExecutionStore = (*PgStore)(nil)

// ExecutionPolicyFilter narrows ListExecutionPolicies; empty fields match everything.
type ExecutionPolicyFilter struct {
	Status       string
	ContractType string
	Jurisdiction string
	PolicyKey    string
}

const execPolicyColumns = `policy_id, tenant_id, policy_key, policy_version, contract_type, jurisdiction, execution_form,
	required_formalities, alternative_evidence_required, authority_requirement, COALESCE(profile_basis_ref,''), legal_source_ref,
	TO_CHAR(effective_from,'YYYY-MM-DD'), TO_CHAR(effective_to,'YYYY-MM-DD'), status, authored_by, authored_at,
	approved_by, approved_at, approval_note, retired_by, retired_at, retirement_reason, row_version`

func scanExecPolicy(row pgx.Row) (*domain.ExecutionPolicy, error) {
	var p domain.ExecutionPolicy
	var ct, form, status string
	var forms []string
	if err := row.Scan(&p.PolicyID, &p.TenantID, &p.PolicyKey, &p.PolicyVersion, &ct, &p.Jurisdiction, &form,
		&forms, &p.AlternativeEvidenceRequired, &p.AuthorityRequirement, &p.ProfileBasisRef, &p.LegalSourceRef,
		&p.EffectiveFrom, &p.EffectiveTo, &status, &p.AuthoredBy, &p.AuthoredAt,
		&p.ApprovedBy, &p.ApprovedAt, &p.ApprovalNote, &p.RetiredBy, &p.RetiredAt, &p.RetirementReason, &p.RowVersion); err != nil {
		return nil, err
	}
	p.ContractType, p.ExecutionForm, p.Status = domain.ContractType(ct), domain.ExecutionForm(form), domain.PolicyStatus(status)
	p.RequiredFormalities = make([]domain.Formality, len(forms))
	for i, f := range forms {
		p.RequiredFormalities[i] = domain.Formality(f)
	}
	if p.AlternativeEvidenceRequired == nil {
		p.AlternativeEvidenceRequired = []string{}
	}
	return &p, nil
}

func formalityStrings(in []domain.Formality) []string {
	out := make([]string, len(in))
	for i, f := range in {
		out[i] = string(f)
	}
	return out
}

func policyErr(status int, code, msg string) error {
	return &domain.ExecutionError{Code: code, Message: msg, Status: status}
}

func (s *PgStore) emitPolicy(ctx context.Context, tx pgx.Tx, eventType string, p *domain.ExecutionPolicy, a Audit) error {
	if a.ActorID == "" {
		return fmt.Errorf("emit %s: actor is required", eventType)
	}
	id := uuid.NewString()
	rv, rvErr := eventRowVersion(ctx, tx, "execution_policies", "policy_id", p.PolicyID, p.TenantID)
	if rvErr != nil {
		return fmt.Errorf("emit event row version: %w", rvErr)
	}
	_, err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: "contract_execution_policy", AggregateID: p.PolicyID, EventType: eventType,
		TenantID: p.TenantID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
		Payload: events.Canonical(events.NewEvent(id, events.PublishParams{
			AggregateRowVersion: rv, EventType: eventType, TenantID: p.TenantID, ActorID: a.ActorID, CorrelationID: a.CorrelationID, Payload: p,
		})),
	})
	if err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	return nil
}

func (s *PgStore) CreateExecutionPolicy(ctx context.Context, p *domain.ExecutionPolicy, a Audit) error {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenant := middleware.GetTenantID(ctx)

	// A new version of an existing key must keep its contract type x jurisdiction x form: that triple is the key's meaning.
	var lastVersion int
	var ct, juris, form string
	err = tx.QueryRow(ctx, `SELECT policy_version, contract_type, jurisdiction, execution_form FROM execution_policies
		WHERE tenant_id=$1 AND policy_key=$2 ORDER BY policy_version DESC LIMIT 1 FOR UPDATE`, tenant, p.PolicyKey).Scan(&lastVersion, &ct, &juris, &form)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return err
	default:
		if ct != string(p.ContractType) || juris != p.Jurisdiction || form != string(p.ExecutionForm) {
			return policyErr(409, domain.CodeExecutionPolicyInvalid, "policy_key already names a policy for a different contract type, jurisdiction or form; use a new policy_key")
		}
	}
	p.TenantID, p.PolicyID, p.PolicyVersion = tenant, "xpol-"+uuid.NewString(), lastVersion+1
	p.Status, p.AuthoredBy, p.AuthoredAt, p.RowVersion = domain.PolicyDraft, a.ActorID, time.Now().UTC(), 1
	if p.AlternativeEvidenceRequired == nil {
		p.AlternativeEvidenceRequired = []string{}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO execution_policies (policy_id, tenant_id, policy_key, policy_version, contract_type, jurisdiction, execution_form,
			required_formalities, alternative_evidence_required, authority_requirement, profile_basis_ref, legal_source_ref,
			effective_from, effective_to, status, authored_by, authored_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NULLIF($11,''),$12,$13,$14,'DRAFT',$15,$16)`,
		p.PolicyID, p.TenantID, p.PolicyKey, p.PolicyVersion, string(p.ContractType), p.Jurisdiction, string(p.ExecutionForm),
		formalityStrings(p.RequiredFormalities), p.AlternativeEvidenceRequired, p.AuthorityRequirement, p.ProfileBasisRef, p.LegalSourceRef,
		p.EffectiveFrom, p.EffectiveTo, p.AuthoredBy, p.AuthoredAt); err != nil {
		return fmt.Errorf("insert execution policy: %w", err)
	}
	if err := s.emitPolicy(ctx, tx, "contract.execution_policy.drafted", p, a); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PgStore) GetExecutionPolicy(ctx context.Context, id string) (*domain.ExecutionPolicy, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := scanExecPolicy(tx.QueryRow(ctx, `SELECT `+execPolicyColumns+` FROM execution_policies WHERE policy_id=$1 AND tenant_id=$2`,
		id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrExecutionPolicyNotFound
	}
	return p, err
}

func (s *PgStore) ListExecutionPolicies(ctx context.Context, f ExecutionPolicyFilter) ([]domain.ExecutionPolicy, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+execPolicyColumns+` FROM execution_policies
		WHERE tenant_id=$1 AND ($2='' OR status=$2) AND ($3='' OR contract_type=$3) AND ($4='' OR jurisdiction=$4) AND ($5='' OR policy_key=$5)
		ORDER BY policy_key, policy_version`, middleware.GetTenantID(ctx), f.Status, f.ContractType, f.Jurisdiction, f.PolicyKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.ExecutionPolicy{}
	for rows.Next() {
		p, err := scanExecPolicy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func lockPolicyTx(ctx context.Context, tx pgx.Tx, id string) (*domain.ExecutionPolicy, error) {
	p, err := scanExecPolicy(tx.QueryRow(ctx, `SELECT `+execPolicyColumns+` FROM execution_policies WHERE policy_id=$1 AND tenant_id=$2 FOR UPDATE`,
		id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrExecutionPolicyNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := checkExpectedVersion(ctx, p.RowVersion); err != nil {
		return nil, err
	}
	return p, nil
}

func (s *PgStore) ApproveExecutionPolicy(ctx context.Context, id, note string, a Audit) (*domain.ExecutionPolicy, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockPolicyTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if p.Status != domain.PolicyDraft {
		return nil, policyErr(409, domain.CodePolicyNotDecidable, "only a DRAFT execution policy can be approved")
	}
	if domain.SameSubject(a.ActorID, p.AuthoredBy) {
		return nil, policyErr(403, domain.CodePolicySelfApproval, "the author of an execution policy may not approve it")
	}
	// The policy it replaces (same type x jurisdiction x form) is retired in the same transaction.
	var supersededID string
	err = tx.QueryRow(ctx, `SELECT policy_id FROM execution_policies WHERE tenant_id=$1 AND contract_type=$2 AND jurisdiction=$3
		AND execution_form=$4 AND status='APPROVED' FOR UPDATE`, p.TenantID, string(p.ContractType), p.Jurisdiction, string(p.ExecutionForm)).Scan(&supersededID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	var old *domain.ExecutionPolicy
	if supersededID != "" {
		reason := "superseded by " + p.PolicyID
		if _, err := tx.Exec(ctx, `UPDATE execution_policies SET status='RETIRED', retired_by=$1, retired_at=now(), retirement_reason=$2, updated_at=now()
			WHERE policy_id=$3 AND tenant_id=$4`, a.ActorID, reason, supersededID, p.TenantID); err != nil {
			return nil, err
		}
		if old, err = scanExecPolicy(tx.QueryRow(ctx, `SELECT `+execPolicyColumns+` FROM execution_policies WHERE policy_id=$1 AND tenant_id=$2`, supersededID, p.TenantID)); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE execution_policies SET status='APPROVED', approved_by=$1, approved_at=now(), approval_note=NULLIF($2,''), updated_at=now()
		WHERE policy_id=$3 AND tenant_id=$4`, a.ActorID, strings.TrimSpace(note), id, p.TenantID); err != nil {
		return nil, err
	}
	out, err := scanExecPolicy(tx.QueryRow(ctx, `SELECT `+execPolicyColumns+` FROM execution_policies WHERE policy_id=$1 AND tenant_id=$2`, id, p.TenantID))
	if err != nil {
		return nil, err
	}
	if old != nil {
		if err := s.emitPolicy(ctx, tx, "contract.execution_policy.retired", old, a); err != nil {
			return nil, err
		}
	}
	if err := s.emitPolicy(ctx, tx, "contract.execution_policy.approved", out, a); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

func (s *PgStore) RetireExecutionPolicy(ctx context.Context, id, reason string, a Audit) (*domain.ExecutionPolicy, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, policyErr(422, domain.CodeExecutionPolicyInvalid, "reason is required to retire an execution policy")
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockPolicyTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if p.Status == domain.PolicyRetired {
		return nil, policyErr(409, domain.CodePolicyNotDecidable, "execution policy is already RETIRED")
	}
	if _, err := tx.Exec(ctx, `UPDATE execution_policies SET status='RETIRED', retired_by=$1, retired_at=now(), retirement_reason=$2, updated_at=now()
		WHERE policy_id=$3 AND tenant_id=$4`, a.ActorID, reason, id, p.TenantID); err != nil {
		return nil, err
	}
	out, err := scanExecPolicy(tx.QueryRow(ctx, `SELECT `+execPolicyColumns+` FROM execution_policies WHERE policy_id=$1 AND tenant_id=$2`, id, p.TenantID))
	if err != nil {
		return nil, err
	}
	if err := s.emitPolicy(ctx, tx, "contract.execution_policy.retired", out, a); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

func approvedPoliciesTx(ctx context.Context, tx pgx.Tx, ct domain.ContractType, jurisdiction string) ([]domain.ExecutionPolicy, error) {
	rows, err := tx.Query(ctx, `SELECT `+execPolicyColumns+` FROM execution_policies
		WHERE tenant_id=$1 AND contract_type=$2 AND jurisdiction=$3 AND status='APPROVED' ORDER BY execution_form`,
		middleware.GetTenantID(ctx), string(ct), jurisdiction)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ExecutionPolicy
	for rows.Next() {
		p, err := scanExecPolicy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func (s *PgStore) ApprovedPoliciesFor(ctx context.Context, ct domain.ContractType, jurisdiction string) ([]domain.ExecutionPolicy, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return approvedPoliciesTx(ctx, tx, ct, jurisdiction)
}

// providerPolicyGateTx is the execution-policy check of the live-provider path (RecordExecution), made under the
// contract row lock. No APPROVED PROVIDER_ESIGN policy in force blocks; a policy whose mandatory formalities go beyond
// a signature blocks too, because the provider path can evidence only a signature and a missing provider never waives
// a formality. It returns the policy so the provenance record can cite it.
func providerPolicyGateTx(ctx context.Context, tx pgx.Tx, c *domain.Contract) (*domain.ExecutionPolicy, error) {
	policies, err := approvedPoliciesTx(ctx, tx, c.ContractType, c.Jurisdiction)
	if err != nil {
		return nil, err
	}
	res := domain.SelectPolicy(policies, c.ContractType, c.Jurisdiction, domain.FormProviderESign, time.Now().UTC().Format("2006-01-02"))
	if res.Block != nil {
		return nil, res.Block
	}
	if unmet := domain.ProviderPathUnmet(res.Policy); len(unmet) > 0 {
		return nil, &domain.ExecutionError{Code: domain.CodeExecutionFormalitiesUnmet, Status: 422, Unmet: unmet,
			Message: "the execution policy requires formalities the provider path cannot evidence (" + strings.Join(unmet, ", ") +
				"); they are never waived: record the execution through execution evidence under a policy that permits it"}
	}
	return res.Policy, nil
}

// insertExecutionRecordTx writes the (single, immutable) provenance of the contract's execution.
func insertExecutionRecordTx(ctx context.Context, tx pgx.Tx, c *domain.Contract, rec *domain.ExecutionRecord) error {
	arts, err := json.Marshal(rec.EvidenceArtefacts)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO contract_execution_records (contract_id, tenant_id, execution_method, policy_id, policy_key, policy_version,
			submission_id, evidence_artefacts, executed_on_stated, recorded_by, reviewed_by, recorded_at)
		VALUES ($1,$2,$3,$4,$5,$6,NULLIF($7,''),$8,NULLIF($9,'')::date,$10,NULLIF($11,''),$12)`,
		c.ContractID, c.TenantID, string(rec.ExecutionMethod), rec.PolicyID, rec.PolicyKey, rec.PolicyVersion,
		rec.SubmissionID, arts, rec.ExecutionDateStated, rec.RecordedBy, rec.ReviewedBy, rec.RecordedAt)
	return err
}

func (s *PgStore) GetExecutionRecord(ctx context.Context, contractID string) (*domain.ExecutionRecord, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var r domain.ExecutionRecord
	var method string
	var arts []byte
	err = tx.QueryRow(ctx, `SELECT execution_method, policy_id, policy_key, policy_version, COALESCE(submission_id,''), evidence_artefacts,
		COALESCE(TO_CHAR(executed_on_stated,'YYYY-MM-DD'),''), recorded_by, COALESCE(reviewed_by,''), recorded_at
		FROM contract_execution_records WHERE contract_id=$1 AND tenant_id=$2`, contractID, middleware.GetTenantID(ctx)).
		Scan(&method, &r.PolicyID, &r.PolicyKey, &r.PolicyVersion, &r.SubmissionID, &arts, &r.ExecutionDateStated, &r.RecordedBy, &r.ReviewedBy, &r.RecordedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.ExecutionMethod = domain.ExecutionForm(method)
	if err := json.Unmarshal(arts, &r.EvidenceArtefacts); err != nil {
		return nil, err
	}
	return &r, nil
}

// ---- submissions ----

const submissionColumns = `s.submission_id, s.contract_id, s.contract_version, s.policy_id, s.policy_key, s.policy_version, s.execution_form,
	s.status, s.evidence_artefacts, COALESCE(s.document_hash,''), s.signatories, COALESCE(s.signatory_principal_id,''),
	TO_CHAR(s.executed_on,'YYYY-MM-DD'), s.formalities_satisfied, s.alternative_evidence_satisfied, COALESCE(s.note,''),
	s.submitted_by, s.submitted_at, COALESCE(s.board_resolution_ref,''), s.authority_evaluation, r.review_id, r.decision, r.reviewed_by, r.reviewed_at, COALESCE(r.note,'')`

const submissionFrom = ` FROM contract_execution_submissions s
	LEFT JOIN contract_execution_reviews r ON r.submission_id=s.submission_id AND r.tenant_id=s.tenant_id`

func scanSubmission(row pgx.Row) (*domain.ExecutionSubmission, error) {
	var sub domain.ExecutionSubmission
	var form, status string
	var arts, sigs, evalJSON []byte
	var forms []string
	var rid, rdec, rby *string
	var rat *time.Time
	var rnote string
	if err := row.Scan(&sub.SubmissionID, &sub.ContractID, &sub.ContractVersion, &sub.PolicyID, &sub.PolicyKey, &sub.PolicyVersion, &form,
		&status, &arts, &sub.DocumentHash, &sigs, &sub.SignatoryPrincipalID, &sub.ExecutionDateStated, &forms, &sub.AlternativeEvidence,
		&sub.Note, &sub.SubmittedBy, &sub.SubmittedAt, &sub.BoardResolutionRef, &evalJSON, &rid, &rdec, &rby, &rat, &rnote); err != nil {
		return nil, err
	}
	sub.ExecutionForm, sub.Status = domain.ExecutionForm(form), domain.SubmissionStatus(status)
	if err := json.Unmarshal(arts, &sub.EvidenceArtefacts); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(sigs, &sub.Signatories); err != nil {
		return nil, err
	}
	if len(evalJSON) > 0 {
		var ev domain.AuthorityEvaluation
		if err := json.Unmarshal(evalJSON, &ev); err != nil {
			return nil, err
		}
		sub.AuthorityEvaluation = &ev
	}
	sub.FormalitiesSatisfied = make([]domain.Formality, len(forms))
	for i, f := range forms {
		sub.FormalitiesSatisfied[i] = domain.Formality(f)
	}
	if sub.AlternativeEvidence == nil {
		sub.AlternativeEvidence = []string{}
	}
	if rid != nil {
		sub.Review = &domain.ExecutionReview{ReviewID: *rid, Decision: *rdec, ReviewedBy: *rby, ReviewedAt: *rat, Note: rnote}
	}
	return &sub, nil
}

func (s *PgStore) GetExecutionSubmission(ctx context.Context, contractID, submissionID string) (*domain.ExecutionSubmission, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	sub, err := scanSubmission(tx.QueryRow(ctx, `SELECT `+submissionColumns+submissionFrom+`
		WHERE s.tenant_id=$1 AND s.contract_id=$2 AND s.submission_id=$3`, middleware.GetTenantID(ctx), contractID, submissionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrExecutionSubmissionNotFound
	}
	return sub, err
}

func (s *PgStore) ListExecutionSubmissions(ctx context.Context, contractID string) ([]domain.ExecutionSubmission, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+submissionColumns+submissionFrom+`
		WHERE s.tenant_id=$1 AND s.contract_id=$2 ORDER BY s.submitted_at, s.submission_id`, middleware.GetTenantID(ctx), contractID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.ExecutionSubmission{}
	for rows.Next() {
		sub, err := scanSubmission(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sub)
	}
	return out, rows.Err()
}

// executionPreconditionsTx are the checks both submitting and accepting evidence make under the contract row lock:
// the contract is APPROVED and unexecuted, jurisdiction is certified for EXECUTE, no deviation is open, and the
// document digest sealed at approval (if any) is the one executed.
func executionPreconditionsTx(ctx context.Context, tx pgx.Tx, c *domain.Contract, docHash string) error {
	if c.Status != domain.ContractStatusApproved || c.ExecutedAt != nil {
		return domain.ErrWrongLifecycleStatus
	}
	if err := jurisdictionGateTx(ctx, tx, c, domain.ActionExecute); err != nil {
		return err
	}
	blocking, err := countBlockingDeviations(ctx, tx, c.ContractID)
	if err != nil {
		return err
	}
	if blocking > 0 {
		return domain.ErrDeviationsUncleared
	}
	var approvedHash *string
	if err := tx.QueryRow(ctx, `SELECT approved_document_hash FROM contracts WHERE contract_id=$1 AND tenant_id=$2`,
		c.ContractID, c.TenantID).Scan(&approvedHash); err != nil {
		return err
	}
	if approvedHash != nil {
		if docHash == "" {
			return domain.ErrDocumentDigestRequired
		}
		if docHash != *approvedHash {
			return &domain.ExecutionError{Code: "document_digest_changed", Status: 409,
				Message: "the document hash in the evidence (" + docHash + ") differs from the digest sealed at approval (" + *approvedHash + "); nothing was recorded"}
		}
	}
	return nil
}

func (s *PgStore) SubmitExecutionEvidence(ctx context.Context, contractID string, v *domain.ValidatedSubmission, a Audit) (*domain.ExecutionSubmission, *domain.Contract, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := s.lockContract(ctx, tx, contractID)
	if err != nil {
		return nil, nil, err
	}
	if err := executionPreconditionsTx(ctx, tx, c, v.DocumentHash); err != nil {
		return nil, nil, err
	}
	policies, err := approvedPoliciesTx(ctx, tx, c.ContractType, c.Jurisdiction)
	if err != nil {
		return nil, nil, err
	}
	res := domain.SelectPolicy(policies, c.ContractType, c.Jurisdiction, v.Form, v.ExecutedOn)
	if res.Block != nil {
		return nil, nil, res.Block
	}
	if err := v.CheckAgainstPolicy(res.Policy); err != nil {
		return nil, nil, err
	}
	var pending int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM contract_execution_submissions WHERE tenant_id=$1 AND contract_id=$2 AND status='EXECUTION_EVIDENCE_SUBMITTED'`,
		c.TenantID, c.ContractID).Scan(&pending); err != nil {
		return nil, nil, err
	}
	if pending > 0 {
		return nil, nil, &domain.ExecutionError{Code: domain.CodeSubmissionPending, Status: 409,
			Message: "execution evidence is already awaiting independent review for this contract"}
	}

	sub := &domain.ExecutionSubmission{
		SubmissionID: "xev-" + uuid.NewString(), ContractID: c.ContractID, ContractVersion: c.Version,
		PolicyID: res.Policy.PolicyID, PolicyKey: res.Policy.PolicyKey, PolicyVersion: res.Policy.PolicyVersion,
		ExecutionForm: v.Form, Status: domain.SubmissionSubmitted, EvidenceArtefacts: v.Artefacts, DocumentHash: v.DocumentHash,
		Signatories: v.Signatories, SignatoryPrincipalID: v.SignatoryPrincipalID, ExecutionDateStated: v.ExecutedOn,
		FormalitiesSatisfied: v.Formalities, AlternativeEvidence: v.AlternativeEvidence, Note: v.Note,
		SubmittedBy: a.ActorID, SubmittedAt: time.Now().UTC(),
		BoardResolutionRef: v.BoardResolutionRef, AuthorityEvaluation: v.AuthorityEvaluation,
	}
	if sub.AlternativeEvidence == nil {
		sub.AlternativeEvidence = []string{}
	}
	if sub.Signatories == nil {
		sub.Signatories = []domain.Signatory{}
	}
	check := "VERIFIED"
	for _, art := range v.Artefacts {
		if art.Check != "VERIFIED" {
			check = "NOT_CHECKED"
		}
	}
	arts, _ := json.Marshal(sub.EvidenceArtefacts)
	sigs, _ := json.Marshal(sub.Signatories)
	var evalJSON []byte
	if sub.AuthorityEvaluation != nil {
		evalJSON, _ = json.Marshal(sub.AuthorityEvaluation)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO contract_execution_submissions (submission_id, tenant_id, contract_id, legal_entity_id, contract_version, policy_id,
			policy_key, policy_version, execution_form, evidence_artefacts, document_hash, signatories, signatory_principal_id, executed_on,
			formalities_satisfied, alternative_evidence_satisfied, evidence_check, note, submitted_by, submitted_at,
			board_resolution_ref, authority_evaluation)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NULLIF($11,''),$12,NULLIF($13,''),$14,$15,$16,$17,NULLIF($18,''),$19,$20,NULLIF($21,''),$22)`,
		sub.SubmissionID, c.TenantID, c.ContractID, c.LegalEntityID, sub.ContractVersion, sub.PolicyID, sub.PolicyKey, sub.PolicyVersion,
		string(sub.ExecutionForm), arts, sub.DocumentHash, sigs, sub.SignatoryPrincipalID, sub.ExecutionDateStated,
		formalityStrings(sub.FormalitiesSatisfied), sub.AlternativeEvidence, check, sub.Note, sub.SubmittedBy, sub.SubmittedAt, sub.BoardResolutionRef, evalJSON); err != nil {
		if isUniqueViolation(err) {
			return nil, nil, &domain.ExecutionError{Code: domain.CodeSubmissionPending, Status: 409, Message: "execution evidence is already awaiting independent review for this contract"}
		}
		return nil, nil, fmt.Errorf("insert execution submission: %w", err)
	}
	// The contract's own state changed (evidence is now pending), so its row_version moves: a concurrent command that
	// read the contract before this submission is refused with version_conflict.
	if _, err := tx.Exec(ctx, `UPDATE contracts SET updated_at=now() WHERE contract_id=$1 AND tenant_id=$2`, c.ContractID, c.TenantID); err != nil {
		return nil, nil, err
	}
	if err := s.emitFact(ctx, tx, "contract.execution_evidence.submitted", c, a, sub); err != nil {
		return nil, nil, err
	}
	if err := s.commitContract(ctx, tx, c); err != nil {
		return nil, nil, err
	}
	return sub, c, nil
}

func (s *PgStore) ReviewExecutionEvidence(ctx context.Context, contractID, submissionID, decision, note string, a Audit) (*domain.ExecutionSubmission, *domain.Contract, error) {
	note = strings.TrimSpace(note)
	if decision != "ACCEPT" && decision != "REJECT" {
		return nil, nil, &domain.ExecutionError{Code: domain.CodeExecutionEvidenceInvalid, Status: 400, Message: "decision must be ACCEPT or REJECT"}
	}
	if decision == "REJECT" && note == "" {
		return nil, nil, &domain.ExecutionError{Code: domain.CodeExecutionEvidenceInvalid, Status: 400, Message: "a note is required to reject execution evidence"}
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := s.lockContract(ctx, tx, contractID)
	if err != nil {
		return nil, nil, err
	}
	sub, err := scanSubmission(tx.QueryRow(ctx, `SELECT `+submissionColumns+submissionFrom+`
		WHERE s.tenant_id=$1 AND s.contract_id=$2 AND s.submission_id=$3 FOR UPDATE OF s`, c.TenantID, contractID, submissionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, domain.ErrExecutionSubmissionNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	if sub.Status != domain.SubmissionSubmitted {
		return nil, nil, &domain.ExecutionError{Code: domain.CodeSubmissionNotPending, Status: 409, Message: "this execution evidence has already been reviewed"}
	}
	// Independence is by subject identity (X-Principal-Id), never by role: not the submitter, not the platform signatory
	// and not any platform principal named among the signatories.
	independent := !domain.SameSubject(a.ActorID, sub.SubmittedBy) && !domain.SameSubject(a.ActorID, sub.SignatoryPrincipalID)
	for _, sg := range sub.Signatories {
		if domain.SameSubject(a.ActorID, sg.PrincipalID) {
			independent = false
		}
	}
	if !independent {
		return nil, nil, &domain.ExecutionError{Code: domain.CodeReviewerNotIndependent, Status: 403,
			Message: "execution evidence must be reviewed by a principal other than its submitter and its signatories"}
	}

	now := time.Now().UTC()
	review := &domain.ExecutionReview{ReviewID: "xrv-" + uuid.NewString(), Decision: decision, ReviewedBy: a.ActorID, ReviewedAt: now, Note: note}
	var newStatus domain.SubmissionStatus = domain.SubmissionRejected

	if decision == "ACCEPT" {
		newStatus = domain.SubmissionAccepted
		if c.Version != sub.ContractVersion {
			return nil, nil, &domain.ExecutionError{Code: domain.CodeSubmissionStale, Status: 409,
				Message: "the contract changed after this evidence was submitted; it must be submitted again"}
		}
		if err := executionPreconditionsTx(ctx, tx, c, sub.DocumentHash); err != nil {
			return nil, nil, err
		}
		// The pinned policy must still be APPROVED and in force on the stated execution date, and the evidence must
		// still satisfy it: a policy retired in the meantime blocks acceptance.
		pol, err := scanExecPolicy(tx.QueryRow(ctx, `SELECT `+execPolicyColumns+` FROM execution_policies WHERE policy_id=$1 AND tenant_id=$2 FOR SHARE`, sub.PolicyID, c.TenantID))
		if err != nil {
			return nil, nil, err
		}
		if pol.Status != domain.PolicyApproved || !pol.Covers(sub.ExecutionDateStated) {
			return nil, nil, &domain.ExecutionError{Code: domain.CodeExecutionPolicyRequired, Status: 422,
				Message: "the execution policy this evidence was submitted under is no longer APPROVED and in force; it cannot be accepted"}
		}
		alt := sub.AlternativeEvidence
		v := &domain.ValidatedSubmission{Form: sub.ExecutionForm, Artefacts: sub.EvidenceArtefacts, DocumentHash: sub.DocumentHash,
			Signatories: sub.Signatories, SignatoryPrincipalID: sub.SignatoryPrincipalID, ExecutedOn: sub.ExecutionDateStated,
			Formalities: sub.FormalitiesSatisfied, AlternativeEvidence: alt}
		if err := v.CheckAgainstPolicy(pol); err != nil {
			return nil, nil, err
		}

		// Execution is recorded now. Same derivation as the provider path (RecordExecution): status EFFECTIVE and
		// effective_at = the time of recording; effective_from is untouched and signature_status is not changed (it
		// describes the live provider envelope, and none was involved). The date the evidence states is kept in the
		// execution record, separate from executed_at.
		c.Status = domain.ContractStatusEffective
		c.ExecutedAt, c.EffectiveAt = &now, &now
		if sub.ExecutionForm != domain.FormNoSignatureProfile {
			names := make([]string, 0, len(sub.Signatories))
			for _, sg := range sub.Signatories {
				names = append(names, sg.Name)
			}
			joined := strings.Join(names, "; ")
			c.SignedBy = &joined
		}
		recordedBy := a.ActorID
		c.ExecutionRecordedBy = &recordedBy
		vault := sub.EvidenceArtefacts[0].Ref
		c.DocumentVaultID = &vault
		if sub.DocumentHash != "" {
			h := sub.DocumentHash
			c.DocumentHash = &h
		}
		c.UpdatedAt = now
		c.Version++
		if _, err := tx.Exec(ctx, `
			UPDATE contracts SET status=$1, executed_at=$2, effective_at=$3, signed_by=$4, document_vault_id=$5, version=$6,
			       updated_at=$7, execution_recorded_by=$8, document_hash=$9
			WHERE contract_id=$10 AND tenant_id=$11`,
			string(c.Status), c.ExecutedAt, c.EffectiveAt, c.SignedBy, c.DocumentVaultID, c.Version, c.UpdatedAt,
			c.ExecutionRecordedBy, c.DocumentHash, c.ContractID, c.TenantID); err != nil {
			return nil, nil, err
		}
		rec := &domain.ExecutionRecord{ExecutionMethod: sub.ExecutionForm, PolicyID: sub.PolicyID, PolicyKey: sub.PolicyKey,
			PolicyVersion: sub.PolicyVersion, SubmissionID: sub.SubmissionID, EvidenceArtefacts: sub.EvidenceArtefacts,
			ExecutionDateStated: sub.ExecutionDateStated, RecordedBy: a.ActorID, ReviewedBy: a.ActorID, RecordedAt: now}
		if err := insertExecutionRecordTx(ctx, tx, c, rec); err != nil {
			return nil, nil, fmt.Errorf("insert execution record: %w", err)
		}
		if err := s.snapshotVersion(ctx, tx, c, "Contract executed (external evidence, independently reviewed) and effective"); err != nil {
			return nil, nil, err
		}
		if err := s.emit(ctx, tx, "contract.executed", c, a); err != nil {
			return nil, nil, err
		}
		if err := s.trail(ctx, tx, c, domain.TrailExecuted, a, "", sub.DocumentHash, "external execution evidence "+sub.SubmissionID+" accepted"); err != nil {
			return nil, nil, err
		}
	} else {
		// A rejected submission leaves the contract unexecuted; its row_version still moves because pending evidence ended.
		if _, err := tx.Exec(ctx, `UPDATE contracts SET updated_at=now() WHERE contract_id=$1 AND tenant_id=$2`, c.ContractID, c.TenantID); err != nil {
			return nil, nil, err
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO contract_execution_reviews (review_id, tenant_id, submission_id, contract_id, decision, reviewed_by, reviewed_at, note)
		VALUES ($1,$2,$3,$4,$5,$6,$7,NULLIF($8,''))`, review.ReviewID, c.TenantID, sub.SubmissionID, c.ContractID, decision, a.ActorID, now, note); err != nil {
		return nil, nil, fmt.Errorf("insert execution review: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE contract_execution_submissions SET status=$1 WHERE submission_id=$2 AND tenant_id=$3`,
		string(newStatus), sub.SubmissionID, c.TenantID); err != nil {
		return nil, nil, err
	}
	sub.Status, sub.Review = newStatus, review
	evt := "contract.execution_evidence.accepted"
	if decision == "REJECT" {
		evt = "contract.execution_evidence.rejected"
	}
	if err := s.emitFact(ctx, tx, evt, c, a, sub); err != nil {
		return nil, nil, err
	}
	if err := s.commitContract(ctx, tx, c); err != nil {
		return nil, nil, err
	}
	return sub, c, nil
}
