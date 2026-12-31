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

// IPReviewCadenceStore is CTO directive Q15: versioned review-cadence policies, the next-review schedule they drive,
// and the idempotent backfill. Everything here is internal housekeeping: it reads and writes no renewal, licensing or
// office deadline and no asset date.
type IPReviewCadenceStore interface {
	// CreateIPReviewPolicy drafts a policy; with an existing policy_key it is that key's next policy_version.
	CreateIPReviewPolicy(ctx context.Context, p *domain.IPReviewPolicy, a Audit) error
	GetIPReviewPolicy(ctx context.Context, id string) (*domain.IPReviewPolicy, error)
	ListIPReviewPolicyHistory(ctx context.Context, id string) ([]domain.IPReviewPolicyHistory, error)
	ListIPReviewPolicies(ctx context.Context, f IPReviewPolicyFilter) ([]domain.IPReviewPolicy, error)
	// ApproveIPReviewPolicy (DRAFT -> APPROVED, approver != author) honours the expected_version carried by ctx. It is
	// refused while the legal requirement is unknown, or when the cadence is looser than the certified pack allows (Q5(a)).
	// Retirement lives in IPReviewFloorStore.
	ApproveIPReviewPolicy(ctx context.Context, id, note string, a Audit) (*domain.IPReviewPolicy, error)
	// BackfillIPReviewPolicy recomputes the next-review dates of the live assets the APPROVED policy governs as of today.
	BackfillIPReviewPolicy(ctx context.Context, id string, req domain.BackfillIPReviewRequest, today string, a Audit) (*domain.BackfillIPReviewResult, error)
	// GetIPReviewSchedule returns the stored schedule, or a preview (Stored=false) computed from the policy in force.
	GetIPReviewSchedule(ctx context.Context, assetID, today string) (*domain.IPReviewSchedule, error)
	ListIPReviewScheduleChanges(ctx context.Context, assetID string) ([]domain.IPReviewScheduleChange, error)
	RecordIPReview(ctx context.Context, assetID string, req domain.RecordIPReviewRequest, today string, a Audit) (*domain.IPReviewSchedule, error)
	SetIPRiskTier(ctx context.Context, assetID string, req domain.SetIPRiskTierRequest, today string, a Audit) (*domain.IPReviewSchedule, error)
}

var _ IPReviewCadenceStore = (*PgStore)(nil)

// IPReviewPolicyFilter narrows ListIPReviewPolicies; empty fields match everything.
type IPReviewPolicyFilter struct {
	Status, PolicyKey, LegalEntityID, IPType, RiskTier string
}

const irpColumns = `policy_id, tenant_id, policy_key, policy_version, COALESCE(legal_entity_id,''), COALESCE(ip_type,''), COALESCE(risk_tier,''),
	COALESCE(jurisdiction,''), legal_anchor, cadence_unit, cadence_value, TO_CHAR(effective_from,'YYYY-MM-DD'), reason, status, authored_by, authored_at,
	approved_by, approved_at, approval_note, retired_by, retired_at, retirement_reason, successor_policy_id, retirement_exception_ref, row_version, retirement_risk_acceptance`

func scanIRP(row pgx.Row) (*domain.IPReviewPolicy, error) {
	var p domain.IPReviewPolicy
	var risk []byte
	if err := row.Scan(&p.PolicyID, &p.TenantID, &p.PolicyKey, &p.PolicyVersion, &p.LegalEntityID, &p.IPType, &p.RiskTier,
		&p.Jurisdiction, &p.LegalAnchor, &p.CadenceUnit, &p.CadenceValue, &p.EffectiveFrom, &p.Reason, &p.Status, &p.AuthoredBy, &p.AuthoredAt,
		&p.ApprovedBy, &p.ApprovedAt, &p.ApprovalNote, &p.RetiredBy, &p.RetiredAt, &p.RetirementReason, &p.SuccessorPolicyID, &p.RetirementExceptionRef, &p.RowVersion, &risk); err != nil {
		return nil, err
	}
	if len(risk) > 0 {
		var ra domain.RiskAcceptance
		if json.Unmarshal(risk, &ra) == nil {
			p.RetirementRiskAcceptance = &ra
		}
	}
	p.CertificationScope, p.RegulatorVerificationStatus = domain.CertificationScopeInternal, domain.RegulatorVerificationNotDone
	p.Notice = domain.PolicyNotice
	return &p, nil
}

