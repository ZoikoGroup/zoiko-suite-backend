package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/events"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
	"zoiko.io/contract-lifecycle-svc/internal/outbox"
)

// LifecycleExtStore is the persistence for the LEG-05 completion (migration 000023). It is separate from Store so the
// existing handlers and their doubles are untouched.
type LifecycleExtStore interface {
	// ApproveContractSealed is ApproveContract that also seals the final document digest.
	ApproveContractSealed(ctx context.Context, id, governanceDecisionID, vaultID, docHash string, a Audit) (*domain.Contract, error)
	InvalidateApproval(ctx context.Context, id, reason string, a Audit) (*domain.Contract, error)
	ArchiveContract(ctx context.Context, id, reason string, a Audit) (*domain.Contract, error)

	ListApprovalTrail(ctx context.Context, contractID string) (*domain.ApprovalTrail, error)
	CompareVersions(ctx context.Context, contractID string, from, to int) (*domain.VersionComparison, error)
	GetExecutedArtifact(ctx context.Context, contractID string) (*domain.ExecutedArtifact, error)

	ListParties(ctx context.Context, contractID string) ([]domain.ContractParty, error)
	AddParty(ctx context.Context, contractID string, r domain.AddPartyRequest, a Audit) (*domain.ContractParty, error)
	EndParty(ctx context.Context, contractID, partyID string, r domain.EndPartyRequest, a Audit) (*domain.ContractParty, error)

	Novate(ctx context.Context, contractID string, r domain.NovateRequest, a Audit) (*domain.Contract, *domain.Novation, error)
	ListNovations(ctx context.Context, contractID string) ([]domain.Novation, error)

	CreateReviewPolicy(ctx context.Context, r domain.CreateReviewPolicyRequest, a Audit) (*domain.ReviewPolicy, error)
	ListReviewPolicies(ctx context.Context, includeRetired bool) ([]domain.ReviewPolicy, error)
	RetireReviewPolicy(ctx context.Context, policyID string, a Audit) (*domain.ReviewPolicy, error)
	RequestReview(ctx context.Context, contractID string, r domain.RequestReviewRequest, a Audit) (*domain.ContractReview, error)
	DecideReview(ctx context.Context, contractID, reviewID string, r domain.DecideReviewRequest, a Audit) (*domain.ContractReview, error)
	// GetContractReview reads one review (its kind decides which permission a decision needs).
	GetContractReview(ctx context.Context, contractID, reviewID string) (*domain.ContractReview, error)
	ReviewRequirements(ctx context.Context, contractID string) (*domain.ReviewRequirements, error)

	LinkClause(ctx context.Context, contractID string, r domain.LinkClauseRequest, snap domain.ClauseSnapshot, a Audit) (*domain.ContractClause, error)
	RemoveClauseLink(ctx context.Context, contractID, linkID, reason string, a Audit) (*domain.ContractClause, error)
	ListClauseLinks(ctx context.Context, contractID string, includeRemoved bool) ([]domain.ContractClause, error)
	ListClauseUsage(ctx context.Context, clauseID string) ([]domain.ClauseUsage, error)

	// RecordReferenceChecks appends what each reference was found to be; ListReferenceChecks reads the latest of each
	// kind (current) or all of them. GetApprovedDigest is the digest sealed at approval, "" when none was.
	RecordReferenceChecks(ctx context.Context, contractID string, checks []domain.ReferenceCheck, a Audit) error
	ListReferenceChecks(ctx context.Context, contractID string, current bool) ([]domain.ReferenceCheck, error)
	GetApprovedDigest(ctx context.Context, contractID string) (string, error)
}

var _ LifecycleExtStore = (*PgStore)(nil)

func isUniqueViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}

// emitFact writes an event about a contract sub-record into the outbox in the caller's transaction.
func (s *PgStore) emitFact(ctx context.Context, tx pgx.Tx, eventType string, c *domain.Contract, a Audit, payload any) error {
	if a.ActorID == "" {
		return fmt.Errorf("emit %s: actor is required", eventType)
	}
	id := uuid.NewString()
	rv, rvErr := eventRowVersion(ctx, tx, "contracts", "contract_id", c.ContractID, c.TenantID)
	if rvErr != nil {
		return fmt.Errorf("emit event row version: %w", rvErr)
	}
	_, err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: "contract", AggregateID: c.ContractID, EventType: eventType,
		TenantID: c.TenantID, LegalEntityID: c.LegalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
		Payload: events.Canonical(events.NewEvent(id, events.PublishParams{
			AggregateRowVersion: rv, EventType: eventType, ContractID: c.ContractID, TenantID: c.TenantID, LegalEntityID: c.LegalEntityID,
			ActorID: a.ActorID, CorrelationID: a.CorrelationID, Payload: payload,
		})),
	})
	if err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	return nil
}

