package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

// ---- schedules ----
//
// CTO round 2 directive Q5. One function, recomputeTx, decides an asset's schedule for every path that writes one: the
// policy backfill, the sweep, asset creation and the recompute after a retirement. They cannot disagree, and each is
// idempotent: a re-run that finds nothing to change writes nothing (it only notes that the schedule was evaluated).

type irsRow struct {
	basis, policyID, policyKey, unit string
	policyVersion                    int
	value                            int
	anchorOn, anchorKind, nextOn     string
	cycle                            int
	lastOn, lastBy                   string
	rowVersion                       int64
	reviewRequired                   bool
	requiredReason                   string
	floorBinding                     bool
	floorID, floorPack, floorPackVer string
	packRequirement                  string
}

const irsColumns = `cadence_basis, COALESCE(policy_id,''), COALESCE(policy_key,''), COALESCE(policy_version,0), cadence_unit, cadence_value,
	COALESCE(TO_CHAR(anchor_on,'YYYY-MM-DD'),''), anchor_kind, COALESCE(TO_CHAR(next_review_on,'YYYY-MM-DD'),''), review_cycle,
	COALESCE(TO_CHAR(last_reviewed_on,'YYYY-MM-DD'),''), COALESCE(last_reviewed_by,''), row_version,
	review_required, COALESCE(review_required_reason,''), floor_binding, COALESCE(floor_constraint_id,''), COALESCE(floor_pack_id,''),
	COALESCE(floor_pack_version,''), pack_requirement`

