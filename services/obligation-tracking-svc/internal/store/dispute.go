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
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/obligation-tracking-svc/internal/domain"
)

// DisputeStore is the persistence of the dispute case aggregate (migrations 000007 and 000008). It is separate from
// Store and ExtStore so the existing handlers and their doubles are untouched.
type DisputeStore interface {
	RaiseDispute(ctx context.Context, obligationID string, req domain.RaiseDisputeRequest) (*domain.Dispute, error)
	StartDisputeReview(ctx context.Context, disputeID string, req domain.StartDisputeReviewRequest) (*domain.Dispute, error)
	EscalateDispute(ctx context.Context, disputeID string, req domain.EscalateDisputeRequest) (*domain.Dispute, error)
	ResolveDispute(ctx context.Context, disputeID string, req domain.ResolveDisputeRequest) (*domain.Dispute, error)
	WithdrawDispute(ctx context.Context, disputeID string, req domain.WithdrawDisputeRequest) (*domain.Dispute, error)
	RecordDeadlineOverride(ctx context.Context, disputeID string, req domain.DeadlineOverrideRequest) (*domain.Dispute, error)
	ReconcileDispute(ctx context.Context, disputeID string, req domain.ReconcileDisputeRequest) (*domain.Dispute, error)
	// RecordSuccessorDecision corrects a finalised decision with a new versioned row; see dispute_successor.go.
	RecordSuccessorDecision(ctx context.Context, disputeID string, req domain.SuccessorDecisionRequest) (*domain.SuccessorDecision, error)
	// Directive 083: controlled expedited escalation (D4), withdrawal review (B9) and remedy fulfilment (D5); see dispute_dec083.go.
	EscalateDisputeUrgent(ctx context.Context, disputeID string, req domain.UrgentEscalateDisputeRequest) (*domain.Dispute, error)
	RequestWithdrawalReview(ctx context.Context, disputeID string, req domain.WithdrawDisputeRequest) (*domain.WithdrawalReview, *domain.Dispute, error)
	ApproveWithdrawalReview(ctx context.Context, disputeID, reviewID string, req domain.DecideWithdrawalReviewRequest) (*domain.WithdrawalReview, *domain.Dispute, error)
	DeclineWithdrawalReview(ctx context.Context, disputeID, reviewID string, req domain.DecideWithdrawalReviewRequest) (*domain.WithdrawalReview, *domain.Dispute, error)
	RecordRemedyFulfilment(ctx context.Context, disputeID string, req domain.RecordRemedyFulfilmentRequest) (*domain.RemedyFulfilment, bool, error)
	GetDispute(ctx context.Context, disputeID string) (*domain.DisputeDetail, error)
	ListDisputes(ctx context.Context, obligationID string) ([]domain.Dispute, error)
}

var _ DisputeStore = (*PgStore)(nil)

type expectedDisputeVersionKey struct{}
type expectedObligationVersionKey struct{}

// WithExpectedDisputeVersion makes the next dispute command check, under the dispute's row lock, that the dispute's
// row_version is v before changing anything; a mismatch fails with domain.VersionConflict.
func WithExpectedDisputeVersion(ctx context.Context, v int64) context.Context {
	return context.WithValue(ctx, expectedDisputeVersionKey{}, v)
}

// WithExpectedObligationVersion makes the next dispute command also check the obligation's row_version (the other
// aggregate it touches), under the obligation's row lock.
func WithExpectedObligationVersion(ctx context.Context, v int64) context.Context {
	return context.WithValue(ctx, expectedObligationVersionKey{}, v)
}

const disputeColumns = `dispute_id, tenant_id, obligation_id, legal_entity_id, status, reason, counterparty_position, evidence_refs,
	raised_by, raised_at, review_started_by, review_started_at, escalated_by, escalated_at, escalation_reason,
	resolved_by, resolved_at, resolution, withdrawn_by, withdrawn_at, withdrawal_reason, updated_at, row_version,
	obligation_revision, obligation_status_at_raise, breach_snapshot, disputed_scope, originator_subject, reviewer_id, reviewer_subject,
	resolved_subject, outcome_code, resolution_scope, policy_version, remedy_command_refs,
	TO_CHAR(override_original_due_date,'YYYY-MM-DD'), TO_CHAR(override_revised_due_date,'YYYY-MM-DD'), override_authority,
	override_evidence_refs, override_by, override_at,
	legacy_origin, reconciliation_status, reconciliation_note, reconciled_by, reconciled_at,
	scope_items, resolution_evidence_refs, TO_CHAR(decision_date,'YYYY-MM-DD'), TO_CHAR(effective_date,'YYYY-MM-DD'), decision_model,
	withdrawal_legal_hold_check, escalation_urgent`

func overrideFrom(orig, revised, authority *string, evidence []byte, by *string, at *time.Time) *domain.DeadlineOverride {
	if at == nil || orig == nil || revised == nil || authority == nil || by == nil {
		return nil
	}
	o := &domain.DeadlineOverride{OriginalDueDate: *orig, RevisedDueDate: *revised, Authority: *authority, By: *by, At: *at, EvidenceRefs: []string{}}
	if len(evidence) > 0 {
		_ = json.Unmarshal(evidence, &o.EvidenceRefs)
	}
	return o
}