// trail appends one row to the approval trail in the caller's transaction.
func (s *PgStore) trail(ctx context.Context, tx pgx.Tx, c *domain.Contract, ev domain.TrailEvent, a Audit, governanceDecisionID, docHash, reason string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO contract_approval_trail (trail_id, tenant_id, contract_id, legal_entity_id, event, actor_id,
		       contract_version, governance_decision_id, document_hash, reason)
		VALUES ($1,$2,$3,$4,$5,$6,$7,NULLIF($8,''),NULLIF($9,''),$10)`,
		"cat-"+uuid.NewString(), c.TenantID, c.ContractID, c.LegalEntityID, string(ev), a.ActorID, c.Version,
		governanceDecisionID, docHash, reason)
	return err
}

// ---- reviews and clause gates used by approval ----

// requiredReviewKinds are the review kinds the tenant's active policies ask of this contract.
func requiredReviewKinds(ctx context.Context, tx pgx.Tx, c *domain.Contract) ([]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT review_kind FROM contract_review_policies
		 WHERE tenant_id = $1 AND retired_at IS NULL
		   AND (contract_type IS NULL OR contract_type = $2)
		   AND (min_value IS NULL OR $3::numeric >= min_value)
		 ORDER BY review_kind`, c.TenantID, string(c.ContractType), c.TotalValue)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func approvedReviewKinds(ctx context.Context, tx pgx.Tx, c *domain.Contract) (map[string]bool, error) {
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT review_kind FROM contract_reviews
		 WHERE tenant_id = $1 AND contract_id = $2 AND contract_version = $3 AND status = 'APPROVED'`,
		c.TenantID, c.ContractID, c.Version)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]bool{}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		m[k] = true
	}
	return m, rows.Err()
}

// outstandingReviews lists the policy-required review kinds with no approval at this version of the contract.
func outstandingReviews(ctx context.Context, tx pgx.Tx, c *domain.Contract) ([]string, error) {
	req, err := requiredReviewKinds(ctx, tx, c)
	if err != nil || len(req) == 0 {
		return nil, err
	}
	done, err := approvedReviewKinds(ctx, tx, c)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, k := range req {
		if !done[k] {
			out = append(out, k)
		}
	}
	return out, nil
}

// unusableClauseLinks counts live clause links whose clause was found not active, or not found, when linked.
func unusableClauseLinks(ctx context.Context, tx pgx.Tx, c *domain.Contract) (int, error) {
	var n int
	err := tx.QueryRow(ctx, `
		SELECT count(*) FROM contract_clauses
		 WHERE tenant_id = $1 AND contract_id = $2 AND removed_at IS NULL AND clause_check IN ('NOT_ACTIVE','NOT_FOUND')`,
		c.TenantID, c.ContractID).Scan(&n)
	return n, err
}

// ---- invalidate approval / archive ----

// invalidateApprovalTx puts an APPROVED contract back to DRAFT: the approval, the sealed digest and any signature
// request in flight no longer apply. What was approved stays in the trail and in the version history.
func (s *PgStore) invalidateApprovalTx(ctx context.Context, tx pgx.Tx, c *domain.Contract, a Audit, reason string) error {
	now := time.Now().UTC()
	prevApprover := ""
	if c.ApprovedBy != nil {
		prevApprover = *c.ApprovedBy
	}
	switch c.SignatureStatus {
	case domain.SignatureStatusSent, domain.SignatureStatusPartiallySigned, domain.SignatureStatusPendingUnknown:
		c.SignatureStatus = domain.SignatureStatusVoided
	}
	c.Status = domain.ContractStatusDraft
	c.ApprovedAt, c.ApprovedBy, c.GovernanceDecisionID = nil, nil, nil
	c.SubmittedAt, c.SubmittedBy, c.SignatureSentAt = nil, nil, nil
	c.UpdatedAt = now
	c.Version++
	if _, err := tx.Exec(ctx, `
		UPDATE contracts
		   SET status=$1, signature_status=$2, approved_at=NULL, approved_by=NULL, governance_decision_id=NULL,
		       submitted_at=NULL, submitted_by=NULL, signature_sent_at=NULL,
		       approved_document_hash=NULL, approved_document_vault_id=NULL, version=$3, updated_at=$4
		 WHERE contract_id=$5 AND tenant_id=$6`,
		string(c.Status), string(c.SignatureStatus), c.Version, c.UpdatedAt, c.ContractID, c.TenantID); err != nil {
		return err
	}
	summary := "Approval invalidated: " + reason
	if prevApprover != "" {
		summary += " (previously approved by " + prevApprover + ")"
	}
	if err := s.snapshotVersion(ctx, tx, c, summary); err != nil {
		return err
	}
	if err := s.emit(ctx, tx, "contract.approval_invalidated", c, a); err != nil {
		return err
	}
	return s.trail(ctx, tx, c, domain.TrailApprovalInvalidated, a, "", "", reason)
}

func (s *PgStore) InvalidateApproval(ctx context.Context, id, reason string, a Audit) (*domain.Contract, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := s.lockContract(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if c.Status != domain.ContractStatusApproved {
		return nil, domain.ErrApprovalNotInvalidatable
	}
	if err := s.invalidateApprovalTx(ctx, tx, c, a, reason); err != nil {
		return nil, err
	}
	return c, s.commitContract(ctx, tx, c)
}

// ArchiveContract moves a TERMINATED or EXPIRED contract to ARCHIVED. Obligations, IP and retention duties that
// survive the end of the contract are held elsewhere and are not touched here.
func (s *PgStore) ArchiveContract(ctx context.Context, id, reason string, a Audit) (*domain.Contract, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := s.lockContract(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if c.Status != domain.ContractStatusTerminated && c.Status != domain.ContractStatusExpired {
		return nil, domain.ErrArchiveStatus
	}
	c.Status = domain.ContractStatusArchived
	c.UpdatedAt = time.Now().UTC()
	c.Version++
	if _, err := tx.Exec(ctx, `UPDATE contracts SET status=$1, version=$2, updated_at=$3 WHERE contract_id=$4 AND tenant_id=$5`,
		string(c.Status), c.Version, c.UpdatedAt, c.ContractID, c.TenantID); err != nil {
		return nil, err
	}
	if err := s.snapshotVersion(ctx, tx, c, "Contract archived: "+reason); err != nil {
		return nil, err
	}
	if err := s.emit(ctx, tx, "contract.archived", c, a); err != nil {
		return nil, err
	}
	if err := s.trail(ctx, tx, c, domain.TrailArchived, a, "", "", reason); err != nil {
		return nil, err
	}
	return c, s.commitContract(ctx, tx, c)
}

// ---- reads ----

func (s *PgStore) ListApprovalTrail(ctx context.Context, contractID string) (*domain.ApprovalTrail, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := s.lockContractShared(ctx, tx, contractID); err != nil {
		return nil, err
	}
	out := &domain.ApprovalTrail{ContractID: contractID, Trail: []domain.ApprovalTrailEntry{}, Reviews: []domain.ContractReview{}}
	rows, err := tx.Query(ctx, `
		SELECT trail_id, contract_id, event, actor_id, contract_version, governance_decision_id, document_hash, reason, created_at
		  FROM contract_approval_trail WHERE tenant_id = $1 AND contract_id = $2 ORDER BY created_at, trail_id`,
		middleware.GetTenantID(ctx), contractID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var e domain.ApprovalTrailEntry
		var ev string
		if err := rows.Scan(&e.TrailID, &e.ContractID, &ev, &e.ActorID, &e.ContractVersion, &e.GovernanceDecisionID, &e.DocumentHash, &e.Reason, &e.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		e.Event = domain.TrailEvent(ev)
		out.Trail = append(out.Trail, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out.Reviews, err = listReviews(ctx, tx, contractID)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// lockContractShared checks the contract exists for this tenant without locking it for update.
func (s *PgStore) lockContractShared(ctx context.Context, tx pgx.Tx, id string) (*domain.Contract, error) {
	var c domain.Contract
	var status, sig, ctype string
	err := tx.QueryRow(ctx, `
		SELECT contract_id, tenant_id, legal_entity_id, contract_type, status, signature_status, version, total_value
		  FROM contracts WHERE contract_id = $1 AND tenant_id = $2`, id, middleware.GetTenantID(ctx)).
		Scan(&c.ContractID, &c.TenantID, &c.LegalEntityID, &ctype, &status, &sig, &c.Version, &c.TotalValue)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrContractNotFound
	}
	if err != nil {
		return nil, err
	}
	c.ContractType, c.Status, c.SignatureStatus = domain.ContractType(ctype), domain.ContractStatus(status), domain.SignatureStatus(sig)
	return &c, nil
}

type versionRow struct {
	captured                                                bool
	status, title, description, from                        string
	to                                                      *string
	counterparty, currency, jurisdiction, template, docHash *string
	totalValue                                              *float64
}

func loadVersion(ctx context.Context, tx pgx.Tx, contractID string, n int) (*versionRow, error) {
	var v versionRow
	err := tx.QueryRow(ctx, `
		SELECT content_captured, status, title, COALESCE(description,''), TO_CHAR(effective_from,'YYYY-MM-DD'),
		       TO_CHAR(effective_to,'YYYY-MM-DD'), counterparty_name, currency, total_value::float8, jurisdiction, template_id, document_hash
		  FROM contract_versions WHERE tenant_id = $1 AND contract_id = $2 AND version_number = $3
		 ORDER BY created_at DESC LIMIT 1`, middleware.GetTenantID(ctx), contractID, n).
		Scan(&v.captured, &v.status, &v.title, &v.description, &v.from, &v.to, &v.counterparty, &v.currency, &v.totalValue,
			&v.jurisdiction, &v.template, &v.docHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrVersionNotFound
	}
	return &v, err
}

func deref[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

func (s *PgStore) CompareVersions(ctx context.Context, contractID string, from, to int) (*domain.VersionComparison, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := s.lockContractShared(ctx, tx, contractID); err != nil {
		return nil, err
	}
	a, err := loadVersion(ctx, tx, contractID, from)
	if err != nil {
		return nil, err
	}
	b, err := loadVersion(ctx, tx, contractID, to)
	if err != nil {
		return nil, err
	}
	out := &domain.VersionComparison{ContractID: contractID, FromVersion: from, ToVersion: to, Changes: []domain.FieldChange{}}
	add := func(field string, x, y any, captured bool) {
		if captured {
			if fmt.Sprint(x) != fmt.Sprint(y) {
				out.Changes = append(out.Changes, domain.FieldChange{Field: field, From: x, To: y, Status: "CHANGED"})
			}
			return
		}
		out.Changes = append(out.Changes, domain.FieldChange{Field: field, Status: "NOT_CAPTURED"})
	}
	add("status", a.status, b.status, true)
	add("title", a.title, b.title, true)
	add("description", a.description, b.description, true)
	add("effective_from", a.from, b.from, true)
	add("effective_to", deref(a.to), deref(b.to), true)
	both := a.captured && b.captured
	add("counterparty_name", deref(a.counterparty), deref(b.counterparty), both)
	add("currency", deref(a.currency), deref(b.currency), both)
	add("total_value", deref(a.totalValue), deref(b.totalValue), both)
	add("jurisdiction", deref(a.jurisdiction), deref(b.jurisdiction), both)
	add("template_id", deref(a.template), deref(b.template), both)
	add("document_hash", deref(a.docHash), deref(b.docHash), both)
	out.Identical = true
	for _, c := range out.Changes {
		if c.Status == "CHANGED" {
			out.Identical = false
		}
	}
	return out, nil
}

func (s *PgStore) GetExecutedArtifact(ctx context.Context, contractID string) (*domain.ExecutedArtifact, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var out domain.ExecutedArtifact
	var executedAt *time.Time
	err = tx.QueryRow(ctx, `
		SELECT contract_id, status, executed_at, signed_by, execution_recorded_by, document_vault_id, document_hash,
		       approved_document_hash, version
		  FROM contracts WHERE contract_id = $1 AND tenant_id = $2`, contractID, middleware.GetTenantID(ctx)).
		Scan(&out.ContractID, &out.Status, &executedAt, &out.SignedBy, &out.ExecutionRecordedBy, &out.DocumentVaultID,
			&out.DocumentHash, &out.ApprovedDocumentHash, &out.ContractVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrContractNotFound
	}
	if err != nil {
		return nil, err
	}
	if executedAt == nil {
		return nil, domain.ErrNotExecuted
	}
	out.ExecutedAt = *executedAt
	if out.DocumentHash != nil && out.ApprovedDocumentHash != nil {
		m := *out.DocumentHash == *out.ApprovedDocumentHash
		out.DigestMatch = &m
	}
	out.Integrity = "UNVERIFIED"
	return &out, nil
}

// ---- parties ----

func (s *PgStore) ListParties(ctx context.Context, contractID string) ([]domain.ContractParty, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var legalEntity, cpID, cpName string
	err = tx.QueryRow(ctx, `SELECT legal_entity_id, counterparty_id, counterparty_name FROM contracts WHERE contract_id=$1 AND tenant_id=$2`,
		contractID, middleware.GetTenantID(ctx)).Scan(&legalEntity, &cpID, &cpName)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrContractNotFound
	}
	if err != nil {
		return nil, err
	}
	// The two parties every contract record names. Neither identity is checked here.
	out := []domain.ContractParty{
		{PartyID: "entity:" + legalEntity, ContractID: contractID, Role: "ENTITY", Name: legalEntity, PartyRef: &legalEntity,
			IdentityCheck: "NOT_CHECKED", Source: "CONTRACT_RECORD", Notes: "the contracting legal entity; its name is held by the entity registry, not here"},
		{PartyID: "counterparty:" + cpID, ContractID: contractID, Role: "COUNTERPARTY", Name: cpName, PartyRef: &cpID,
			IdentityCheck: "NOT_CHECKED", Source: "CONTRACT_RECORD", Notes: "the primary counterparty on the contract record"},
	}
	rows, err := tx.Query(ctx, `
		SELECT party_id, contract_id, role, name, party_ref, identity_check, notes, created_by, created_at,
		       TO_CHAR(ended_on,'YYYY-MM-DD'), ended_by, ended_reason
		  FROM contract_parties WHERE tenant_id=$1 AND contract_id=$2 ORDER BY created_at, party_id`,
		middleware.GetTenantID(ctx), contractID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		p, err := scanParty(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func scanParty(row pgx.Row) (*domain.ContractParty, error) {
	var p domain.ContractParty
	var created time.Time
	if err := row.Scan(&p.PartyID, &p.ContractID, &p.Role, &p.Name, &p.PartyRef, &p.IdentityCheck, &p.Notes, &p.CreatedBy,
		&created, &p.EndedOn, &p.EndedBy, &p.EndedReason); err != nil {
		return nil, err
	}
	p.CreatedAt, p.Source = &created, "PARTY_REGISTER"
	return &p, nil
}

func (s *PgStore) AddParty(ctx context.Context, contractID string, r domain.AddPartyRequest, a Audit) (*domain.ContractParty, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := s.lockContract(ctx, tx, contractID)
	if err != nil {
		return nil, err
	}
	if c.Status.IsFinal() {
		return nil, domain.ErrContractTerminated
	}
	row := tx.QueryRow(ctx, `
		INSERT INTO contract_parties (party_id, tenant_id, contract_id, legal_entity_id, role, name, party_ref, notes, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,NULLIF($7,''),$8,$9)
		RETURNING party_id, contract_id, role, name, party_ref, identity_check, notes, created_by, created_at,
		          TO_CHAR(ended_on,'YYYY-MM-DD'), ended_by, ended_reason`,
		"cpt-"+uuid.NewString(), c.TenantID, contractID, c.LegalEntityID, r.Role, r.Name, r.PartyRef, r.Notes, a.ActorID)
	p, err := scanParty(row)
	if err != nil {
		return nil, err
	}
	if err := s.emitFact(ctx, tx, "contract.party_added", c, a, p); err != nil {
		return nil, err
	}
	return p, tx.Commit(ctx)
}

func (s *PgStore) EndParty(ctx context.Context, contractID, partyID string, r domain.EndPartyRequest, a Audit) (*domain.ContractParty, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := s.lockContract(ctx, tx, contractID)
	if err != nil {
		return nil, err
	}
	var ended *string
	err = tx.QueryRow(ctx, `SELECT TO_CHAR(ended_on,'YYYY-MM-DD') FROM contract_parties WHERE party_id=$1 AND contract_id=$2 AND tenant_id=$3 FOR UPDATE`,
		partyID, contractID, c.TenantID).Scan(&ended)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrPartyNotFound
	}
	if err != nil {
		return nil, err
	}
	if ended != nil {
		return nil, domain.ErrPartyEnded
	}
	p, err := scanParty(tx.QueryRow(ctx, `
		UPDATE contract_parties SET ended_on=$1::date, ended_by=$2, ended_reason=$3
		 WHERE party_id=$4 AND contract_id=$5 AND tenant_id=$6
		RETURNING party_id, contract_id, role, name, party_ref, identity_check, notes, created_by, created_at,
		          TO_CHAR(ended_on,'YYYY-MM-DD'), ended_by, ended_reason`,
		r.EndedOn, a.ActorID, r.Reason, partyID, contractID, c.TenantID))
	if err != nil {
		return nil, err
	}
	if err := s.emitFact(ctx, tx, "contract.party_ended", c, a, p); err != nil {
		return nil, err
	}
	return p, tx.Commit(ctx)
}

// ---- novation ----

func (s *PgStore) Novate(ctx context.Context, contractID string, r domain.NovateRequest, a Audit) (*domain.Contract, *domain.Novation, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := s.lockContract(ctx, tx, contractID)
	if err != nil {
		return nil, nil, err
	}
	if c.Status != domain.ContractStatusEffective {
		return nil, nil, domain.ErrNovationStatus
	}
	if c.CounterpartyID == r.ToCounterpartyID {
		return nil, nil, domain.InvalidFact("to_counterparty_id is already the contract's counterparty")
	}
	n := &domain.Novation{
		NovationID: "nov-" + uuid.NewString(), ContractID: contractID, Kind: r.Kind,
		FromCounterpartyID: c.CounterpartyID, FromCounterpartyName: c.CounterpartyName,
		ToCounterpartyID: r.ToCounterpartyID, ToCounterpartyName: r.ToCounterpartyName,
		EffectiveOn: r.EffectiveOn, Reason: r.Reason, ConsentEvidenceRef: r.ConsentEvidenceRef,
		RecordedBy: a.ActorID,
	}
	if r.DocumentVaultID != "" {
		v := r.DocumentVaultID
		n.DocumentVaultID = &v
	}
	now := time.Now().UTC()
	c.CounterpartyID, c.CounterpartyName = r.ToCounterpartyID, r.ToCounterpartyName
	c.UpdatedAt = now
	c.Version++
	n.ContractVersion, n.RecordedAt = c.Version, now
	if _, err := tx.Exec(ctx, `UPDATE contracts SET counterparty_id=$1, counterparty_name=$2, version=$3, updated_at=$4
		WHERE contract_id=$5 AND tenant_id=$6`, c.CounterpartyID, c.CounterpartyName, c.Version, now, contractID, c.TenantID); err != nil {
		return nil, nil, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO contract_novations (novation_id, tenant_id, contract_id, legal_entity_id, kind, from_counterparty_id,
		       from_counterparty_name, to_counterparty_id, to_counterparty_name, effective_on, reason, consent_evidence_ref,
		       document_vault_id, contract_version, recorded_by, recorded_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::date,$11,$12,$13,$14,$15,$16)`,
		n.NovationID, c.TenantID, contractID, c.LegalEntityID, n.Kind, n.FromCounterpartyID, n.FromCounterpartyName,
		n.ToCounterpartyID, n.ToCounterpartyName, n.EffectiveOn, n.Reason, n.ConsentEvidenceRef, n.DocumentVaultID,
		n.ContractVersion, n.RecordedBy, now); err != nil {
		return nil, nil, err
	}
	if err := s.snapshotVersion(ctx, tx, c, fmt.Sprintf("%s: %s -> %s effective %s", n.Kind, n.FromCounterpartyName, n.ToCounterpartyName, n.EffectiveOn)); err != nil {
		return nil, nil, err
	}
	if err := s.emit(ctx, tx, "contract.novated", c, a); err != nil {
		return nil, nil, err
	}
	return c, n, s.commitContract(ctx, tx, c)
}

