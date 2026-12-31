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

// IPReviewFloorStore is CTO round 2 directive Q5: the certified mandatory pack constraints that put a floor under a
// tenant's review cadence, the retirement of a cadence policy, and the automatic maintenance of schedules.
type IPReviewFloorStore interface {
	CreateIPReviewPackConstraint(ctx context.Context, c *domain.IPReviewPackConstraint, a Audit) error
	GetIPReviewPackConstraint(ctx context.Context, id string) (*domain.IPReviewPackConstraint, error)
	ListIPReviewPackConstraints(ctx context.Context, status, jurisdiction string) ([]domain.IPReviewPackConstraint, error)
	CertifyIPReviewPackConstraint(ctx context.Context, id, note string, a Audit) (*domain.IPReviewPackConstraint, error)
	RetireIPReviewPackConstraint(ctx context.Context, id, reason string, a Audit) (*domain.IPReviewPackConstraint, error)

	// PreviewIPReviewPolicyRetirement says what retiring the policy would change. It writes nothing.
	PreviewIPReviewPolicyRetirement(ctx context.Context, id, successorID, exceptionRef, today string) (*domain.RetirementImpact, error)
	// RetireIPReviewPolicy retires a policy. An APPROVED policy needs a successor in force or a recorded exception, the
	// digest of the preview the retirer saw, and a retirer who is neither its author nor its approver. Afterwards the
	// schedules it governed are recomputed (RecomputeResult says how many, and whether any are left for the sweep).
	RetireIPReviewPolicy(ctx context.Context, id string, req domain.RetireIPReviewPolicyRequest, today string, a Audit) (*RetireResult, error)
	// RecordIPReviewRetirementBlocked writes the blocked-action event for a retirement refused for want of a successor.
	RecordIPReviewRetirementBlocked(ctx context.Context, id, reason string, a Audit) error
}

var _ IPReviewFloorStore = (*PgStore)(nil)

// RetireResult is a retired policy and what the recompute did to the schedules it governed.
type RetireResult struct {
	Policy            *domain.IPReviewPolicy `json:"policy"`
	Recomputed        int                    `json:"recomputed"`
	StillPending      int                    `json:"still_pending"`
	RecomputeNotice   string                 `json:"recompute_notice"`
}

const pcColumns = `constraint_id, tenant_id, constraint_key, constraint_version, jurisdiction, COALESCE(ip_type,''), requirement,
	COALESCE(max_unit,''), COALESCE(max_value,0), COALESCE(required_anchor,''), pack_id, pack_version, legal_source_ref,
	TO_CHAR(effective_from,'YYYY-MM-DD'), status, authored_by, authored_at, certified_by, certified_at, certification_note,
	retired_by, retired_at, retirement_reason, row_version, pack_lookup_status, pack_lookup_detail, pack_lookup_at`

func scanPC(row pgx.Row) (*domain.IPReviewPackConstraint, error) {
	var c domain.IPReviewPackConstraint
	var lookupDetail []byte
	if err := row.Scan(&c.ConstraintID, &c.TenantID, &c.ConstraintKey, &c.ConstraintVersion, &c.Jurisdiction, &c.IPType, &c.Requirement,
		&c.MaxUnit, &c.MaxValue, &c.RequiredAnchor, &c.PackID, &c.PackVersion, &c.LegalSourceRef, &c.EffectiveFrom, &c.Status,
		&c.AuthoredBy, &c.AuthoredAt, &c.CertifiedBy, &c.CertifiedAt, &c.CertificationNote, &c.RetiredBy, &c.RetiredAt, &c.RetirementReason, &c.RowVersion, &c.PackLookupStatus, &lookupDetail, &c.PackLookupAt); err != nil {
		return nil, err
	}
	if len(lookupDetail) > 0 {
		c.PackLookupDetail = json.RawMessage(lookupDetail)
	}
	c.Notice = domain.PackNotice
	return &c, nil
}

