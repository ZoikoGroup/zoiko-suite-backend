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
	// ApproveIPReviewPolicy (DRAFT -> APPROVED, approver != author) and RetireIPReviewPolicy honour the
	// expected_version carried by ctx.
	ApproveIPReviewPolicy(ctx context.Context, id, note string, a Audit) (*domain.IPReviewPolicy, error)
	RetireIPReviewPolicy(ctx context.Context, id, reason string, a Audit) (*domain.IPReviewPolicy, error)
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
	cadence_unit, cadence_value, TO_CHAR(effective_from,'YYYY-MM-DD'), reason, status, authored_by, authored_at,
	approved_by, approved_at, approval_note, retired_by, retired_at, retirement_reason, row_version`

func scanIRP(row pgx.Row) (*domain.IPReviewPolicy, error) {
	var p domain.IPReviewPolicy
	if err := row.Scan(&p.PolicyID, &p.TenantID, &p.PolicyKey, &p.PolicyVersion, &p.LegalEntityID, &p.IPType, &p.RiskTier,
		&p.CadenceUnit, &p.CadenceValue, &p.EffectiveFrom, &p.Reason, &p.Status, &p.AuthoredBy, &p.AuthoredAt,
		&p.ApprovedBy, &p.ApprovedAt, &p.ApprovalNote, &p.RetiredBy, &p.RetiredAt, &p.RetirementReason, &p.RowVersion); err != nil {
		return nil, err
	}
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
	if _, err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: "ip_review_policy", AggregateID: p.PolicyID, EventType: eventType,
		TenantID: p.TenantID, LegalEntityID: p.LegalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
		Payload: events.Canonical(events.NewEvent(id, events.PublishParams{
			EventType: eventType, TenantID: p.TenantID, ActorID: a.ActorID, CorrelationID: a.CorrelationID, Payload: p,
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
	var ent, typ, tier string
	err = tx.QueryRow(ctx, `SELECT policy_version, COALESCE(legal_entity_id,''), COALESCE(ip_type,''), COALESCE(risk_tier,'') FROM ip_review_policies
		WHERE tenant_id=$1 AND policy_key=$2 ORDER BY policy_version DESC LIMIT 1 FOR UPDATE`, tenant, p.PolicyKey).Scan(&lastVersion, &ent, &typ, &tier)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return err
	default:
		if ent != p.LegalEntityID || typ != p.IPType || tier != p.RiskTier {
			return reviewErr(409, domain.CodeIPReviewPolicyInvalid, "policy_key already names a policy for a different scope; use a new policy_key")
		}
	}
	p.TenantID, p.PolicyID, p.PolicyVersion = tenant, "irp-"+uuid.NewString(), lastVersion+1
	p.Status, p.AuthoredBy, p.AuthoredAt, p.RowVersion = "DRAFT", a.ActorID, time.Now().UTC(), 1
	p.Notice = domain.PolicyNotice
	if _, err := tx.Exec(ctx, `INSERT INTO ip_review_policies (policy_id, tenant_id, policy_key, policy_version, legal_entity_id, ip_type, risk_tier,
			cadence_unit, cadence_value, effective_from, reason, status, authored_by, authored_at)
		VALUES ($1,$2,$3,$4,NULLIF($5,''),NULLIF($6,''),NULLIF($7,''),$8,$9,$10,$11,'DRAFT',$12,$13)`,
		p.PolicyID, p.TenantID, p.PolicyKey, p.PolicyVersion, p.LegalEntityID, p.IPType, p.RiskTier,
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
		AND COALESCE(legal_entity_id,'')=$3 AND COALESCE(ip_type,'')=$4 AND COALESCE(risk_tier,'')=$5`,
		p.TenantID, p.EffectiveFrom, p.LegalEntityID, p.IPType, p.RiskTier).Scan(&clash)
	if err == nil {
		return nil, reviewErr(409, domain.CodeIPReviewPolicyConflict, "an approved policy for this scope already takes effect on "+p.EffectiveFrom+" ("+clash+"); retire it or choose another effective_from")
	} else if !errors.Is(err, pgx.ErrNoRows) {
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

func (s *PgStore) RetireIPReviewPolicy(ctx context.Context, id, reason string, a Audit) (*domain.IPReviewPolicy, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, reviewErr(422, domain.CodeIPReviewPolicyInvalid, "reason is required to retire a review policy")
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockIRPTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if p.Status == "RETIRED" {
		return nil, reviewErr(409, domain.CodeIPReviewPolicyNotDecidable, "review policy is already RETIRED")
	}
	if _, err := tx.Exec(ctx, `UPDATE ip_review_policies SET status='RETIRED', retired_by=$1, retired_at=now(), retirement_reason=$2, updated_at=now()
		WHERE policy_id=$3 AND tenant_id=$4`, a.ActorID, reason, id, p.TenantID); err != nil {
		return nil, err
	}
	out, err := scanIRP(tx.QueryRow(ctx, `SELECT `+irpColumns+` FROM ip_review_policies WHERE policy_id=$1 AND tenant_id=$2`, id, p.TenantID))
	if err != nil {
		return nil, err
	}
	if err := irpHistoryTx(ctx, tx, out, "RETIRED", reason, a); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

// ---- schedules ----

type irsRow struct {
	basis, policyID, policyKey, unit string
	policyVersion                    int
	value                            int
	anchorOn, anchorKind, nextOn     string
	cycle                            int
	lastOn, lastBy                   string
	rowVersion                       int64
}

const irsColumns = `cadence_basis, COALESCE(policy_id,''), COALESCE(policy_key,''), COALESCE(policy_version,0), cadence_unit, cadence_value,
	TO_CHAR(anchor_on,'YYYY-MM-DD'), anchor_kind, TO_CHAR(next_review_on,'YYYY-MM-DD'), review_cycle,
	COALESCE(TO_CHAR(last_reviewed_on,'YYYY-MM-DD'),''), COALESCE(last_reviewed_by,''), row_version`

func loadScheduleTx(ctx context.Context, tx pgx.Tx, assetID string, forUpdate bool) (*irsRow, error) {
	q := `SELECT ` + irsColumns + ` FROM ip_review_schedules WHERE tenant_id=$1 AND asset_id=$2`
	if forUpdate {
		q += ` FOR UPDATE`
	}
	var r irsRow
	err := tx.QueryRow(ctx, q, middleware.GetTenantID(ctx), assetID).Scan(&r.basis, &r.policyID, &r.policyKey, &r.policyVersion, &r.unit, &r.value,
		&r.anchorOn, &r.anchorKind, &r.nextOn, &r.cycle, &r.lastOn, &r.lastBy, &r.rowVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &r, err
}

func approvedReviewPoliciesTx(ctx context.Context, tx pgx.Tx) ([]domain.IPReviewPolicy, error) {
	rows, err := tx.Query(ctx, `SELECT `+irpColumns+` FROM ip_review_policies WHERE tenant_id=$1 AND status='APPROVED'`, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.IPReviewPolicy
	for rows.Next() {
		p, err := scanIRP(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func latestRiskTierTx(ctx context.Context, tx pgx.Tx, assetID string) (string, error) {
	var t string
	err := tx.QueryRow(ctx, `SELECT risk_tier FROM ip_review_risk_tiers WHERE tenant_id=$1 AND asset_id=$2 ORDER BY seq DESC LIMIT 1`,
		middleware.GetTenantID(ctx), assetID).Scan(&t)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return t, err
}

func parseDay(s string) time.Time { t, _ := time.Parse("2006-01-02", s); return t }

// initialAnchor is what a cadence is counted from when no review has been recorded: the later of the policy's
// effective date and the asset's creation date. Nothing earlier is invented, so an asset is not made overdue by a policy
// that did not exist yet. With the internal default it is the asset's creation date.
func initialAnchor(a *domain.IPAsset, pol *domain.IPReviewPolicy) (string, string) {
	created := a.CreatedAt.UTC().Format("2006-01-02")
	if pol == nil {
		return created, domain.AnchorAssetCreated
	}
	if pol.EffectiveFrom > created {
		return pol.EffectiveFrom, domain.AnchorPolicyEffective
	}
	return created, domain.AnchorAssetCreated
}

func scheduleView(a *domain.IPAsset, r *irsRow, tier, today string, stored bool) *domain.IPReviewSchedule {
	sch := &domain.IPReviewSchedule{TenantID: a.TenantID, AssetID: a.AssetID, NextReviewOn: r.nextOn, AnchorOn: r.anchorOn, AnchorKind: r.anchorKind,
		ReviewCycle: r.cycle, LastReviewedOn: r.lastOn, LastReviewedBy: r.lastBy, RiskTier: tier, Overdue: r.nextOn < today,
		RowVersion: r.rowVersion, Stored: stored, Kind: domain.ReviewReminderKind, Statutory: false}
	sch.ReviewCadence = domain.ReviewCadence{Basis: r.basis, Unit: r.unit, Value: r.value, PolicyID: r.policyID, PolicyKey: r.policyKey, PolicyVersion: r.policyVersion}
	if r.basis == domain.CadenceBasisInternalDefault {
		sch.Notice = domain.InternalDefaultNotice
	}
	return sch
}

type changeInput struct {
	kind, outcome, prevNext, computed, applied, reason string
	wasOverdue                                         bool
	prev                                               *irsRow
	cad                                                domain.ReviewCadence
}

func insertChangeTx(ctx context.Context, tx pgx.Tx, a *domain.IPAsset, c changeInput, au Audit) (domain.IPReviewScheduleChange, error) {
	ch := domain.IPReviewScheduleChange{ChangeID: "irsc-" + uuid.NewString(), AssetID: a.AssetID, ChangeKind: c.kind, Outcome: c.outcome,
		PreviousNextReview: c.prevNext, ComputedNextReview: c.computed, AppliedNextReview: c.applied, WasOverdue: c.wasOverdue,
		NewPolicyID: c.cad.PolicyID, NewPolicyVersion: c.cad.PolicyVersion, NewBasis: c.cad.Basis, CadenceUnit: c.cad.Unit, CadenceValue: c.cad.Value,
		Reason: c.reason, ActorID: au.ActorID, OccurredAt: time.Now().UTC()}
	if c.prev != nil {
		ch.PreviousPolicyID, ch.PreviousPolicyVersion, ch.PreviousBasis = c.prev.policyID, c.prev.policyVersion, c.prev.basis
	}
	_, err := tx.Exec(ctx, `INSERT INTO ip_review_schedule_changes (change_id, tenant_id, asset_id, change_kind, outcome, previous_next_review, computed_next_review,
			applied_next_review, was_overdue, previous_policy_id, previous_policy_version, previous_basis, new_policy_id, new_policy_version, new_basis,
			cadence_unit, cadence_value, reason, actor_id, occurred_at)
		VALUES ($1,$2,$3,$4,$5,NULLIF($6,'')::date,$7,$8,$9,NULLIF($10,''),NULLIF($11,0),NULLIF($12,''),NULLIF($13,''),NULLIF($14,0),$15,$16,$17,$18,$19,$20)`,
		ch.ChangeID, a.TenantID, a.AssetID, ch.ChangeKind, ch.Outcome, ch.PreviousNextReview, ch.ComputedNextReview, ch.AppliedNextReview, ch.WasOverdue,
		ch.PreviousPolicyID, ch.PreviousPolicyVersion, ch.PreviousBasis, ch.NewPolicyID, ch.NewPolicyVersion, ch.NewBasis,
		ch.CadenceUnit, ch.CadenceValue, ch.Reason, ch.ActorID, ch.OccurredAt)
	return ch, err
}

func changeDetail(ch domain.IPReviewScheduleChange) map[string]interface{} {
	return map[string]interface{}{
		"change_id": ch.ChangeID, "change_kind": ch.ChangeKind, "outcome": ch.Outcome,
		"previous_next_review": ch.PreviousNextReview, "computed_next_review": ch.ComputedNextReview, "applied_next_review": ch.AppliedNextReview,
		"was_overdue": ch.WasOverdue, "policy_id": ch.NewPolicyID, "policy_version": ch.NewPolicyVersion, "cadence_basis": ch.NewBasis,
		"cadence_unit": ch.CadenceUnit, "cadence_value": ch.CadenceValue, "reason": ch.Reason,
		"kind": domain.ReviewReminderKind, "internal_only": true, "statutory": false,
	}
}

// writeScheduleTx inserts or updates the schedule row.
func writeScheduleTx(ctx context.Context, tx pgx.Tx, a *domain.IPAsset, exists bool, cad domain.ReviewCadence, anchorOn, anchorKind, nextOn string, cycle int, lastOn, lastBy string) error {
	if !exists {
		_, err := tx.Exec(ctx, `INSERT INTO ip_review_schedules (tenant_id, asset_id, cadence_basis, policy_id, policy_key, policy_version, cadence_unit, cadence_value,
				anchor_on, anchor_kind, next_review_on, review_cycle, last_reviewed_on, last_reviewed_by)
			VALUES ($1,$2,$3,NULLIF($4,''),NULLIF($5,''),NULLIF($6,0),$7,$8,$9,$10,$11,$12,NULLIF($13,'')::date,NULLIF($14,''))`,
			a.TenantID, a.AssetID, cad.Basis, cad.PolicyID, cad.PolicyKey, cad.PolicyVersion, cad.Unit, cad.Value, anchorOn, anchorKind, nextOn, cycle, lastOn, lastBy)
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE ip_review_schedules SET cadence_basis=$3, policy_id=NULLIF($4,''), policy_key=NULLIF($5,''), policy_version=NULLIF($6,0),
			cadence_unit=$7, cadence_value=$8, anchor_on=$9, anchor_kind=$10, next_review_on=$11, review_cycle=$12,
			last_reviewed_on=NULLIF($13,'')::date, last_reviewed_by=NULLIF($14,''), updated_at=now()
		WHERE tenant_id=$1 AND asset_id=$2`,
		a.TenantID, a.AssetID, cad.Basis, cad.PolicyID, cad.PolicyKey, cad.PolicyVersion, cad.Unit, cad.Value, anchorOn, anchorKind, nextOn, cycle, lastOn, lastBy)
	return err
}

func (s *PgStore) GetIPReviewSchedule(ctx context.Context, assetID, today string) (*domain.IPReviewSchedule, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := reloadIPAssetByID(ctx, tx, assetID, today)
	if err != nil {
		return nil, err
	}
	tier, err := latestRiskTierTx(ctx, tx, assetID)
	if err != nil {
		return nil, err
	}
	if r, err := loadScheduleTx(ctx, tx, assetID, false); err != nil {
		return nil, err
	} else if r != nil {
		return scheduleView(a, r, tier, today, true), nil
	}
	pols, err := approvedReviewPoliciesTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	pol := domain.ResolveIPReviewPolicy(pols, a.LegalEntityID, string(a.IPType), tier, today)
	cad := domain.CadenceFor(pol)
	anchorOn, anchorKind := initialAnchor(a, pol)
	next := domain.AddCadence(parseDay(anchorOn), cad.Unit, cad.Value).Format("2006-01-02")
	r := &irsRow{basis: cad.Basis, policyID: cad.PolicyID, policyKey: cad.PolicyKey, policyVersion: cad.PolicyVersion, unit: cad.Unit, value: cad.Value,
		anchorOn: anchorOn, anchorKind: anchorKind, nextOn: next, cycle: 1}
	return scheduleView(a, r, tier, today, false), nil
}

func reloadIPAssetByID(ctx context.Context, tx pgx.Tx, id, today string) (*domain.IPAsset, error) {
	a, err := scanIPAsset(tx.QueryRow(ctx, `SELECT `+ipAssetColumns+` FROM ip_assets WHERE asset_id=$1 AND tenant_id=$2`, id, middleware.GetTenantID(ctx)), today)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrIPAssetNotFound
	}
	return a, err
}

func (s *PgStore) ListIPReviewScheduleChanges(ctx context.Context, assetID string) ([]domain.IPReviewScheduleChange, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT change_id, asset_id, change_kind, outcome, COALESCE(TO_CHAR(previous_next_review,'YYYY-MM-DD'),''),
			TO_CHAR(computed_next_review,'YYYY-MM-DD'), TO_CHAR(applied_next_review,'YYYY-MM-DD'), was_overdue, COALESCE(previous_policy_id,''),
			COALESCE(previous_policy_version,0), COALESCE(previous_basis,''), COALESCE(new_policy_id,''), COALESCE(new_policy_version,0), new_basis,
			cadence_unit, cadence_value, reason, actor_id, occurred_at
		FROM ip_review_schedule_changes WHERE tenant_id=$1 AND asset_id=$2 ORDER BY occurred_at, change_id`, middleware.GetTenantID(ctx), assetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.IPReviewScheduleChange{}
	for rows.Next() {
		var c domain.IPReviewScheduleChange
		if err := rows.Scan(&c.ChangeID, &c.AssetID, &c.ChangeKind, &c.Outcome, &c.PreviousNextReview, &c.ComputedNextReview, &c.AppliedNextReview,
			&c.WasOverdue, &c.PreviousPolicyID, &c.PreviousPolicyVersion, &c.PreviousBasis, &c.NewPolicyID, &c.NewPolicyVersion, &c.NewBasis,
			&c.CadenceUnit, &c.CadenceValue, &c.Reason, &c.ActorID, &c.OccurredAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *PgStore) SetIPRiskTier(ctx context.Context, assetID string, req domain.SetIPRiskTierRequest, today string, a Audit) (*domain.IPReviewSchedule, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	as, err := lockIPAssetNoVersion(ctx, tx, assetID, today)
	if err != nil {
		return nil, err
	}
	var seq int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(seq),0)+1 FROM ip_review_risk_tiers WHERE tenant_id=$1 AND asset_id=$2`, as.TenantID, assetID).Scan(&seq); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO ip_review_risk_tiers (tier_id, tenant_id, asset_id, seq, risk_tier, reason, set_by) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		"irrt-"+uuid.NewString(), as.TenantID, assetID, seq, req.RiskTier, req.Reason, a.ActorID); err != nil {
		return nil, err
	}
	if err := ipEmit(ctx, tx, as, "ip.review_risk_tier_set", a, map[string]interface{}{"risk_tier": req.RiskTier, "reason": req.Reason, "seq": seq,
		"internal_only": true, "statutory": false, "note": "the schedule is recomputed only by a policy backfill; this does not move any date"}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetIPReviewSchedule(ctx, assetID, today)
}

// lockIPAssetNoVersion locks the asset row without honouring an expected_version on the request: the commands here
// carry the schedule's, not the asset's, version.
func lockIPAssetNoVersion(ctx context.Context, tx pgx.Tx, id, today string) (*domain.IPAsset, error) {
	a, err := scanIPAsset(tx.QueryRow(ctx, `SELECT `+ipAssetColumns+` FROM ip_assets WHERE asset_id=$1 AND tenant_id=$2 FOR UPDATE`, id, middleware.GetTenantID(ctx)), today)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrIPAssetNotFound
	}
	return a, err
}

func (s *PgStore) RecordIPReview(ctx context.Context, assetID string, req domain.RecordIPReviewRequest, today string, au Audit) (*domain.IPReviewSchedule, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockIPAssetNoVersion(ctx, tx, assetID, today)
	if err != nil {
		return nil, err
	}
	if a.Status.Final() {
		return nil, domain.ErrIPAssetWrongStatus
	}
	cur, err := loadScheduleTx(ctx, tx, assetID, true)
	if err != nil {
		return nil, err
	}
	if cur != nil {
		if err := checkExpectedVersion(ctx, cur.rowVersion); err != nil {
			return nil, err
		}
		if cur.lastOn != "" && req.ReviewedOn < cur.lastOn {
			return nil, reviewErr(422, domain.CodeIPReviewInvalid, "reviewed_on is before the last recorded review ("+cur.lastOn+")")
		}
	}
	tier, err := latestRiskTierTx(ctx, tx, assetID)
	if err != nil {
		return nil, err
	}
	pols, err := approvedReviewPoliciesTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	cad := domain.CadenceFor(domain.ResolveIPReviewPolicy(pols, a.LegalEntityID, string(a.IPType), tier, today))
	next := domain.AddCadence(parseDay(req.ReviewedOn), cad.Unit, cad.Value).Format("2006-01-02")
	cycle, prevNext := 2, ""
	if cur != nil {
		cycle, prevNext = cur.cycle+1, cur.nextOn
	}
	ch, err := insertChangeTx(ctx, tx, a, changeInput{kind: domain.ChangeReviewCompleted, outcome: domain.OutcomeReviewCompleted, prevNext: prevNext,
		computed: next, applied: next, reason: req.Note, wasOverdue: prevNext != "" && prevNext < today, prev: cur, cad: cad}, au)
	if err != nil {
		return nil, err
	}
	if err := writeScheduleTx(ctx, tx, a, cur != nil, cad, req.ReviewedOn, domain.AnchorLastReview, next, cycle, req.ReviewedOn, au.ActorID); err != nil {
		return nil, err
	}
	d := changeDetail(ch)
	d["reviewed_on"], d["note"] = req.ReviewedOn, req.Note
	if err := ipEmit(ctx, tx, a, "ip.review_completed", au, d); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetIPReviewSchedule(ctx, assetID, today)
}

// ---- backfill ----

func (s *PgStore) BackfillIPReviewPolicy(ctx context.Context, id string, req domain.BackfillIPReviewRequest, today string, au Audit) (*domain.BackfillIPReviewResult, error) {
	target, err := s.GetIPReviewPolicy(ctx, id)
	if err != nil {
		return nil, err
	}
	if target.Status != "APPROVED" || target.EffectiveFrom > today {
		return nil, reviewErr(409, domain.CodeIPReviewPolicyNotInForce, "only an APPROVED policy whose effective_from has begun can be backfilled")
	}
	res := &domain.BackfillIPReviewResult{PolicyID: target.PolicyID, PolicyKey: target.PolicyKey, PolicyVersion: target.PolicyVersion, DryRun: req.DryRun,
		Changes: []domain.IPReviewScheduleChange{}, Notice: domain.PolicyNotice + "; renewal, licensing and office deadlines were not read or changed"}

	// Candidate assets of the policy's scope, in a stable order, so a rerun (or a continued call) sees the same sequence.
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT asset_id FROM ip_assets WHERE tenant_id=$1 AND asset_id > $2 AND ($3='' OR legal_entity_id=$3) AND ($4='' OR ip_type=$4)
		ORDER BY asset_id LIMIT $5`, middleware.GetTenantID(ctx), req.AfterAssetID, target.LegalEntityID, target.IPType, req.Limit)
	if err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var x string
		if err := rows.Scan(&x); err != nil {
			rows.Close()
			_ = tx.Rollback(ctx)
			return nil, err
		}
		ids = append(ids, x)
	}
	rows.Close()
	_ = tx.Rollback(ctx)
	if len(ids) == req.Limit {
		res.NextCursor = ids[len(ids)-1]
	}
	for _, aid := range ids {
		res.Examined++
		if err := s.reviewBackfillOne(ctx, target, aid, req, today, au, res); err != nil {
			return res, fmt.Errorf("backfill review schedule of ip asset %s: %w", aid, err)
		}
	}
	return res, nil
}

// reviewBackfillOne recomputes one asset's schedule in its own transaction, under the asset lock, re-resolving the policy in force.
func (s *PgStore) reviewBackfillOne(ctx context.Context, target *domain.IPReviewPolicy, assetID string, req domain.BackfillIPReviewRequest, today string, au Audit, res *domain.BackfillIPReviewResult) error {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockIPAssetNoVersion(ctx, tx, assetID, today)
	if err != nil {
		return err
	}
	if a.Status.Final() {
		res.SkippedEndedAsset++
		return nil
	}
	tier, err := latestRiskTierTx(ctx, tx, assetID)
	if err != nil {
		return err
	}
	pols, err := approvedReviewPoliciesTx(ctx, tx)
	if err != nil {
		return err
	}
	pol := domain.ResolveIPReviewPolicy(pols, a.LegalEntityID, string(a.IPType), tier, today)
	if pol == nil || pol.PolicyID != target.PolicyID {
		res.SkippedOtherPolicy++
		return nil
	}
	res.Governed++
	cad := domain.CadenceFor(pol)
	cur, err := loadScheduleTx(ctx, tx, assetID, true)
	if err != nil {
		return err
	}
	anchorOn, anchorKind, prevNext := "", "", ""
	if cur != nil {
		anchorOn, anchorKind, prevNext = cur.anchorOn, cur.anchorKind, cur.nextOn
	} else {
		anchorOn, anchorKind = initialAnchor(a, pol)
	}
	computed := domain.AddCadence(parseDay(anchorOn), cad.Unit, cad.Value).Format("2006-01-02")
	applied, outcome := domain.DecideNextReview(prevNext, computed, today)
	wasOverdue := prevNext != "" && prevNext < today

	if cur != nil && cur.basis == domain.CadenceBasisPolicy && cur.policyID == pol.PolicyID && cur.policyVersion == pol.PolicyVersion &&
		(outcome == domain.OutcomeUnchanged || outcome == domain.OutcomePreservedOverdue) {
		// Already brought up under this policy version: nothing to write, nothing to repeat.
		if outcome == domain.OutcomePreservedOverdue {
			res.PreservedOverdue++
		} else {
			res.Unchanged++
		}
		return nil
	}
	kind := domain.ChangeBackfill
	if cur == nil {
		kind = domain.ChangeInitial
	}
	ch, err := insertChangeTx(ctx, tx, a, changeInput{kind: kind, outcome: outcome, prevNext: prevNext, computed: computed, applied: applied,
		reason: req.Reason, wasOverdue: wasOverdue, prev: cur, cad: cad}, au)
	if err != nil {
		return err
	}
	cycle, lastOn, lastBy := 1, "", ""
	if cur != nil {
		cycle, lastOn, lastBy = cur.cycle, cur.lastOn, cur.lastBy
	}
	if err := writeScheduleTx(ctx, tx, a, cur != nil, cad, anchorOn, anchorKind, applied, cycle, lastOn, lastBy); err != nil {
		return err
	}
	d := changeDetail(ch)
	d["backfill_policy_id"], d["dry_run"] = target.PolicyID, req.DryRun
	if err := ipEmit(ctx, tx, a, "ip.review_schedule_changed", au, d); err != nil {
		return err
	}
	if req.DryRun {
		_ = tx.Rollback(ctx)
	} else if err := tx.Commit(ctx); err != nil {
		return err
	}
	switch outcome {
	case domain.OutcomeSet:
		res.Created++
	case domain.OutcomeMovedEarlier:
		res.MovedEarlier++
	case domain.OutcomeMovedLater:
		res.MovedLater++
	case domain.OutcomePreservedOverdue:
		res.PreservedOverdue++
	default:
		res.Unchanged++
	}
	if applied < today && !wasOverdue {
		res.BecameOverdue++
	}
	res.Changes = append(res.Changes, ch)
	return nil
}