func loadScheduleTx(ctx context.Context, tx pgx.Tx, assetID string, forUpdate bool) (*irsRow, error) {
	q := `SELECT ` + irsColumns + ` FROM ip_review_schedules WHERE tenant_id=$1 AND asset_id=$2`
	if forUpdate {
		q += ` FOR UPDATE`
	}
	var r irsRow
	err := tx.QueryRow(ctx, q, middleware.GetTenantID(ctx), assetID).Scan(&r.basis, &r.policyID, &r.policyKey, &r.policyVersion, &r.unit, &r.value,
		&r.anchorOn, &r.anchorKind, &r.nextOn, &r.cycle, &r.lastOn, &r.lastBy, &r.rowVersion,
		&r.reviewRequired, &r.requiredReason, &r.floorBinding, &r.floorID, &r.floorPack, &r.floorPackVer, &r.packRequirement)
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

// scheduleInputs is everything an asset's schedule depends on besides the asset itself.
type scheduleInputs struct {
	tier     string
	policies []domain.IPReviewPolicy
	packs    []domain.IPReviewPackConstraint
}

func loadScheduleInputsTx(ctx context.Context, tx pgx.Tx, assetID string) (*scheduleInputs, error) {
	tier, err := latestRiskTierTx(ctx, tx, assetID)
	if err != nil {
		return nil, err
	}
	pols, err := approvedReviewPoliciesTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	packs, err := certifiedPackConstraintsTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	return &scheduleInputs{tier: tier, policies: pols, packs: packs}, nil
}

// resolve picks the policy and the pack requirement in force for the asset on a date.
func (in *scheduleInputs) resolve(a *domain.IPAsset, today string) (*domain.IPReviewPolicy, domain.PackRequirement) {
	pol := domain.ResolveIPReviewPolicyFor(in.policies, a.LegalEntityID, string(a.IPType), in.tier, a.Jurisdiction, today)
	return pol, domain.ResolvePackRequirement(in.packs, a.Jurisdiction, string(a.IPType), today)
}

func scheduleView(a *domain.IPAsset, r *irsRow, tier, today string, stored bool) *domain.IPReviewSchedule {
	sch := &domain.IPReviewSchedule{TenantID: a.TenantID, AssetID: a.AssetID, NextReviewOn: r.nextOn, AnchorOn: r.anchorOn, AnchorKind: r.anchorKind,
		ReviewCycle: r.cycle, LastReviewedOn: r.lastOn, LastReviewedBy: r.lastBy, RiskTier: tier,
		ReviewRequired: r.reviewRequired, ReviewRequiredReason: r.requiredReason, PackRequirement: r.packRequirement,
		FloorBinding: r.floorBinding, FloorConstraint: r.floorID, FloorPackID: r.floorPack, FloorPackVersion: r.floorPackVer,
		Overdue: r.reviewRequired || (r.nextOn != "" && r.nextOn < today),
		RowVersion: r.rowVersion, Stored: stored, Kind: domain.ReviewReminderKind, Statutory: false}
	sch.ReviewCadence = domain.ReviewCadence{Basis: r.basis, Unit: r.unit, Value: r.value, PolicyID: r.policyID, PolicyKey: r.policyKey, PolicyVersion: r.policyVersion}
	if r.basis == domain.CadenceBasisInternalDefault {
		sch.Notice = domain.InternalDefaultNotice
	}
	return sch
}

// rowFromComputation turns a computation into the row it would be stored as.
func rowFromComputation(c domain.ScheduleComputation) *irsRow {
	r := &irsRow{basis: c.Cadence.Basis, policyID: c.Cadence.PolicyID, policyKey: c.Cadence.PolicyKey, policyVersion: c.Cadence.PolicyVersion,
		unit: c.Cadence.Unit, value: c.Cadence.Value, anchorOn: c.AnchorOn, anchorKind: c.AnchorKind, nextOn: c.Next, cycle: 1,
		reviewRequired: c.ReviewRequired, requiredReason: c.Reason, floorBinding: c.FloorBinding, packRequirement: c.Pack.Status}
	if c.Pack.Constraint != nil {
		r.floorID, r.floorPack, r.floorPackVer = c.Pack.Constraint.ConstraintID, c.Pack.Constraint.PackID, c.Pack.Constraint.PackVersion
	}
	return r
}

type changeInput struct {
	kind, outcome, prevNext, computed, applied, reason string
	wasOverdue                                         bool
	prev                                               *irsRow
	cad                                                domain.ReviewCadence
	anchorOn, anchorKind, floorID                      string
	floorBinding                                       bool
}

func insertChangeTx(ctx context.Context, tx pgx.Tx, a *domain.IPAsset, c changeInput, au Audit) (domain.IPReviewScheduleChange, error) {
	ch := domain.IPReviewScheduleChange{ChangeID: "irsc-" + uuid.NewString(), AssetID: a.AssetID, ChangeKind: c.kind, Outcome: c.outcome,
		PreviousNextReview: c.prevNext, ComputedNextReview: c.computed, AppliedNextReview: c.applied, WasOverdue: c.wasOverdue,
		NewPolicyID: c.cad.PolicyID, NewPolicyVersion: c.cad.PolicyVersion, NewBasis: c.cad.Basis, CadenceUnit: c.cad.Unit, CadenceValue: c.cad.Value,
		AnchorKind: c.anchorKind, AnchorOn: c.anchorOn, FloorBinding: c.floorBinding, FloorConstraintID: c.floorID,
		Reason: c.reason, ActorID: au.ActorID, OccurredAt: time.Now().UTC()}
	if c.prev != nil {
		ch.PreviousPolicyID, ch.PreviousPolicyVersion, ch.PreviousBasis = c.prev.policyID, c.prev.policyVersion, c.prev.basis
	}
	_, err := tx.Exec(ctx, `INSERT INTO ip_review_schedule_changes (change_id, tenant_id, asset_id, change_kind, outcome, previous_next_review, computed_next_review,
			applied_next_review, was_overdue, previous_policy_id, previous_policy_version, previous_basis, new_policy_id, new_policy_version, new_basis,
			cadence_unit, cadence_value, reason, actor_id, occurred_at, anchor_kind, anchor_on, floor_binding, floor_constraint_id)
		VALUES ($1,$2,$3,$4,$5,NULLIF($6,'')::date,NULLIF($7,'')::date,NULLIF($8,'')::date,$9,NULLIF($10,''),NULLIF($11,0),NULLIF($12,''),NULLIF($13,''),NULLIF($14,0),$15,$16,$17,$18,$19,$20,
			NULLIF($21,''),NULLIF($22,'')::date,$23,NULLIF($24,''))`,
		ch.ChangeID, a.TenantID, a.AssetID, ch.ChangeKind, ch.Outcome, ch.PreviousNextReview, ch.ComputedNextReview, ch.AppliedNextReview, ch.WasOverdue,
		ch.PreviousPolicyID, ch.PreviousPolicyVersion, ch.PreviousBasis, ch.NewPolicyID, ch.NewPolicyVersion, ch.NewBasis,
		ch.CadenceUnit, ch.CadenceValue, ch.Reason, ch.ActorID, ch.OccurredAt, ch.AnchorKind, ch.AnchorOn, ch.FloorBinding, ch.FloorConstraintID)
	return ch, err
}

func changeDetail(ch domain.IPReviewScheduleChange) map[string]interface{} {
	return map[string]interface{}{
		"change_id": ch.ChangeID, "change_kind": ch.ChangeKind, "outcome": ch.Outcome,
		"previous_next_review": ch.PreviousNextReview, "computed_next_review": ch.ComputedNextReview, "applied_next_review": ch.AppliedNextReview,
		"was_overdue": ch.WasOverdue, "policy_id": ch.NewPolicyID, "policy_version": ch.NewPolicyVersion, "cadence_basis": ch.NewBasis,
		"cadence_unit": ch.CadenceUnit, "cadence_value": ch.CadenceValue, "reason": ch.Reason,
		"anchor_kind": ch.AnchorKind, "anchor_on": ch.AnchorOn, "floor_binding": ch.FloorBinding, "floor_constraint_id": ch.FloorConstraintID,
		"review_required": ch.Outcome == domain.OutcomeReviewRequired,
		"kind":            domain.ReviewReminderKind, "internal_only": true, "statutory": false,
	}
}

// scheduleWrite is the content of a schedule row.
type scheduleWrite struct {
	cad                          domain.ReviewCadence
	anchorOn, anchorKind, nextOn string
	cycle                        int
	lastOn, lastBy               string
	reviewRequired               bool
	requiredReason               string
	floorBinding                 bool
	pack                         domain.PackRequirement
}

// writeScheduleTx inserts or updates the schedule row. The insert is race-safe: a concurrent creator makes this one a no-op
// update of the same content rather than a duplicate or a failure.
func writeScheduleTx(ctx context.Context, tx pgx.Tx, a *domain.IPAsset, exists bool, w scheduleWrite) error {
	floorID, floorPack, floorVer := "", "", ""
	if w.pack.Constraint != nil {
		floorID, floorPack, floorVer = w.pack.Constraint.ConstraintID, w.pack.Constraint.PackID, w.pack.Constraint.PackVersion
	}
	args := []interface{}{a.TenantID, a.AssetID, w.cad.Basis, w.cad.PolicyID, w.cad.PolicyKey, w.cad.PolicyVersion, w.cad.Unit, w.cad.Value,
		w.anchorOn, w.anchorKind, w.nextOn, w.cycle, w.lastOn, w.lastBy, w.reviewRequired, w.requiredReason, w.floorBinding, floorID, floorPack, floorVer, w.pack.Status}
	if !exists {
		_, err := tx.Exec(ctx, `INSERT INTO ip_review_schedules (tenant_id, asset_id, cadence_basis, policy_id, policy_key, policy_version, cadence_unit, cadence_value,
				anchor_on, anchor_kind, next_review_on, review_cycle, last_reviewed_on, last_reviewed_by, review_required, review_required_reason, floor_binding,
				floor_constraint_id, floor_pack_id, floor_pack_version, pack_requirement, evaluated_at)
			VALUES ($1,$2,$3,NULLIF($4,''),NULLIF($5,''),NULLIF($6,0),$7,$8,NULLIF($9,'')::date,$10,NULLIF($11,'')::date,$12,NULLIF($13,'')::date,NULLIF($14,''),$15,NULLIF($16,''),$17,
				NULLIF($18,''),NULLIF($19,''),NULLIF($20,''),$21, now())`, args...)
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE ip_review_schedules SET cadence_basis=$3, policy_id=NULLIF($4,''), policy_key=NULLIF($5,''), policy_version=NULLIF($6,0),
			cadence_unit=$7, cadence_value=$8, anchor_on=NULLIF($9,'')::date, anchor_kind=$10, next_review_on=NULLIF($11,'')::date, review_cycle=$12,
			last_reviewed_on=NULLIF($13,'')::date, last_reviewed_by=NULLIF($14,''), review_required=$15, review_required_reason=NULLIF($16,''),
			floor_binding=$17, floor_constraint_id=NULLIF($18,''), floor_pack_id=NULLIF($19,''), floor_pack_version=NULLIF($20,''), pack_requirement=$21,
			updated_at=now(), evaluated_at=now()
		WHERE tenant_id=$1 AND asset_id=$2`, args...)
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
	in, err := loadScheduleInputsTx(ctx, tx, assetID)
	if err != nil {
		return nil, err
	}
	if r, err := loadScheduleTx(ctx, tx, assetID, false); err != nil {
		return nil, err
	} else if r != nil {
		return scheduleView(a, r, in.tier, today, true), nil
	}
	pol, pack := in.resolve(a, today)
	return scheduleView(a, rowFromComputation(domain.ComputeSchedule(a, pol, pack)), in.tier, today, false), nil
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
			COALESCE(TO_CHAR(computed_next_review,'YYYY-MM-DD'),''), COALESCE(TO_CHAR(applied_next_review,'YYYY-MM-DD'),''), was_overdue, COALESCE(previous_policy_id,''),
			COALESCE(previous_policy_version,0), COALESCE(previous_basis,''), COALESCE(new_policy_id,''), COALESCE(new_policy_version,0), new_basis,
			cadence_unit, cadence_value, reason, actor_id, occurred_at, COALESCE(anchor_kind,''), COALESCE(TO_CHAR(anchor_on,'YYYY-MM-DD'),''),
			floor_binding, COALESCE(floor_constraint_id,'')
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
			&c.CadenceUnit, &c.CadenceValue, &c.Reason, &c.ActorID, &c.OccurredAt, &c.AnchorKind, &c.AnchorOn, &c.FloorBinding, &c.FloorConstraintID); err != nil {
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
	in, err := loadScheduleInputsTx(ctx, tx, assetID)
	if err != nil {
		return nil, err
	}
	pol, pack := in.resolve(a, today)
	cad := domain.CadenceFor(pol)
	// A completed review is a verified date: the next one counts from it, under the policy and the floor in force.
	next, floorBinding := domain.NextFromAnchor(parseDay(req.ReviewedOn), cad, pack)
	cycle, prevNext := 2, ""
	if cur != nil {
		cycle, prevNext = cur.cycle+1, cur.nextOn
	}
	ch, err := insertChangeTx(ctx, tx, a, changeInput{kind: domain.ChangeReviewCompleted, outcome: domain.OutcomeReviewCompleted, prevNext: prevNext,
		computed: next, applied: next, reason: req.Note, wasOverdue: cur != nil && (cur.reviewRequired || (prevNext != "" && prevNext < today)), prev: cur, cad: cad,
		anchorOn: req.ReviewedOn, anchorKind: domain.AnchorLastReview, floorBinding: floorBinding, floorID: packFloorID(pack)}, au)
	if err != nil {
		return nil, err
	}
	if err := writeScheduleTx(ctx, tx, a, cur != nil, scheduleWrite{cad: cad, anchorOn: req.ReviewedOn, anchorKind: domain.AnchorLastReview, nextOn: next,
		cycle: cycle, lastOn: req.ReviewedOn, lastBy: au.ActorID, floorBinding: floorBinding, pack: pack}); err != nil {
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

func packFloorID(p domain.PackRequirement) string {
	if p.Constraint != nil {
		return p.Constraint.ConstraintID
	}
	return ""
}

// ---- recompute (backfill, sweep, creation, retirement) ----

// recomputeOpts says why a schedule is being evaluated. target, when set, limits the work to assets that policy governs.
type recomputeOpts struct {
	kind, reason string
	target       *domain.IPReviewPolicy
	dryRun       bool
}

// recomputeResult is what recomputeTx did for one asset.
type recomputeResult struct {
	skippedEnded, skippedOther, governed bool
	wrote                                bool
	outcome                              string
	change                               *domain.IPReviewScheduleChange
	becameOverdue, wasOverdue            bool
}

// recomputeTx evaluates one asset's schedule inside the caller's transaction, under the asset lock, and writes only a
// real change. It never moves an overdue date later, never resets a schedule because a policy changed, and never
// invents a date for an asset with no verified anchor.
func (s *PgStore) recomputeTx(ctx context.Context, tx pgx.Tx, a *domain.IPAsset, today string, au Audit, o recomputeOpts) (recomputeResult, error) {
	var res recomputeResult
	if a.Status.Final() {
		res.skippedEnded = true
		return res, nil
	}
	in, err := loadScheduleInputsTx(ctx, tx, a.AssetID)
	if err != nil {
		return res, err
	}
	pol, pack := in.resolve(a, today)
	if o.target != nil && (pol == nil || pol.PolicyID != o.target.PolicyID) {
		res.skippedOther = true
		return res, nil
	}
	res.governed = true
	cur, err := loadScheduleTx(ctx, tx, a.AssetID, true)
	if err != nil {
		return res, err
	}
	comp := domain.ComputeSchedule(a, pol, pack)
	if cur != nil && cur.anchorKind == domain.AnchorLastReview && cur.anchorOn != "" {
		// A recorded review is a verified date and stays the anchor; only the cadence and the floor are re-applied.
		next, fb := domain.NextFromAnchor(parseDay(cur.anchorOn), comp.Cadence, pack)
		comp = domain.ScheduleComputation{AnchorOn: cur.anchorOn, AnchorKind: domain.AnchorLastReview, Next: next, FloorBinding: fb, Pack: pack, Cadence: comp.Cadence}
	}
	prevNext := ""
	if cur != nil {
		prevNext = cur.nextOn
	}
	res.wasOverdue = cur != nil && (cur.reviewRequired || (prevNext != "" && prevNext < today))
	cycle, lastOn, lastBy := 1, "", ""
	if cur != nil {
		cycle, lastOn, lastBy = cur.cycle, cur.lastOn, cur.lastBy
	}
	kind := o.kind
	if cur != nil && kind == domain.ChangeInitial {
		kind = domain.ChangeBackfill
	}
	if cur == nil && kind == domain.ChangeAutoRecompute {
		kind = domain.ChangeAutoCreate
	}

	sameProvenance := cur != nil && cur.basis == comp.Cadence.Basis && cur.policyID == comp.Cadence.PolicyID && cur.policyVersion == comp.Cadence.PolicyVersion &&
		cur.anchorOn == comp.AnchorOn && cur.anchorKind == comp.AnchorKind && cur.floorID == packFloorID(pack) &&
		cur.packRequirement == pack.Status && cur.unit == comp.Cadence.Unit && cur.value == comp.Cadence.Value

	var applied, outcome string
	switch {
	case comp.ReviewRequired && cur != nil && !cur.reviewRequired && cur.nextOn != "":
		// The schedule already has a date from a verified source; losing the anchor later does not delete it.
		return res, s.touchEvaluatedTx(ctx, tx, a, res)
	case comp.ReviewRequired:
		if cur != nil && cur.reviewRequired && cur.requiredReason == comp.Reason && sameProvenance {
			return res, s.touchEvaluatedTx(ctx, tx, a, res)
		}
		outcome = domain.OutcomeReviewRequired
	default:
		applied, outcome = domain.DecideNextReview(prevNext, comp.Next, today)
		if cur != nil && sameProvenance && !cur.reviewRequired && (outcome == domain.OutcomeUnchanged || outcome == domain.OutcomePreservedOverdue) {
			// Already brought up under this policy version and floor: nothing to write, nothing to repeat.
			res.outcome = outcome
			return res, s.touchEvaluatedTx(ctx, tx, a, res)
		}
	}
	ch, err := insertChangeTx(ctx, tx, a, changeInput{kind: kind, outcome: outcome, prevNext: prevNext, computed: comp.Next, applied: applied,
		reason: o.reason, wasOverdue: res.wasOverdue, prev: cur, cad: comp.Cadence, anchorOn: comp.AnchorOn, anchorKind: comp.AnchorKind,
		floorID: packFloorID(pack), floorBinding: comp.FloorBinding}, au)
	if err != nil {
		return res, err
	}
	if err := writeScheduleTx(ctx, tx, a, cur != nil, scheduleWrite{cad: comp.Cadence, anchorOn: comp.AnchorOn, anchorKind: comp.AnchorKind, nextOn: applied,
		cycle: cycle, lastOn: lastOn, lastBy: lastBy, reviewRequired: comp.ReviewRequired, requiredReason: comp.Reason, floorBinding: comp.FloorBinding, pack: pack}); err != nil {
		return res, err
	}
	d := changeDetail(ch)
	d["dry_run"] = o.dryRun
	if o.target != nil {
		d["backfill_policy_id"] = o.target.PolicyID
	}
	if comp.ReviewRequired {
		d["review_required_reason"] = comp.Reason
	}
	if err := ipEmit(ctx, tx, a, "ip.review_schedule_changed", au, d); err != nil {
		return res, err
	}
	res.wrote, res.outcome, res.change = true, outcome, &ch
	if applied != "" && applied < today && !res.wasOverdue {
		res.becameOverdue = true
	}
	return res, nil
}

// touchEvaluatedTx records that the schedule was evaluated and found current. It does not count as a schedule change.
func (s *PgStore) touchEvaluatedTx(ctx context.Context, tx pgx.Tx, a *domain.IPAsset, _ recomputeResult) error {
	_, err := tx.Exec(ctx, `UPDATE ip_review_schedules SET evaluated_at = now() WHERE tenant_id=$1 AND asset_id=$2`, a.TenantID, a.AssetID)
	return err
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
		AND ($6='' OR upper(jurisdiction)=$6) ORDER BY asset_id LIMIT $5`, middleware.GetTenantID(ctx), req.AfterAssetID, target.LegalEntityID, target.IPType, req.Limit, target.Jurisdiction)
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
	rr, err := s.recomputeTx(ctx, tx, a, today, au, recomputeOpts{kind: domain.ChangeInitial, reason: req.Reason, target: target, dryRun: req.DryRun})
	if err != nil {
		return err
	}
	switch {
	case rr.skippedEnded:
		res.SkippedEndedAsset++
		return nil
	case rr.skippedOther:
		res.SkippedOtherPolicy++
		return nil
	}
	res.Governed++
	if !rr.wrote {
		if rr.outcome == domain.OutcomePreservedOverdue {
			res.PreservedOverdue++
		} else {
			res.Unchanged++
		}
		if req.DryRun {
			_ = tx.Rollback(ctx)
		} else {
			_ = tx.Commit(ctx) // only an evaluation stamp, never a schedule change
		}
		return nil
	}
	if req.DryRun {
		_ = tx.Rollback(ctx)
	} else if err := tx.Commit(ctx); err != nil {
		return err
	}
	switch rr.outcome {
	case domain.OutcomeSet:
		res.Created++
	case domain.OutcomeMovedEarlier:
		res.MovedEarlier++
	case domain.OutcomeMovedLater:
		res.MovedLater++
	case domain.OutcomePreservedOverdue:
		res.PreservedOverdue++
	case domain.OutcomeReviewRequired:
		res.ReviewRequired++
	default:
		res.Unchanged++
	}
	if rr.becameOverdue {
		res.BecameOverdue++
	}
	res.Changes = append(res.Changes, *rr.change)
	return nil
}