func certifiedPackConstraintsTx(ctx context.Context, tx pgx.Tx) ([]domain.IPReviewPackConstraint, error) {
	rows, err := tx.Query(ctx, `SELECT `+pcColumns+` FROM ip_review_pack_constraints WHERE tenant_id=$1 AND status='CERTIFIED'`, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.IPReviewPackConstraint
	for rows.Next() {
		c, err := scanPC(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func pcEmit(ctx context.Context, tx pgx.Tx, c *domain.IPReviewPackConstraint, eventType string, a Audit, extra map[string]interface{}) error {
	if a.ActorID == "" {
		return errors.New("ip review pack constraint: actor is required")
	}
	id := uuid.NewString()
	rv, rvErr := eventRowVersion(ctx, tx, "ip_review_pack_constraints", "constraint_id", c.ConstraintID, c.TenantID)
	if rvErr != nil {
		return fmt.Errorf("emit event row version: %w", rvErr)
	}
	payload := map[string]interface{}{"constraint": c}
	for k, v := range extra {
		payload[k] = v
	}
	_, err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: "ip_review_pack_constraint", AggregateID: c.ConstraintID, EventType: eventType,
		TenantID: c.TenantID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
		Payload: events.Canonical(events.NewEvent(id, events.PublishParams{
			AggregateRowVersion: rv, EventType: eventType, TenantID: c.TenantID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
			Payload: map[string]interface{}{"constraint_id": c.ConstraintID, "constraint_key": c.ConstraintKey, "constraint_version": c.ConstraintVersion,
				"jurisdiction": c.Jurisdiction, "pack_id": c.PackID, "pack_version": c.PackVersion, "status": c.Status, "detail": payload},
		})),
	})
	if err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	return nil
}

func (s *PgStore) CreateIPReviewPackConstraint(ctx context.Context, c *domain.IPReviewPackConstraint, a Audit) error {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenant := middleware.GetTenantID(ctx)
	var last int
	var jur, typ string
	err = tx.QueryRow(ctx, `SELECT constraint_version, jurisdiction, COALESCE(ip_type,'') FROM ip_review_pack_constraints
		WHERE tenant_id=$1 AND constraint_key=$2 ORDER BY constraint_version DESC LIMIT 1 FOR UPDATE`, tenant, c.ConstraintKey).Scan(&last, &jur, &typ)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return err
	case jur != c.Jurisdiction || typ != c.IPType:
		return reviewErr(409, domain.CodePackConstraintBad, "constraint_key already names a constraint for a different scope; use a new constraint_key")
	}
	c.TenantID, c.ConstraintID, c.ConstraintVersion = tenant, "irpc-"+uuid.NewString(), last+1
	c.Status, c.AuthoredBy, c.AuthoredAt, c.RowVersion, c.Notice = domain.PackStatusDraft, a.ActorID, time.Now().UTC(), 1, domain.PackNotice
	if _, err := tx.Exec(ctx, `INSERT INTO ip_review_pack_constraints (constraint_id, tenant_id, constraint_key, constraint_version, jurisdiction, ip_type,
			requirement, max_unit, max_value, required_anchor, pack_id, pack_version, legal_source_ref, effective_from, status, authored_by, authored_at)
		VALUES ($1,$2,$3,$4,$5,NULLIF($6,''),$7,NULLIF($8,''),NULLIF($9,0),NULLIF($10,''),$11,$12,$13,$14,'DRAFT',$15,$16)`,
		c.ConstraintID, c.TenantID, c.ConstraintKey, c.ConstraintVersion, c.Jurisdiction, c.IPType, c.Requirement, c.MaxUnit, c.MaxValue, c.RequiredAnchor,
		c.PackID, c.PackVersion, c.LegalSourceRef, c.EffectiveFrom, c.AuthoredBy, c.AuthoredAt); err != nil {
		return fmt.Errorf("insert ip review pack constraint: %w", err)
	}
	if err := pcEmit(ctx, tx, c, "ip.review_pack_constraint.drafted", a, nil); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PgStore) GetIPReviewPackConstraint(ctx context.Context, id string) (*domain.IPReviewPackConstraint, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := scanPC(tx.QueryRow(ctx, `SELECT `+pcColumns+` FROM ip_review_pack_constraints WHERE constraint_id=$1 AND tenant_id=$2`, id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrIPReviewPackConstraintNotFound
	}
	return c, err
}

func (s *PgStore) ListIPReviewPackConstraints(ctx context.Context, status, jurisdiction string) ([]domain.IPReviewPackConstraint, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+pcColumns+` FROM ip_review_pack_constraints WHERE tenant_id=$1 AND ($2='' OR status=$2) AND ($3='' OR jurisdiction=$3)
		ORDER BY constraint_key, constraint_version`, middleware.GetTenantID(ctx), status, strings.ToUpper(jurisdiction))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.IPReviewPackConstraint{}
	for rows.Next() {
		c, err := scanPC(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func lockPCTx(ctx context.Context, tx pgx.Tx, id string) (*domain.IPReviewPackConstraint, error) {
	c, err := scanPC(tx.QueryRow(ctx, `SELECT `+pcColumns+` FROM ip_review_pack_constraints WHERE constraint_id=$1 AND tenant_id=$2 FOR UPDATE`, id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrIPReviewPackConstraintNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := checkExpectedVersion(ctx, c.RowVersion); err != nil {
		return nil, err
	}
	return c, nil
}

func (s *PgStore) CertifyIPReviewPackConstraint(ctx context.Context, id, note string, a Audit) (*domain.IPReviewPackConstraint, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := lockPCTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if c.Status != domain.PackStatusDraft {
		return nil, reviewErr(409, domain.CodePackNotDecidable, "only a DRAFT pack constraint can be certified")
	}
	if domain.SameSubject(a.ActorID, c.AuthoredBy) {
		return nil, reviewErr(403, domain.CodePackSelfCertify, "the author of a pack constraint may not certify it")
	}
	var clash string
	err = tx.QueryRow(ctx, `SELECT constraint_id FROM ip_review_pack_constraints WHERE tenant_id=$1 AND status='CERTIFIED' AND jurisdiction=$2
		AND COALESCE(ip_type,'')=$3 AND effective_from=$4`, c.TenantID, c.Jurisdiction, c.IPType, c.EffectiveFrom).Scan(&clash)
	if err == nil {
		return nil, reviewErr(409, domain.CodePackConflict, "a certified constraint for this scope already takes effect on "+c.EffectiveFrom+" ("+clash+"); retire it or choose another effective_from")
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	note = strings.TrimSpace(note)
	// Directive S10: what the jurisdiction-rules-svc lookup said is recorded with the certification. A certification made
	// without a lookup in its context is NOT_CHECKED (the handler never lets that happen); a lookup that did not verify
	// the pack is refused here as well.
	lookupStatus, lookupDetail := "NOT_CHECKED", []byte(nil)
	if lk, ok := packLookupFrom(ctx); ok {
		if !lk.OK() {
			return nil, reviewErr(422, lk.Code(), "the pack could not be verified in jurisdiction-rules-svc ("+string(lk.Status)+"): "+lk.Reason)
		}
		lookupStatus = "VERIFIED"
		lookupDetail, _ = json.Marshal(lk)
	}
	if _, err := tx.Exec(ctx, `UPDATE ip_review_pack_constraints SET status='CERTIFIED', certified_by=$1, certified_at=now(), certification_note=NULLIF($2,''), updated_at=now(),
			pack_lookup_status=$5, pack_lookup_detail=$6, pack_lookup_at=CASE WHEN $5='VERIFIED' THEN now() END
		WHERE constraint_id=$3 AND tenant_id=$4`, a.ActorID, note, id, c.TenantID, lookupStatus, lookupDetail); err != nil {
		return nil, err
	}
	out, err := scanPC(tx.QueryRow(ctx, `SELECT `+pcColumns+` FROM ip_review_pack_constraints WHERE constraint_id=$1 AND tenant_id=$2`, id, c.TenantID))
	if err != nil {
		return nil, err
	}
	if err := pcEmit(ctx, tx, out, "ip.review_pack_constraint.certified", a, nil); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

func (s *PgStore) RetireIPReviewPackConstraint(ctx context.Context, id, reason string, a Audit) (*domain.IPReviewPackConstraint, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, reviewErr(422, domain.CodePackConstraintBad, "reason is required to retire a pack constraint")
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := lockPCTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if c.Status == domain.PackStatusRetired {
		return nil, reviewErr(409, domain.CodePackNotDecidable, "pack constraint is already RETIRED")
	}
	if _, err := tx.Exec(ctx, `UPDATE ip_review_pack_constraints SET status='RETIRED', retired_by=$1, retired_at=now(), retirement_reason=$2, updated_at=now()
		WHERE constraint_id=$3 AND tenant_id=$4`, a.ActorID, reason, id, c.TenantID); err != nil {
		return nil, err
	}
	out, err := scanPC(tx.QueryRow(ctx, `SELECT `+pcColumns+` FROM ip_review_pack_constraints WHERE constraint_id=$1 AND tenant_id=$2`, id, c.TenantID))
	if err != nil {
		return nil, err
	}
	if err := pcEmit(ctx, tx, out, "ip.review_pack_constraint.retired", a, map[string]interface{}{"reason": reason}); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

// checkPolicyAgainstPackFloorTx refuses to approve a policy whose legal requirement is not known, or whose cadence is
// clearly looser than the certified pack allows. Unknown is not "none": the pack owner must certify one or the other.
func checkPolicyAgainstPackFloorTx(ctx context.Context, tx pgx.Tx, p *domain.IPReviewPolicy) error {
	packs, err := certifiedPackConstraintsTx(ctx, tx)
	if err != nil {
		return err
	}
	jur := p.Jurisdiction
	if jur == "" {
		jur = domain.PackConstraintAnyJuris
	}
	req := domain.ResolvePackRequirement(packs, jur, p.IPType, p.EffectiveFrom)
	if req.Constraint != nil && req.Constraint.PackLookupStatus != "VERIFIED" {
		return reviewErr(409, domain.CodePackNotValidated, "the certified pack constraint ("+req.Constraint.ConstraintKey+" v"+fmt.Sprint(req.Constraint.ConstraintVersion)+
			") was never validated against jurisdiction-rules-svc (pack_lookup_status "+req.Constraint.PackLookupStatus+"), so the policy cannot be approved against it; certify a new version after the pack lookup")
	}
	switch {
	case req.Status == domain.PackRequirementUnknown:
		return reviewErr(409, domain.CodePackRequirementNone, "no certified pack record states whether a review is required for jurisdiction "+jur+
			"; the legal requirement is unknown, so the policy cannot be approved. Ask the pack owner to certify a constraint (or NONE_REQUIRED) first")
	case domain.LooserThanFloor(p.CadenceUnit, p.CadenceValue, req.Constraint):
		return reviewErr(409, domain.CodePolicyBelowFloor, fmt.Sprintf("the cadence is longer than the certified pack allows (%d %s, pack %s version %s): a policy may review more often than the pack, never less often",
			req.Constraint.MaxValue, req.Constraint.MaxUnit, req.Constraint.PackID, req.Constraint.PackVersion))
	}
	return nil
}

// ---- retirement ----

func (s *PgStore) previewRetirementTx(ctx context.Context, tx pgx.Tx, p *domain.IPReviewPolicy, successorID, exceptionRef, today string) (*domain.RetirementImpact, error) {
	imp := &domain.RetirementImpact{PolicyID: p.PolicyID, PolicyKey: p.PolicyKey, PolicyVersion: p.PolicyVersion, PolicyRowVersion: p.RowVersion,
		Status: p.Status, SuccessorPolicyID: successorID, ExceptionRef: exceptionRef, Preserves: domain.RetirementPreserves}
	if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE review_required OR next_review_on < $3::date) FROM ip_review_schedules
		WHERE tenant_id=$1 AND policy_id=$2`, p.TenantID, p.PolicyID, today).Scan(&imp.GovernedSchedules, &imp.OverdueSchedules); err != nil {
		return nil, err
	}
	switch {
	case p.Status != "APPROVED":
		// A DRAFT governs nothing: discarding it needs no successor.
	case successorID == "" && exceptionRef == "":
		imp.Blocked, imp.BlockedReason = true, "no successor policy and no governed exception: the retirement is blocked"
	case successorID != "":
		succ, err := scanIRP(tx.QueryRow(ctx, `SELECT `+irpColumns+` FROM ip_review_policies WHERE policy_id=$1 AND tenant_id=$2`, successorID, p.TenantID))
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			imp.Blocked, imp.BlockedReason = true, "the successor policy does not exist"
		case err != nil:
			return nil, err
		case succ.PolicyID == p.PolicyID:
			imp.Blocked, imp.BlockedReason = true, "a policy cannot succeed itself"
		default:
			imp.SuccessorInForce = succ.Status == "APPROVED" && succ.EffectiveFrom <= today
			imp.SuccessorCoversScope = domain.SuccessorCovers(succ, p)
			futureApproved := succ.Status == "APPROVED" && succ.EffectiveFrom > today
			block := func(code, why string) { imp.Blocked, imp.BlockedCode, imp.BlockedReason = true, code, why }
			switch {
			case futureApproved && exceptionRef != "":
				// L10: a future-dated successor is accepted only through the governed exception route.
				imp.ExceptionRoute = true
				if !imp.SuccessorCoversScope {
					block(domain.CodeRetirementBlocked, "the successor's scope does not cover everything the retiring policy governs")
				}
			case !imp.SuccessorInForce:
				block(domain.CodeRetirementSuccessorLate, "the successor must already be in force (an APPROVED policy whose effective_from has begun), so no coverage gap opens; a future-dated successor needs the governed exception route (exception_ref, signed risk acceptance, expiry, compensating controls)")
			case exceptionRef != "":
				block(domain.CodeRetirementBlocked, "the successor is already in force, so no exception is needed; send successor_policy_id alone")
			case !imp.SuccessorCoversScope:
				block(domain.CodeRetirementBlocked, "the successor's scope does not cover everything the retiring policy governs")
			}
		}
	}
	imp.Digest = imp.ComputeImpactDigest()
	return imp, nil
}

func (s *PgStore) PreviewIPReviewPolicyRetirement(ctx context.Context, id, successorID, exceptionRef, today string) (*domain.RetirementImpact, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := scanIRP(tx.QueryRow(ctx, `SELECT `+irpColumns+` FROM ip_review_policies WHERE policy_id=$1 AND tenant_id=$2`, id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrIPReviewPolicyNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.previewRetirementTx(ctx, tx, p, strings.TrimSpace(successorID), strings.TrimSpace(exceptionRef), today)
}

func (s *PgStore) RecordIPReviewRetirementBlocked(ctx context.Context, id, reason string, a Audit) error {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := scanIRP(tx.QueryRow(ctx, `SELECT `+irpColumns+` FROM ip_review_policies WHERE policy_id=$1 AND tenant_id=$2`, id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrIPReviewPolicyNotFound
	}
	if err != nil {
		return err
	}
	evID := uuid.NewString()
	rv, rvErr := eventRowVersion(ctx, tx, "ip_review_policies", "policy_id", p.PolicyID, p.TenantID)
	if rvErr != nil {
		return fmt.Errorf("emit event row version: %w", rvErr)
	}
	if _, err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: evID, AggregateType: "ip_review_policy", AggregateID: p.PolicyID, EventType: "ip.review_policy.retirement_blocked",
		TenantID: p.TenantID, LegalEntityID: p.LegalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
		Payload: events.Canonical(events.NewEvent(evID, events.PublishParams{
			AggregateRowVersion: rv, EventType: "ip.review_policy.retirement_blocked", TenantID: p.TenantID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
			Payload: map[string]interface{}{"policy_id": p.PolicyID, "policy_key": p.PolicyKey, "policy_version": p.PolicyVersion, "blocked_reason": reason,
				"action_required": "name a successor policy in force or record a governed exception, then retire again"},
		})),
	}); err != nil {
		return fmt.Errorf("emit ip.review_policy.retirement_blocked: %w", err)
	}
	return tx.Commit(ctx)
}

func (s *PgStore) RetireIPReviewPolicy(ctx context.Context, id string, req domain.RetireIPReviewPolicyRequest, today string, a Audit) (*RetireResult, error) {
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
	wasApproved := p.Status == "APPROVED"
	succID, excRef, digest := "", "", ""
	var risk *domain.RiskAcceptance
	if wasApproved {
		if domain.SameSubject(a.ActorID, p.AuthoredBy) || (p.ApprovedBy != nil && domain.SameSubject(a.ActorID, *p.ApprovedBy)) {
			return nil, reviewErr(403, domain.CodeRetirementNotIndep, "retiring an approved policy needs someone other than its author and its approver")
		}
		succID, excRef = req.SuccessorPolicyID, req.ExceptionRef
		if risk, err = req.ValidateException(today, a.ActorID); err != nil {
			return nil, err
		}
		imp, err := s.previewRetirementTx(ctx, tx, p, succID, excRef, today)
		if err != nil {
			return nil, err
		}
		if imp.Blocked {
			code := imp.BlockedCode
			if code == "" {
				code = domain.CodeRetirementBlocked
			}
			return nil, reviewErr(422, code, imp.BlockedReason)
		}
		if req.ImpactDigest != imp.Digest {
			return nil, reviewErr(409, domain.CodeRetirementImpactStale, "the impact changed since the preview was read (or the digest is wrong); read the preview again and confirm")
		}
		digest = imp.Digest
	}
	if _, err := tx.Exec(ctx, `UPDATE ip_review_policies SET status='RETIRED', retired_by=$1, retired_at=now(), retirement_reason=$2,
			successor_policy_id=NULLIF($3,''), retirement_exception_ref=NULLIF($4,''), retirement_impact_digest=NULLIF($5,''),
			retirement_risk_acceptance=$8, updated_at=now()
		WHERE policy_id=$6 AND tenant_id=$7`, a.ActorID, req.Reason, succID, excRef, digest, id, p.TenantID, riskJSON(risk)); err != nil {
		return nil, err
	}
	out, err := scanIRP(tx.QueryRow(ctx, `SELECT `+irpColumns+` FROM ip_review_policies WHERE policy_id=$1 AND tenant_id=$2`, id, p.TenantID))
	if err != nil {
		return nil, err
	}
	if err := irpHistoryTx(ctx, tx, out, "RETIRED", req.Reason, a); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	res := &RetireResult{Policy: out, RecomputeNotice: domain.RetirementPreserves}
	if wasApproved {
		res.Recomputed, res.StillPending = s.recomputeAfterRetirement(ctx, id, today, a)
	}
	return res, nil
}

// recomputeAfterRetirement recomputes, a page at a time, every schedule that still points at the retired policy. It is
// idempotent (a schedule already recomputed no longer points there) and anything it cannot finish is left for the sweep,
// which finds schedules of a RETIRED policy.
func (s *PgStore) recomputeAfterRetirement(ctx context.Context, policyID, today string, a Audit) (done, pending int) {
	for page := 0; page < 200; page++ {
		tx, err := s.beginTenant(ctx)
		if err != nil {
			return done, -1
		}
		rows, err := tx.Query(ctx, `SELECT s.asset_id FROM ip_review_schedules s JOIN ip_assets a ON a.tenant_id = s.tenant_id AND a.asset_id = s.asset_id
			WHERE s.tenant_id=$1 AND s.policy_id=$2 AND a.status IN ('UNREGISTERED','PENDING','REGISTERED') ORDER BY s.asset_id LIMIT 200`, middleware.GetTenantID(ctx), policyID)
		if err != nil {
			_ = tx.Rollback(ctx)
			return done, -1
		}
		var ids []string
		for rows.Next() {
			var x string
			if rows.Scan(&x) == nil {
				ids = append(ids, x)
			}
		}
		rows.Close()
		_ = tx.Rollback(ctx)
		if len(ids) == 0 {
			return done, 0
		}
		progressed := 0
		for _, aid := range ids {
			if err := s.recomputeOneAsset(ctx, aid, today, a, recomputeOpts{kind: domain.ChangeRetirementRecompute, reason: "recomputed after the governing review policy was retired"}); err == nil {
				progressed++
			}
		}
		done += progressed
		if progressed == 0 {
			return done, len(ids)
		}
	}
	return done, -1
}

// recomputeOneAsset evaluates one asset in its own transaction.
func (s *PgStore) recomputeOneAsset(ctx context.Context, assetID, today string, a Audit, o recomputeOpts) error {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	as, err := lockIPAssetNoVersion(ctx, tx, assetID, today)
	if err != nil {
		if errors.Is(err, domain.ErrIPAssetNotFound) {
			return nil
		}
		return err
	}
	if _, err := s.recomputeTx(ctx, tx, as, today, a, o); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func riskJSON(r *domain.RiskAcceptance) []byte {
	if r == nil {
		return nil
	}
	b, _ := json.Marshal(r)
	return b
}