func scanDispute(row pgx.Row) (*domain.Dispute, error) {
	var d domain.Dispute
	var status, scope string
	var outcome, resScope *string
	var refs, remedy, ovEvidence, items, resEvidence []byte
	var ovOrig, ovRevised, ovAuthority, ovBy *string
	var ovAt *time.Time
	var holdCheck *string
	err := row.Scan(&d.DisputeID, &d.TenantID, &d.ObligationID, &d.LegalEntityID, &status, &d.Reason, &d.CounterpartyPosition, &refs,
		&d.RaisedBy, &d.RaisedAt, &d.ReviewStartedBy, &d.ReviewStartedAt, &d.EscalatedBy, &d.EscalatedAt, &d.EscalationReason,
		&d.ResolvedBy, &d.ResolvedAt, &d.Resolution, &d.WithdrawnBy, &d.WithdrawnAt, &d.WithdrawalReason, &d.UpdatedAt, &d.RowVersion,
		&d.ObligationRevision, &d.ObligationStatusAtRaise, &d.BreachSnapshot, &scope, &d.OriginatorSubject, &d.ReviewerID, &d.ReviewerSubject,
		&d.ResolvedSubject, &outcome, &resScope, &d.PolicyVersion, &remedy,
		&ovOrig, &ovRevised, &ovAuthority, &ovEvidence, &ovBy, &ovAt,
		&d.LegacyOrigin, &d.ReconciliationStatus, &d.ReconciliationNote, &d.ReconciledBy, &d.ReconciledAt,
		&items, &resEvidence, &d.DecisionDate, &d.EffectiveDate, &d.DecisionModel, &holdCheck, &d.EscalationUrgent)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrDisputeNotFound
		}
		return nil, err
	}
	d.Status = domain.DisputeStatus(status)
	d.CaseState = d.Status.CaseState()
	d.DisputedScope = domain.DisputeScope(scope)
	if outcome != nil {
		oc := domain.OutcomeCode(*outcome)
		d.OutcomeCode = &oc
	}
	if resScope != nil {
		rs := domain.DisputeScope(*resScope)
		d.ResolutionScope = &rs
	}
	d.EvidenceRefs, d.RemedyCommandRefs, d.ScopeItems, d.ResolutionEvidenceRefs = []string{}, []string{}, []domain.ScopeItem{}, []string{}
	if len(items) > 0 {
		_ = json.Unmarshal(items, &d.ScopeItems)
	}
	if len(resEvidence) > 0 {
		_ = json.Unmarshal(resEvidence, &d.ResolutionEvidenceRefs)
	}
	if len(refs) > 0 {
		_ = json.Unmarshal(refs, &d.EvidenceRefs)
	}
	if len(remedy) > 0 {
		_ = json.Unmarshal(remedy, &d.RemedyCommandRefs)
	}
	if holdCheck != nil {
		d.WithdrawalLegalHoldCheck = *holdCheck
	}
	d.DeadlineOverride = overrideFrom(ovOrig, ovRevised, ovAuthority, ovEvidence, ovBy, ovAt)
	d.DeriveRemedyState()
	return &d, nil
}