func (s *PgStore) ListNovations(ctx context.Context, contractID string) ([]domain.Novation, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := s.lockContractShared(ctx, tx, contractID); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT novation_id, contract_id, kind, from_counterparty_id, from_counterparty_name, to_counterparty_id,
		       to_counterparty_name, TO_CHAR(effective_on,'YYYY-MM-DD'), reason, consent_evidence_ref, document_vault_id,
		       contract_version, recorded_by, recorded_at
		  FROM contract_novations WHERE tenant_id=$1 AND contract_id=$2 ORDER BY recorded_at`, middleware.GetTenantID(ctx), contractID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Novation{}
	for rows.Next() {
		var n domain.Novation
		if err := rows.Scan(&n.NovationID, &n.ContractID, &n.Kind, &n.FromCounterpartyID, &n.FromCounterpartyName, &n.ToCounterpartyID,
			&n.ToCounterpartyName, &n.EffectiveOn, &n.Reason, &n.ConsentEvidenceRef, &n.DocumentVaultID, &n.ContractVersion,
			&n.RecordedBy, &n.RecordedAt); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// ---- review policies and reviews ----

const policyColumns = `policy_id, contract_type, min_value::float8, review_kind, created_by, created_at, retired_at, retired_by`

func scanPolicy(row pgx.Row) (*domain.ReviewPolicy, error) {
	var p domain.ReviewPolicy
	if err := row.Scan(&p.PolicyID, &p.ContractType, &p.MinValue, &p.ReviewKind, &p.CreatedBy, &p.CreatedAt, &p.RetiredAt, &p.RetiredBy); err != nil {
		return nil, err
	}
	return &p, nil
}

func (s *PgStore) CreateReviewPolicy(ctx context.Context, r domain.CreateReviewPolicyRequest, a Audit) (*domain.ReviewPolicy, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := scanPolicy(tx.QueryRow(ctx, `
		INSERT INTO contract_review_policies (policy_id, tenant_id, contract_type, min_value, review_kind, created_by)
		VALUES ($1,$2,NULLIF($3,''),$4,$5,$6) RETURNING `+policyColumns,
		"crp-"+uuid.NewString(), middleware.GetTenantID(ctx), r.ContractType, r.MinValue, r.ReviewKind, a.ActorID))
	if err != nil {
		return nil, err
	}
	return p, tx.Commit(ctx)
}

func (s *PgStore) ListReviewPolicies(ctx context.Context, includeRetired bool) ([]domain.ReviewPolicy, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return listPolicies(ctx, tx, middleware.GetTenantID(ctx), includeRetired)
}

func listPolicies(ctx context.Context, tx pgx.Tx, tenantID string, includeRetired bool) ([]domain.ReviewPolicy, error) {
	q := `SELECT ` + policyColumns + ` FROM contract_review_policies WHERE tenant_id = $1`
	if !includeRetired {
		q += ` AND retired_at IS NULL`
	}
	rows, err := tx.Query(ctx, q+` ORDER BY created_at, policy_id`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.ReviewPolicy{}
	for rows.Next() {
		p, err := scanPolicy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func (s *PgStore) RetireReviewPolicy(ctx context.Context, policyID string, a Audit) (*domain.ReviewPolicy, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var retired *time.Time
	err = tx.QueryRow(ctx, `SELECT retired_at FROM contract_review_policies WHERE policy_id=$1 AND tenant_id=$2 FOR UPDATE`,
		policyID, middleware.GetTenantID(ctx)).Scan(&retired)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrPolicyNotFound
	}
	if err != nil {
		return nil, err
	}
	if retired != nil {
		return nil, domain.ErrPolicyRetired
	}
	p, err := scanPolicy(tx.QueryRow(ctx, `UPDATE contract_review_policies SET retired_at=now(), retired_by=$1
		WHERE policy_id=$2 AND tenant_id=$3 RETURNING `+policyColumns, a.ActorID, policyID, middleware.GetTenantID(ctx)))
	if err != nil {
		return nil, err
	}
	return p, tx.Commit(ctx)
}