func reviewErr(status int, code, msg string) error { return domain.NewIPReviewError(status, code, msg) }

// irpHistoryTx appends the policy action to the append-only history and emits the policy event, in the caller's transaction.
func irpHistoryTx(ctx context.Context, tx pgx.Tx, p *domain.IPReviewPolicy, action, reason string, a Audit) error {
	if a.ActorID == "" {
		return errors.New("ip review policy: actor is required")
	}
	snap, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO ip_review_policy_history (history_id, tenant_id, policy_id, policy_key, policy_version, action, actor_id, reason, snapshot)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`, "irph-"+uuid.NewString(), p.TenantID, p.PolicyID, p.PolicyKey, p.PolicyVersion, action, a.ActorID, reason, snap); err != nil {
		return fmt.Errorf("record ip review policy history: %w", err)
	}
	eventType := map[string]string{"DRAFTED": "ip.review_policy.drafted", "APPROVED": "ip.review_policy.approved", "RETIRED": "ip.review_policy.retired"}[action]
	id := uuid.NewString()
	rv, rvErr := eventRowVersion(ctx, tx, "ip_review_policies", "policy_id", p.PolicyID, p.TenantID)
	if rvErr != nil {
		return fmt.Errorf("emit event row version: %w", rvErr)
	}
	if _, err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: "ip_review_policy", AggregateID: p.PolicyID, EventType: eventType,
		TenantID: p.TenantID, LegalEntityID: p.LegalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
		Payload: events.Canonical(events.NewEvent(id, events.PublishParams{
			AggregateRowVersion: rv, EventType: eventType, TenantID: p.TenantID, ActorID: a.ActorID, CorrelationID: a.CorrelationID, Payload: p,
		})),
	}); err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	return nil
}

func (s *PgStore) CreateIPReviewPolicy(ctx context.Context, p *domain.IPReviewPolicy, a Audit) error {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenant := middleware.GetTenantID(ctx)

	var lastVersion int
	var ent, typ, tier, jur string
	err = tx.QueryRow(ctx, `SELECT policy_version, COALESCE(legal_entity_id,''), COALESCE(ip_type,''), COALESCE(risk_tier,''), COALESCE(jurisdiction,'') FROM ip_review_policies
		WHERE tenant_id=$1 AND policy_key=$2 ORDER BY policy_version DESC LIMIT 1 FOR UPDATE`, tenant, p.PolicyKey).Scan(&lastVersion, &ent, &typ, &tier, &jur)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return err
	default:
		if ent != p.LegalEntityID || typ != p.IPType || tier != p.RiskTier || jur != p.Jurisdiction {
			return reviewErr(409, domain.CodeIPReviewPolicyInvalid, "policy_key already names a policy for a different scope; use a new policy_key")
		}
	}
	p.TenantID, p.PolicyID, p.PolicyVersion = tenant, "irp-"+uuid.NewString(), lastVersion+1
	p.Status, p.AuthoredBy, p.AuthoredAt, p.RowVersion = "DRAFT", a.ActorID, time.Now().UTC(), 1
	p.Notice = domain.PolicyNotice
	if _, err := tx.Exec(ctx, `INSERT INTO ip_review_policies (policy_id, tenant_id, policy_key, policy_version, legal_entity_id, ip_type, risk_tier, jurisdiction, legal_anchor,
			cadence_unit, cadence_value, effective_from, reason, status, authored_by, authored_at)
		VALUES ($1,$2,$3,$4,NULLIF($5,''),NULLIF($6,''),NULLIF($7,''),NULLIF($8,''),$9,$10,$11,$12,$13,'DRAFT',$14,$15)`,
		p.PolicyID, p.TenantID, p.PolicyKey, p.PolicyVersion, p.LegalEntityID, p.IPType, p.RiskTier, p.Jurisdiction, p.LegalAnchor,
		p.CadenceUnit, p.CadenceValue, p.EffectiveFrom, p.Reason, p.AuthoredBy, p.AuthoredAt); err != nil {
		return fmt.Errorf("insert ip review policy: %w", err)
	}
	if err := irpHistoryTx(ctx, tx, p, "DRAFTED", p.Reason, a); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PgStore) GetIPReviewPolicy(ctx context.Context, id string) (*domain.IPReviewPolicy, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := scanIRP(tx.QueryRow(ctx, `SELECT `+irpColumns+` FROM ip_review_policies WHERE policy_id=$1 AND tenant_id=$2`, id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrIPReviewPolicyNotFound
	}
	return p, err
}

func (s *PgStore) ListIPReviewPolicyHistory(ctx context.Context, id string) ([]domain.IPReviewPolicyHistory, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT history_id, policy_id, policy_key, policy_version, action, actor_id, reason, snapshot, occurred_at
		FROM ip_review_policy_history WHERE tenant_id=$1 AND policy_id=$2 ORDER BY occurred_at, history_id`, middleware.GetTenantID(ctx), id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.IPReviewPolicyHistory{}
	for rows.Next() {
		var h domain.IPReviewPolicyHistory
		var raw []byte
		if err := rows.Scan(&h.HistoryID, &h.PolicyID, &h.PolicyKey, &h.PolicyVersion, &h.Action, &h.ActorID, &h.Reason, &raw, &h.OccurredAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(raw, &h.Snapshot)
		out = append(out, h)
	}
	return out, rows.Err()
}

func (s *PgStore) ListIPReviewPolicies(ctx context.Context, f IPReviewPolicyFilter) ([]domain.IPReviewPolicy, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+irpColumns+` FROM ip_review_policies
		WHERE tenant_id=$1 AND ($2='' OR status=$2) AND ($3='' OR policy_key=$3) AND ($4='' OR legal_entity_id=$4)
		  AND ($5='' OR ip_type=$5) AND ($6='' OR risk_tier=$6) ORDER BY policy_key, policy_version`,
		middleware.GetTenantID(ctx), f.Status, f.PolicyKey, f.LegalEntityID, f.IPType, f.RiskTier)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.IPReviewPolicy{}
	for rows.Next() {
		p, err := scanIRP(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func lockIRPTx(ctx context.Context, tx pgx.Tx, id string) (*domain.IPReviewPolicy, error) {
	p, err := scanIRP(tx.QueryRow(ctx, `SELECT `+irpColumns+` FROM ip_review_policies WHERE policy_id=$1 AND tenant_id=$2 FOR UPDATE`, id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrIPReviewPolicyNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := checkExpectedVersion(ctx, p.RowVersion); err != nil {
		return nil, err
	}
	return p, nil
}

func (s *PgStore) ApproveIPReviewPolicy(ctx context.Context, id, note string, a Audit) (*domain.IPReviewPolicy, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockIRPTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if p.Status != "DRAFT" {
		return nil, reviewErr(409, domain.CodeIPReviewPolicyNotDecidable, "only a DRAFT review policy can be approved")
	}
	if domain.SameSubject(a.ActorID, p.AuthoredBy) {
		return nil, reviewErr(403, domain.CodeIPReviewPolicySelfApproval, "the author of a review policy may not approve it")
	}
	var clash string
	err = tx.QueryRow(ctx, `SELECT policy_id FROM ip_review_policies WHERE tenant_id=$1 AND status='APPROVED' AND effective_from=$2
		AND COALESCE(legal_entity_id,'')=$3 AND COALESCE(ip_type,'')=$4 AND COALESCE(risk_tier,'')=$5 AND COALESCE(jurisdiction,'')=$6`,
		p.TenantID, p.EffectiveFrom, p.LegalEntityID, p.IPType, p.RiskTier, p.Jurisdiction).Scan(&clash)
	if err == nil {
		return nil, reviewErr(409, domain.CodeIPReviewPolicyConflict, "an approved policy for this scope already takes effect on "+p.EffectiveFrom+" ("+clash+"); retire it or choose another effective_from")
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if err := checkPolicyAgainstPackFloorTx(ctx, tx, p); err != nil {
		return nil, err
	}
	note = strings.TrimSpace(note)
	if _, err := tx.Exec(ctx, `UPDATE ip_review_policies SET status='APPROVED', approved_by=$1, approved_at=now(), approval_note=NULLIF($2,''), updated_at=now()
		WHERE policy_id=$3 AND tenant_id=$4`, a.ActorID, note, id, p.TenantID); err != nil {
		return nil, err
	}
	out, err := scanIRP(tx.QueryRow(ctx, `SELECT `+irpColumns+` FROM ip_review_policies WHERE policy_id=$1 AND tenant_id=$2`, id, p.TenantID))
	if err != nil {
		return nil, err
	}
	reason := note
	if reason == "" {
		reason = "approved: " + p.Reason
	}
	if err := irpHistoryTx(ctx, tx, out, "APPROVED", reason, a); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