// hasOpenDispute reports whether an open dispute exists on the obligation. Callers hold the obligation lock.
func hasOpenDispute(ctx context.Context, tx pgx.Tx, tenantID, obligationID string) (bool, error) {
	var held bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM obligation_disputes WHERE tenant_id=$1 AND obligation_id=$2
		AND status IN ('OPEN','IN_REVIEW','ESCALATED'))`, tenantID, obligationID).Scan(&held)
	return held, err
}

// attachOverlays loads the open case of each obligation (at most one: uq_obl_dispute_one_open) into its
// DisputeOverlay and settles EffectiveStatus. An obligation with no open case gets a nil overlay.
func attachOverlays(ctx context.Context, tx pgx.Tx, tenantID string, objs ...*domain.Obligation) error {
	if len(objs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(objs))
	by := map[string][]*domain.Obligation{}
	for _, o := range objs {
		o.DisputeOverlay = nil
		ids = append(ids, o.ObligationID)
		by[o.ObligationID] = append(by[o.ObligationID], o)
	}
	rows, err := tx.Query(ctx, `SELECT obligation_id, dispute_id, status, disputed_scope, raised_at, obligation_revision,
		(breach_snapshot IS NOT NULL), reconciliation_status,
		TO_CHAR(override_original_due_date,'YYYY-MM-DD'), TO_CHAR(override_revised_due_date,'YYYY-MM-DD'), override_authority,
		override_evidence_refs, override_by, override_at
		FROM obligation_disputes WHERE tenant_id=$1 AND obligation_id = ANY($2) AND status IN ('OPEN','IN_REVIEW','ESCALATED')`, tenantID, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var obID, status, scope string
		var ov domain.DisputeOverlay
		var ovOrig, ovRevised, ovAuthority, ovBy *string
		var ovEvidence []byte
		var ovAt *time.Time
		if err := rows.Scan(&obID, &ov.CaseID, &status, &scope, &ov.RaisedAt, &ov.ObligationRevision, &ov.BreachChallengePending,
			&ov.ReconciliationStatus, &ovOrig, &ovRevised, &ovAuthority, &ovEvidence, &ovBy, &ovAt); err != nil {
			return err
		}
		ov.CaseState, ov.DisputedScope = domain.DisputeStatus(status).CaseState(), domain.DisputeScope(scope)
		ov.BlockedCommands = ov.DisputedScope.BlockedCommands()
		ov.DeadlineOverride = overrideFrom(ovOrig, ovRevised, ovAuthority, ovEvidence, ovBy, ovAt)
		for _, o := range by[obID] {
			c := ov
			o.DisputeOverlay = &c
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, o := range objs {
		o.SettleOverlay()
	}
	return nil
}

func (s *PgStore) lockDispute(ctx context.Context, tx pgx.Tx, id, tenantID string) (*domain.Dispute, error) {
	d, err := scanDispute(tx.QueryRow(ctx, `SELECT `+disputeColumns+` FROM obligation_disputes WHERE dispute_id=$1 AND tenant_id=$2 FOR UPDATE`, id, tenantID))
	if err != nil {
		return nil, err
	}
	if exp, ok := ctx.Value(expectedDisputeVersionKey{}).(int64); ok && exp != d.RowVersion {
		return nil, domain.VersionConflict{Current: d.RowVersion}
	}
	return d, nil
}

func itemsJSON(items []domain.ScopeItem) []byte {
	if items == nil {
		items = []domain.ScopeItem{}
	}
	b, _ := json.Marshal(items)
	return b
}

func refsJSON(refs []string) []byte {
	if refs == nil {
		refs = []string{}
	}
	b, _ := json.Marshal(refs)
	return b
}

// appendDisputeEvent writes the next history row of a dispute.
func appendDisputeEvent(ctx context.Context, tx pgx.Tx, d *domain.Dispute, from, to domain.DisputeStatus, actor, note string, refs []string) error {
	corr := ""
	if a, ok := AuditFrom(ctx); ok {
		corr = a.CorrelationID
	}
	_, err := tx.Exec(ctx, `INSERT INTO obligation_dispute_events
		(tenant_id, dispute_id, seq, obligation_id, from_status, to_status, actor_id, note, evidence_refs, correlation_id)
		SELECT $1, $2, COALESCE(MAX(seq),0)+1, $3, $4, $5, $6, $7, $8, $9 FROM obligation_dispute_events WHERE tenant_id=$1 AND dispute_id=$2`,
		d.TenantID, d.DisputeID, d.ObligationID, string(from), string(to), actor, note, refsJSON(refs), corr)
	return err
}

func insertDisputeEvidence(ctx context.Context, tx pgx.Tx, d *domain.Dispute, refs []string, desc, actor string) error {
	for _, ref := range refs {
		if _, err := tx.Exec(ctx, `INSERT INTO obligation_evidence (evidence_id, tenant_id, obligation_id, legal_entity_id, kind, reference, description, recorded_by)
			VALUES ($1,$2,$3,$4,'DISPUTE',$5,$6,$7)`, "oev-"+uuid.NewString(), d.TenantID, d.ObligationID, d.LegalEntityID, ref, desc, actor); err != nil {
			return err
		}
	}
	return nil
}

// sameParty reports whether the acting principal or subject is the originator, by actor id or by subject identity,
// so a delegate acting for the originator counts as the same person.
func sameParty(d *domain.Dispute, a Audit) bool {
	orig := []string{d.RaisedBy}
	if d.OriginatorSubject != nil {
		orig = append(orig, *d.OriginatorSubject)
	}
	for _, o := range orig {
		for _, x := range []string{a.ActorID, a.Subject()} {
			if o != "" && strings.EqualFold(strings.TrimSpace(o), strings.TrimSpace(x)) {
				return true
			}
		}
	}
	return false
}

// raiseDispute is the one canonical way a case is opened; the legacy Dispute command and POST .../disputes both
// run through it. It returns the case and the obligation as left by the transaction.
func (s *PgStore) raiseDispute(ctx context.Context, obligationID string, req domain.RaiseDisputeRequest, legacy *domain.DisputeObligationRequest) (*domain.Dispute, *domain.Obligation, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	a, ok := AuditFrom(ctx)
	if !ok {
		return nil, nil, ErrAuditMissing
	}
	// The obligation lock serialises this with every ordinary command and with another case being raised; the
	// obligation's expected_version (if sent) is checked on the locked row.
	o, err := s.lockObligation(ctx, tx, obligationID, tenantID)
	if err != nil {
		return nil, nil, err
	}
	if o.DisputeOverlay != nil {
		return nil, nil, domain.ErrDisputeOpen
	}
	switch o.Status {
	case domain.ObligationStatusActive, domain.ObligationStatusDue, domain.ObligationStatusInProgress, domain.ObligationStatusBreached:
	case domain.ObligationStatusSatisfied, domain.ObligationStatusWaived, domain.ObligationStatusSuperseded:
		return nil, nil, domain.ErrDisputeTargetClosed
	default:
		return nil, nil, domain.ErrWrongStatus
	}
	scope := req.DisputedScope
	if scope == "" {
		scope = domain.ScopeObligation
		if o.Status == domain.ObligationStatusBreached {
			scope = domain.ScopeBreach
		}
	}
	revision, statusAtRaise := o.RowVersion, string(o.Status)
	var snapshot []byte
	if o.Status == domain.ObligationStatusBreached {
		// Preserve the original breach fact and its observation date: the case never rewrites them.
		snapshot, _ = json.Marshal(map[string]any{"breached_at": o.BreachedAt, "breached_by": o.BreachedBy, "breach_note": o.BreachNote, "due_date": o.DueDate})
	}
	now := time.Now().UTC()
	subject := a.Subject()
	d := &domain.Dispute{DisputeID: "dsp-" + uuid.NewString(), TenantID: tenantID, ObligationID: obligationID, LegalEntityID: o.LegalEntityID,
		Status: domain.DisputeOpen, CaseState: domain.DisputeOpen.CaseState(), DecisionModel: 2, ScopeItems: []domain.ScopeItem{}, ResolutionEvidenceRefs: []string{}, Reason: req.Reason, CounterpartyPosition: req.CounterpartyPosition,
		EvidenceRefs: req.EvidenceRefs, RaisedBy: a.ActorID, RaisedAt: now, UpdatedAt: now, RowVersion: 1,
		ObligationRevision: &revision, ObligationStatusAtRaise: &statusAtRaise, BreachSnapshot: snapshot, DisputedScope: scope,
		OriginatorSubject: &subject, RemedyCommandRefs: []string{}, ReconciliationStatus: "NONE"}
	if _, err := tx.Exec(ctx, `INSERT INTO obligation_disputes
		(dispute_id, tenant_id, obligation_id, legal_entity_id, status, reason, counterparty_position, evidence_refs, raised_by, raised_at, updated_at,
		 obligation_revision, obligation_status_at_raise, breach_snapshot, disputed_scope, originator_subject)
		VALUES ($1,$2,$3,$4,'OPEN',$5,$6,$7,$8,$9,$9,$10,$11,$12,$13,$14)`,
		d.DisputeID, tenantID, obligationID, d.LegalEntityID, d.Reason, d.CounterpartyPosition, refsJSON(d.EvidenceRefs), a.ActorID, now,
		revision, statusAtRaise, snapshot, string(scope), subject); err != nil {
		// The partial unique index is the race-safe backstop of the one-open-case rule: if a writer ever got past the
		// obligation lock, the second insert still fails, and it fails as the same clear 409.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "uq_obl_dispute_one_open" {
			return nil, nil, domain.ErrDisputeOpen
		}
		return nil, nil, fmt.Errorf("insert dispute: %w", err)
	}
	if err := insertDisputeEvidence(ctx, tx, d, d.EvidenceRefs, "dispute "+d.DisputeID+" raised", a.ActorID); err != nil {
		return nil, nil, err
	}
	if err := appendDisputeEvent(ctx, tx, d, "", domain.DisputeOpen, a.ActorID, d.Reason, d.EvidenceRefs); err != nil {
		return nil, nil, err
	}
	// The obligation's own state is not changed; the update only moves its row_version so a stale reader is refused
	// (and, for the legacy command, records the legacy disputed_* facts it always recorded).
	if legacy != nil {
		err = execUpdate(ctx, tx, o, `UPDATE obligations SET disputed_by=$1, disputed_at=$2, dispute_reason=$3, updated_at=$2
			WHERE obligation_id=$4 AND tenant_id=$5`, a.ActorID, now, legacy.DisputeReason, obligationID, tenantID)
		o.DisputedBy, o.DisputedAt, o.DisputeReason = &a.ActorID, &now, &legacy.DisputeReason
	} else {
		err = execUpdate(ctx, tx, o, `UPDATE obligations SET updated_at=$1 WHERE obligation_id=$2 AND tenant_id=$3`, now, obligationID, tenantID)
	}
	if err != nil {
		return nil, nil, err
	}
	if err := attachOverlays(ctx, tx, tenantID, o); err != nil {
		return nil, nil, err
	}
	if err := s.emit(ctx, tx, tenantID, "obligation.dispute_raised", obligationID, d.LegalEntityID, d); err != nil {
		return nil, nil, err
	}
	if legacy != nil {
		if err := s.emit(ctx, tx, tenantID, "obligation.disputed", obligationID, o.LegalEntityID, o); err != nil {
			return nil, nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, err
	}
	return d, o, nil
}

func (s *PgStore) RaiseDispute(ctx context.Context, obligationID string, req domain.RaiseDisputeRequest) (*domain.Dispute, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	d, _, err := s.raiseDispute(ctx, obligationID, req, nil)
	return d, err
}

// Dispute is the legacy "mark DISPUTED" command. It opens a case through raiseDispute (evidence optional here, as it
// always was) and returns the obligation with the dispute overlay; the underlying status is not rewritten.
func (s *PgStore) Dispute(ctx context.Context, id string, req *domain.DisputeObligationRequest) (*domain.Obligation, error) {
	r := domain.RaiseDisputeRequest{DisputedScope: domain.DisputeScope(strings.ToUpper(strings.TrimSpace(string(req.DisputedScope)))),
		Reason: strings.TrimSpace(req.DisputeReason), EvidenceRefs: []string{}}
	for _, e := range req.EvidenceRefs {
		if e = strings.TrimSpace(e); e != "" {
			r.EvidenceRefs = append(r.EvidenceRefs, e)
		}
	}
	if r.DisputedScope != "" && !r.DisputedScope.Valid() {
		return nil, domain.InvalidFact("disputed_scope must be one of OBLIGATION, BREACH, FULFILMENT, DUE_DATE")
	}
	if r.Reason == "" {
		return nil, domain.InvalidFact("dispute_reason is required")
	}
	_, o, err := s.raiseDispute(ctx, id, r, req)
	return o, err
}

// disputeCmd is the shared shape of the dispute commands that act on an existing case: lock the obligation (so the
// case serialises with every ordinary command), lock the case, check both expected versions, check the case is in
// one of from, run check and apply, then append history, emit the event and commit, all in one transaction.
type disputeCmd struct {
	from      []domain.DisputeStatus
	to        domain.DisputeStatus // empty: the status does not change
	eventType string
	note      string
	refs      []string
	// touch moves the obligation's row_version (case closed). apply may update the obligation itself instead.
	touch bool
	// urgent allows the one extra edge OPEN -> ESCALATED (D4); the command sets EscalationUrgent itself.
	urgent bool
	// payload, when set, replaces the dispute as the event payload.
	payload func(d *domain.Dispute) any
	check   func(d *domain.Dispute, o *domain.Obligation, a Audit) error
	apply   func(tx pgx.Tx, d *domain.Dispute, o *domain.Obligation, a Audit, now time.Time) error
	// after, when set, runs in the same transaction once the case row is written (so row guards see the new status).
	after func(tx pgx.Tx, d *domain.Dispute, a Audit, now time.Time) error
}

func (s *PgStore) transition(ctx context.Context, disputeID string, c disputeCmd) (*domain.Dispute, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}
	a, ok := AuditFrom(ctx)
	if !ok {
		return nil, ErrAuditMissing
	}
	var obligationID string
	if err := tx.QueryRow(ctx, `SELECT obligation_id FROM obligation_disputes WHERE dispute_id=$1 AND tenant_id=$2`, disputeID, tenantID).Scan(&obligationID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrDisputeNotFound
		}
		return nil, err
	}
	// Lock order is always obligation, then case.
	o, err := s.lockObligation(ctx, tx, obligationID, tenantID)
	if err != nil {
		return nil, err
	}
	if exp, ok := ctx.Value(expectedObligationVersionKey{}).(int64); ok && exp != o.RowVersion {
		return nil, domain.VersionConflict{Current: o.RowVersion}
	}
	d, err := s.lockDispute(ctx, tx, disputeID, tenantID)
	if err != nil {
		return nil, err
	}
	allowed := false
	for _, f := range c.from {
		allowed = allowed || d.Status == f
	}
	if !allowed || (c.to != "" && !(domain.CanTransition(d.Status, c.to) || (c.urgent && domain.CanTransitionUrgent(d.Status, c.to)))) {
		return nil, domain.ErrDisputeWrongStatus
	}
	if c.check != nil {
		if err := c.check(d, o, a); err != nil {
			return nil, err
		}
	}
	prev := d.Status
	now := time.Now().UTC()
	if c.to != "" {
		d.Status = c.to
	}
	d.UpdatedAt = now
	if err := c.apply(tx, d, o, a, now); err != nil {
		return nil, err
	}
	d.CaseState = d.Status.CaseState()
	var ovOrig, ovRevised, ovAuthority, ovBy, ovEvidence, ovAt any
	if d.DeadlineOverride != nil {
		ovOrig, ovRevised, ovAuthority, ovBy, ovAt = d.DeadlineOverride.OriginalDueDate, d.DeadlineOverride.RevisedDueDate, d.DeadlineOverride.Authority, d.DeadlineOverride.By, d.DeadlineOverride.At
		ovEvidence = refsJSON(d.DeadlineOverride.EvidenceRefs)
	}
	// The hold check is written once, by the withdrawal itself; every other write leaves the column untouched (NULL).
	var holdCheck any
	if c.to == domain.DisputeWithdrawn {
		holdCheck = d.WithdrawalLegalHoldCheck
	}
	var outcome, resScope any
	if d.OutcomeCode != nil {
		outcome = string(*d.OutcomeCode)
	}
	if d.ResolutionScope != nil {
		resScope = string(*d.ResolutionScope)
	}
	if err := tx.QueryRow(ctx, `UPDATE obligation_disputes SET status=$1, review_started_by=$2, review_started_at=$3, escalated_by=$4, escalated_at=$5,
		escalation_reason=$6, resolved_by=$7, resolved_at=$8, resolution=$9, withdrawn_by=$10, withdrawn_at=$11, withdrawal_reason=$12, updated_at=$13,
		reviewer_id=$14, reviewer_subject=$15, resolved_subject=$16, outcome_code=$17, resolution_scope=$18, policy_version=$19, remedy_command_refs=$20,
		override_original_due_date=$21::date, override_revised_due_date=$22::date, override_authority=$23, override_evidence_refs=$24, override_by=$25, override_at=$26,
		reconciliation_status=$27, reconciliation_note=$28, reconciled_by=$29, reconciled_at=$30,
		scope_items=$33, resolution_evidence_refs=$34, decision_date=$35::date, effective_date=$36::date, withdrawal_legal_hold_check=$37, escalation_urgent=$38
		WHERE dispute_id=$31 AND tenant_id=$32 RETURNING row_version`,
		string(d.Status), d.ReviewStartedBy, d.ReviewStartedAt, d.EscalatedBy, d.EscalatedAt, d.EscalationReason,
		d.ResolvedBy, d.ResolvedAt, d.Resolution, d.WithdrawnBy, d.WithdrawnAt, d.WithdrawalReason, d.UpdatedAt,
		d.ReviewerID, d.ReviewerSubject, d.ResolvedSubject, outcome, resScope, d.PolicyVersion, refsJSON(d.RemedyCommandRefs),
		ovOrig, ovRevised, ovAuthority, ovEvidence, ovBy, ovAt,
		d.ReconciliationStatus, d.ReconciliationNote, d.ReconciledBy, d.ReconciledAt, disputeID, tenantID,
		itemsJSON(d.ScopeItems), refsJSON(d.ResolutionEvidenceRefs), d.DecisionDate, d.EffectiveDate, holdCheck, d.EscalationUrgent).Scan(&d.RowVersion); err != nil {
		return nil, fmt.Errorf("update dispute: %w", err)
	}
	if c.touch {
		if err := execUpdate(ctx, tx, o, `UPDATE obligations SET updated_at=$1 WHERE obligation_id=$2 AND tenant_id=$3`, now, obligationID, tenantID); err != nil {
			return nil, err
		}
	}
	if len(c.refs) > 0 {
		if err := insertDisputeEvidence(ctx, tx, d, c.refs, "dispute "+d.DisputeID+" "+string(d.Status), a.ActorID); err != nil {
			return nil, err
		}
	}
	if c.after != nil {
		if err := c.after(tx, d, a, now); err != nil {
			return nil, err
		}
	}
	if err := appendDisputeEvent(ctx, tx, d, prev, d.Status, a.ActorID, c.note, c.refs); err != nil {
		return nil, err
	}
	var payload any = d
	if c.payload != nil {
		payload = c.payload(d)
	}
	if err := s.emit(ctx, tx, tenantID, c.eventType, d.ObligationID, d.LegalEntityID, payload); err != nil {
		return nil, err
	}
	return d, tx.Commit(ctx)
}

// checkResolutionScope: a decision may narrow the disputed scope but not move outside it. A whole-obligation case may be
// decided on any scope.
func checkResolutionScope(d *domain.Dispute, scope domain.DisputeScope) error {
	if d.DisputedScope != domain.ScopeObligation && scope != "" && scope != d.DisputedScope {
		return domain.ErrDisputeResolutionScope
	}
	return nil
}

// independent is the maker-checker rule on actor and subject identity.
func independent(d *domain.Dispute, _ *domain.Obligation, a Audit) error {
	if sameParty(d, a) {
		return domain.ErrDisputeSegregationOfDuties
	}
	return nil
}

func notReconcilable(d *domain.Dispute) error {
	if d.ReconciliationStatus == "NEEDS_RECONCILIATION" {
		return domain.ErrDisputeNeedsReconciliation
	}
	return nil
}

var openCaseStatuses = []domain.DisputeStatus{domain.DisputeOpen, domain.DisputeInReview, domain.DisputeEscalated}

func (s *PgStore) StartDisputeReview(ctx context.Context, id string, req domain.StartDisputeReviewRequest) (*domain.Dispute, error) {
	return s.transition(ctx, id, disputeCmd{from: []domain.DisputeStatus{domain.DisputeOpen}, to: domain.DisputeInReview,
		eventType: "obligation.dispute_review_started", note: req.Note, check: independent,
		apply: func(_ pgx.Tx, d *domain.Dispute, _ *domain.Obligation, a Audit, now time.Time) error {
			sub := a.Subject()
			d.ReviewStartedBy, d.ReviewStartedAt, d.ReviewerID, d.ReviewerSubject = &a.ActorID, &now, &a.ActorID, &sub
			return nil
		}})
}

func (s *PgStore) EscalateDispute(ctx context.Context, id string, req domain.EscalateDisputeRequest) (*domain.Dispute, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	return s.transition(ctx, id, disputeCmd{from: []domain.DisputeStatus{domain.DisputeInReview}, to: domain.DisputeEscalated,
		eventType: "obligation.dispute_escalated", note: req.EscalationReason,
		apply: func(_ pgx.Tx, d *domain.Dispute, _ *domain.Obligation, a Audit, now time.Time) error {
			d.EscalatedBy, d.EscalatedAt, d.EscalationReason = &a.ActorID, &now, &req.EscalationReason
			return nil
		}})
}

func (s *PgStore) ResolveDispute(ctx context.Context, id string, req domain.ResolveDisputeRequest) (*domain.Dispute, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	return s.transition(ctx, id, disputeCmd{from: []domain.DisputeStatus{domain.DisputeInReview, domain.DisputeEscalated}, to: domain.DisputeResolved,
		eventType: "obligation.dispute_resolved", note: req.Resolution, refs: req.EvidenceRefs, touch: true,
		// Q6: a withdrawal review still pending for this case is moot once the case is resolved.
		after: func(tx pgx.Tx, d *domain.Dispute, a Audit, now time.Time) error {
			return s.voidPendingWithdrawalReview(ctx, tx, d, a, now)
		},
		check: func(d *domain.Dispute, o *domain.Obligation, a Audit) error {
			if err := independent(d, o, a); err != nil {
				return err
			}
			if err := notReconcilable(d); err != nil {
				return err
			}
			if err := checkResolutionScope(d, req.ResolutionScope); err != nil {
				return err
			}
			return nil
		},
		apply: func(_ pgx.Tx, d *domain.Dispute, _ *domain.Obligation, a Audit, now time.Time) error {
			// Only the case changes. No completion, waiver, breach correction or due-date change is applied; a remedy is
			// a separate authorised command whose reference may be recorded here.
			sub := a.Subject()
			scope := req.ResolutionScope
			if scope == "" {
				scope = d.DisputedScope
			}
			oc := req.OutcomeCode
			d.ResolvedBy, d.ResolvedAt, d.Resolution, d.ResolvedSubject = &a.ActorID, &now, &req.Resolution, &sub
			d.OutcomeCode, d.ResolutionScope, d.PolicyVersion = &oc, &scope, &req.PolicyVersion
			d.RemedyCommandRefs = req.RemedyCommandRefs
			d.ScopeItems, d.ResolutionEvidenceRefs = req.ScopeItems, req.EvidenceRefs
			decided, effective := req.DecisionDate, req.EffectiveDate
			d.DecisionDate, d.EffectiveDate = &decided, &effective
			if d.ReviewerID == nil {
				d.ReviewerID, d.ReviewerSubject = &a.ActorID, &sub
			}
			return nil
		}})
}

func (s *PgStore) WithdrawDispute(ctx context.Context, id string, req domain.WithdrawDisputeRequest) (*domain.Dispute, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	// Withdrawal closes the case only; the obligation, its facts and its due date are untouched. A hold (HELD) is not a bar:
	// it is recorded and the withdrawal proceeds (evidence is preserved, nothing is deleted). When the hold source gave no
	// answer (UNAVAILABLE, NOT_CONFIGURED) the withdrawal does not complete here: it must go through a withdrawal review
	// (RequestWithdrawalReview, then approval by a different authorised person). The database guard enforces the same.
	if req.LegalHoldCheck == "" {
		req.LegalHoldCheck = domain.HoldCheckNotConfigured
	}
	if !domain.ValidHoldCheck(req.LegalHoldCheck) {
		return nil, domain.InvalidFact("legal hold check must be HELD, NOT_HELD, UNAVAILABLE or NOT_CONFIGURED")
	}
	return s.transition(ctx, id, disputeCmd{from: openCaseStatuses, to: domain.DisputeWithdrawn,
		eventType: "obligation.dispute_withdrawn", note: req.WithdrawalReason, touch: true,
		check: func(d *domain.Dispute, _ *domain.Obligation, a Audit) error {
			if !sameParty(d, a) {
				return domain.ErrDisputeWithdrawOnlyRaiser
			}
			if err := notReconcilable(d); err != nil {
				return err
			}
			// Checked after status, raiser and reconciliation so those refusals keep their own codes.
			if domain.HoldCheckNeedsReview(req.LegalHoldCheck) {
				return domain.ErrWithdrawalNeedsReview
			}
			return nil
		},
		apply: func(_ pgx.Tx, d *domain.Dispute, _ *domain.Obligation, a Audit, now time.Time) error {
			wo := domain.OutcomeWithdrawn
			d.WithdrawalLegalHoldCheck = req.LegalHoldCheck
			d.WithdrawnBy, d.WithdrawnAt, d.WithdrawalReason, d.OutcomeCode = &a.ActorID, &now, &req.WithdrawalReason, &wo
			return nil
		}})
}

// RecordDeadlineOverride records an authorised exception to the due date on the case: original date (read from the
// obligation), revised date, authority and evidence. Nothing is tolled or paused automatically and the obligation's
// due_date is not rewritten; automatic due and overdue handling carries on from the original date.
func (s *PgStore) RecordDeadlineOverride(ctx context.Context, id string, req domain.DeadlineOverrideRequest) (*domain.Dispute, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	return s.transition(ctx, id, disputeCmd{from: openCaseStatuses, eventType: "obligation.dispute_deadline_overridden",
		note: "deadline override to " + req.RevisedDueDate + " under " + req.AuthorityReference, refs: req.EvidenceRefs,
		check: func(d *domain.Dispute, o *domain.Obligation, a Audit) error {
			if err := independent(d, o, a); err != nil {
				return err
			}
			if d.DeadlineOverride != nil {
				return domain.ErrDisputeOverrideExists
			}
			if req.OriginalDueDate != "" && req.OriginalDueDate != o.DueDate {
				return domain.ErrDisputeOverrideMismatch
			}
			if req.RevisedDueDate == o.DueDate {
				return domain.InvalidFact("revised_due_date must differ from the original due date")
			}
			return nil
		},
		apply: func(_ pgx.Tx, d *domain.Dispute, o *domain.Obligation, a Audit, now time.Time) error {
			d.DeadlineOverride = &domain.DeadlineOverride{OriginalDueDate: o.DueDate, RevisedDueDate: req.RevisedDueDate,
				Authority: req.AuthorityReference, EvidenceRefs: req.EvidenceRefs, By: a.ActorID, At: now}
			return nil
		}})
}

// ReconcileDispute is a reviewer's reconciliation of a case flagged NEEDS_RECONCILIATION (legacy data). When the
// obligation still carries the legacy terminal DISPUTED status the reviewer states the underlying status and it is
// restored (evidence and note recorded); otherwise only the flag is cleared.
func (s *PgStore) ReconcileDispute(ctx context.Context, id string, req domain.ReconcileDisputeRequest) (*domain.Dispute, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	return s.transition(ctx, id, disputeCmd{from: openCaseStatuses, eventType: "obligation.dispute_reconciled",
		note: req.Note, refs: req.EvidenceRefs,
		check: func(d *domain.Dispute, o *domain.Obligation, a Audit) error {
			if err := independent(d, o, a); err != nil {
				return err
			}
			if d.ReconciliationStatus != "NEEDS_RECONCILIATION" {
				return domain.ErrDisputeNotReconcilable
			}
			if o.Status == domain.ObligationStatusDisputed {
				if req.UnderlyingStatus == "" {
					return domain.InvalidFact("underlying_status is required: the obligation still carries the legacy DISPUTED status")
				}
				if req.UnderlyingStatus == string(domain.ObligationStatusBreached) && o.BreachedAt == nil {
					return domain.InvalidFact("the obligation has no recorded breach, so BREACHED cannot be restored")
				}
			} else if req.UnderlyingStatus != "" {
				return domain.InvalidFact("underlying_status applies only to an obligation still in the legacy DISPUTED status")
			}
			return nil
		},
		apply: func(tx pgx.Tx, d *domain.Dispute, o *domain.Obligation, a Audit, now time.Time) error {
			if o.Status == domain.ObligationStatusDisputed {
				o.Status = domain.ObligationStatus(req.UnderlyingStatus)
				if err := execUpdate(ctx, tx, o, `UPDATE obligations SET status=$1, updated_at=$2 WHERE obligation_id=$3 AND tenant_id=$4`,
					string(o.Status), now, o.ObligationID, d.TenantID); err != nil {
					return err
				}
			} else if err := execUpdate(ctx, tx, o, `UPDATE obligations SET updated_at=$1 WHERE obligation_id=$2 AND tenant_id=$3`, now, o.ObligationID, d.TenantID); err != nil {
				return err
			}
			d.ReconciliationStatus, d.ReconciliationNote, d.ReconciledBy, d.ReconciledAt = "RECONCILED", &req.Note, &a.ActorID, &now
			return nil
		}})
}

func (s *PgStore) GetDispute(ctx context.Context, id string) (*domain.DisputeDetail, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}
	d, err := scanDispute(tx.QueryRow(ctx, `SELECT `+disputeColumns+` FROM obligation_disputes WHERE dispute_id=$1 AND tenant_id=$2`, id, tenantID))
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT seq, from_status, to_status, actor_id, note, evidence_refs, correlation_id, occurred_at
		FROM obligation_dispute_events WHERE dispute_id=$1 AND tenant_id=$2 ORDER BY seq`, id, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &domain.DisputeDetail{Dispute: *d, History: []domain.DisputeEvent{}}
	for rows.Next() {
		var e domain.DisputeEvent
		var refs []byte
		if err := rows.Scan(&e.Seq, &e.FromStatus, &e.ToStatus, &e.ActorID, &e.Note, &refs, &e.CorrelationID, &e.OccurredAt); err != nil {
			return nil, err
		}
		e.EvidenceRefs = []string{}
		_ = json.Unmarshal(refs, &e.EvidenceRefs)
		e.FromStatus, e.ToStatus = domain.LegacyStatusName(e.FromStatus), domain.LegacyStatusName(e.ToStatus)
		out.History = append(out.History, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if out.Successors, err = listSuccessors(ctx, tx, tenantID, id); err != nil {
		return nil, err
	}
	if out.WithdrawalReviews, err = listReviews(ctx, tx, tenantID, id); err != nil {
		return nil, err
	}
	if err := attachFulfilments(ctx, tx, &out.Dispute); err != nil {
		return nil, err
	}
	rec, err := listQuarantineReconciliations(ctx, tx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if len(rec) > 0 {
		out.QuarantineReconciliations = rec
	}
	return out, nil
}

func (s *PgStore) ListDisputes(ctx context.Context, obligationID string) ([]domain.Dispute, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM obligations WHERE obligation_id=$1 AND tenant_id=$2`, obligationID, tenantID).Scan(&n); err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, domain.ErrObligationNotFound
	}
	rows, err := tx.Query(ctx, `SELECT `+disputeColumns+` FROM obligation_disputes WHERE obligation_id=$1 AND tenant_id=$2 ORDER BY raised_at, dispute_id`, obligationID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Dispute{}
	for rows.Next() {
		d, err := scanDispute(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for i := range out {
		if err := attachFulfilments(ctx, tx, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}
