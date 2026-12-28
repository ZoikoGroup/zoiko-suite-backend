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

// Directive ZS-LEG-DEC-083: B9 withdrawal review, D4 controlled expedited escalation, D5 remedy fulfilment (migration 000017).

// Event types (legacy names; each maps to a canonical type in internal/events).
const (
	EventDisputeEscalatedUrgent         = "obligation.dispute_escalated_urgent"
	EventDisputeWithdrawalReviewRequest = "obligation.dispute_withdrawal_review_requested"
	EventDisputeWithdrawalReviewApprove = "obligation.dispute_withdrawal_review_approved"
	EventDisputeWithdrawalReviewDecline = "obligation.dispute_withdrawal_review_declined"
	// EventDisputeWithdrawalReviewVoided is emitted when resolving the case voids its pending withdrawal review (Q6, migration 000018).
	EventDisputeWithdrawalReviewVoided  = "obligation.dispute_withdrawal_review_voided"
	EventDisputeRemedyFulfilmentRecord  = "obligation.dispute_remedy_fulfilment_recorded"
)

// ---------------------------------------------------------------------------------------------------------------------
// D4: controlled expedited escalation
// ---------------------------------------------------------------------------------------------------------------------

// EscalateDisputeUrgent moves an OPEN case straight to ESCALATED. It is a distinct command (own action, mandatory reason,
// audited event, expected_version) and not a bypass of authorisation: the actor must be independent of the principal who
// raised the case, exactly as the review step it skips would require. The obligation, its due date and its clock are not
// touched, and escalation never counts as fulfilment.
func (s *PgStore) EscalateDisputeUrgent(ctx context.Context, id string, req domain.UrgentEscalateDisputeRequest) (*domain.Dispute, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	return s.transition(ctx, id, disputeCmd{from: []domain.DisputeStatus{domain.DisputeOpen}, to: domain.DisputeEscalated, urgent: true,
		eventType: EventDisputeEscalatedUrgent, note: req.EscalationReason, refs: req.EvidenceRefs, check: independent,
		apply: func(_ pgx.Tx, d *domain.Dispute, _ *domain.Obligation, a Audit, now time.Time) error {
			d.EscalatedBy, d.EscalatedAt, d.EscalationReason, d.EscalationUrgent = &a.ActorID, &now, &req.EscalationReason, true
			return nil
		}})
}

// ---------------------------------------------------------------------------------------------------------------------
// B9: withdrawal review
// ---------------------------------------------------------------------------------------------------------------------

const reviewColumns = `review_id, tenant_id, dispute_id, obligation_id, legal_entity_id, status, withdrawal_reason, hold_check_at_request,
	requested_by, requested_at, decided_by, decided_at, decision_note, hold_check_at_decision, voided_at, void_reason_code, void_outcome_code, row_version`

func scanReview(row pgx.Row) (*domain.WithdrawalReview, error) {
	var r domain.WithdrawalReview
	if err := row.Scan(&r.ReviewID, &r.TenantID, &r.DisputeID, &r.ObligationID, &r.LegalEntityID, &r.Status, &r.WithdrawalReason,
		&r.HoldCheckAtRequest, &r.RequestedBy, &r.RequestedAt, &r.DecidedBy, &r.DecidedAt, &r.DecisionNote, &r.HoldCheckAtDecision, &r.VoidedAt, &r.VoidReasonCode, &r.VoidOutcomeCode, &r.RowVersion); err != nil {
		return nil, err
	}
	r.WithdrawalCompleted = r.Status == domain.WithdrawalReviewApproved
	return &r, nil
}

func listReviews(ctx context.Context, tx pgx.Tx, tenantID, disputeID string) ([]domain.WithdrawalReview, error) {
	rows, err := tx.Query(ctx, `SELECT `+reviewColumns+` FROM obligation_dispute_withdrawal_reviews WHERE tenant_id=$1 AND dispute_id=$2 ORDER BY requested_at, review_id`, tenantID, disputeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.WithdrawalReview{}
	for rows.Next() {
		r, err := scanReview(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

type withdrawalReviewPayload struct {
	*domain.Dispute
	WithdrawalReview *domain.WithdrawalReview `json:"withdrawal_review"`
}

// RequestWithdrawalReview queues a withdrawal that could not complete because the hold source was UNAVAILABLE or
// NOT_CONFIGURED. Only the principal who raised the case may ask (as for a withdrawal). The case stays open with its clock,
// mitigation and notice routes; nothing is deleted or extinguished. A second request while one is pending is refused.
func (s *PgStore) RequestWithdrawalReview(ctx context.Context, id string, req domain.WithdrawDisputeRequest) (*domain.WithdrawalReview, *domain.Dispute, error) {
	if err := req.Validate(); err != nil {
		return nil, nil, err
	}
	hold := req.LegalHoldCheck
	if hold == "" || hold == domain.HoldCheckNotConnected {
		hold = domain.HoldCheckNotConfigured
	}
	if hold != domain.HoldCheckUnavailable && hold != domain.HoldCheckNotConfigured {
		return nil, nil, domain.InvalidFact("a withdrawal review is only requested when the hold check is UNAVAILABLE or NOT_CONFIGURED")
	}
	var rv *domain.WithdrawalReview
	d, err := s.transition(ctx, id, disputeCmd{from: openCaseStatuses, eventType: EventDisputeWithdrawalReviewRequest,
		note: "withdrawal review requested (legal hold " + hold + "): " + req.WithdrawalReason,
		check: func(d *domain.Dispute, _ *domain.Obligation, a Audit) error {
			if !sameParty(d, a) {
				return domain.ErrDisputeWithdrawOnlyRaiser
			}
			return notReconcilable(d)
		},
		payload: func(d *domain.Dispute) any { return withdrawalReviewPayload{d, rv} },
		apply: func(tx pgx.Tx, d *domain.Dispute, _ *domain.Obligation, a Audit, now time.Time) error {
			rv = &domain.WithdrawalReview{ReviewID: "wrv-" + uuid.NewString(), TenantID: d.TenantID, DisputeID: d.DisputeID, ObligationID: d.ObligationID,
				LegalEntityID: d.LegalEntityID, Status: domain.WithdrawalReviewPending, WithdrawalReason: req.WithdrawalReason, HoldCheckAtRequest: hold,
				RequestedBy: a.ActorID, RequestedAt: now, RowVersion: 1, PreservationStatement: domain.PreservationStatement}
			if _, err := tx.Exec(ctx, `INSERT INTO obligation_dispute_withdrawal_reviews
				(review_id, tenant_id, dispute_id, obligation_id, legal_entity_id, status, withdrawal_reason, hold_check_at_request,
				 requested_by, requested_subject, requested_at, request_correlation_id)
				VALUES ($1,$2,$3,$4,$5,'PENDING',$6,$7,$8,$9,$10,$11)`,
				rv.ReviewID, d.TenantID, d.DisputeID, d.ObligationID, d.LegalEntityID, rv.WithdrawalReason, hold, a.ActorID, a.Subject(), now, a.CorrelationID); err != nil {
				var pgErr *pgconn.PgError
				if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "uq_obl_wreview_one_pending" {
					return domain.ErrWithdrawalReviewPending
				}
				return fmt.Errorf("insert withdrawal review: %w", err)
			}
			return nil
		}})
	if err != nil {
		return nil, nil, err
	}
	rv.DisputeRowVersion = d.RowVersion
	return rv, d, nil
}

func normalisedDecisionHold(v string) (string, error) {
	if v == "" || v == domain.HoldCheckNotConnected {
		v = domain.HoldCheckNotConfigured
	}
	switch v {
	case domain.HoldCheckHeld, domain.HoldCheckNotHeld, domain.HoldCheckUnavailable, domain.HoldCheckNotConfigured:
		return v, nil
	}
	return "", domain.InvalidFact("legal hold check must be HELD, NOT_HELD, UNAVAILABLE or NOT_CONFIGURED")
}

// decideReview marks the pending review decided (under the case lock held by transition) and returns it. The database
// guard also refuses a decider who is the requester or the person who raised the case.
func decideReview(ctx context.Context, tx pgx.Tx, d *domain.Dispute, reviewID, status string, req domain.DecideWithdrawalReviewRequest, hold string, a Audit, now time.Time) (*domain.WithdrawalReview, error) {
	rv, err := scanReview(tx.QueryRow(ctx, `UPDATE obligation_dispute_withdrawal_reviews
		SET status=$1, decided_by=$2, decided_subject=$3, decided_at=$4, decision_note=$5, hold_check_at_decision=$6
		WHERE review_id=$7 AND tenant_id=$8 AND dispute_id=$9 AND status='PENDING' RETURNING `+reviewColumns,
		status, a.ActorID, a.Subject(), now, req.Note, hold, reviewID, d.TenantID, d.DisputeID))
	if errors.Is(err, pgx.ErrNoRows) {
		var st string
		if e := tx.QueryRow(ctx, `SELECT status FROM obligation_dispute_withdrawal_reviews WHERE review_id=$1 AND tenant_id=$2 AND dispute_id=$3`,
			reviewID, d.TenantID, d.DisputeID).Scan(&st); e != nil {
			return nil, domain.ErrWithdrawalReviewNotFound
		}
		if st == domain.WithdrawalReviewVoided {
			return nil, domain.ErrWithdrawalReviewVoided
		}
		return nil, domain.ErrWithdrawalReviewNotPending
	}
	if err != nil {
		return nil, fmt.Errorf("decide withdrawal review: %w", err)
	}
	return rv, nil
}

// ApproveWithdrawalReview completes the queued withdrawal. The decider must be independent of the principal who raised the
// case (and so of the requester); the case is withdrawn as of the requester's reason, with the hold answer at decision time
// recorded. The case row, evidence, obligation and due date are otherwise untouched.
func (s *PgStore) ApproveWithdrawalReview(ctx context.Context, disputeID, reviewID string, req domain.DecideWithdrawalReviewRequest) (*domain.WithdrawalReview, *domain.Dispute, error) {
	return s.decideWithdrawalReview(ctx, disputeID, reviewID, req, true)
}

// DeclineWithdrawalReview refuses the queued withdrawal: the case stays open and unchanged, and a new request may follow.
func (s *PgStore) DeclineWithdrawalReview(ctx context.Context, disputeID, reviewID string, req domain.DecideWithdrawalReviewRequest) (*domain.WithdrawalReview, *domain.Dispute, error) {
	return s.decideWithdrawalReview(ctx, disputeID, reviewID, req, false)
}

func (s *PgStore) decideWithdrawalReview(ctx context.Context, disputeID, reviewID string, req domain.DecideWithdrawalReviewRequest, approve bool) (*domain.WithdrawalReview, *domain.Dispute, error) {
	if err := req.Validate(); err != nil {
		return nil, nil, err
	}
	hold, err := normalisedDecisionHold(req.HoldCheck)
	if err != nil {
		return nil, nil, err
	}
	var rv *domain.WithdrawalReview
	cmd := disputeCmd{from: openCaseStatuses, check: func(d *domain.Dispute, o *domain.Obligation, a Audit) error {
		if err := independent(d, o, a); err != nil {
			return err
		}
		return notReconcilable(d)
	}, payload: func(d *domain.Dispute) any { return withdrawalReviewPayload{d, rv} }}
	if approve {
		cmd.to, cmd.touch, cmd.eventType = domain.DisputeWithdrawn, true, "obligation.dispute_withdrawn"
		cmd.note = "withdrawal review " + reviewID + " approved: " + req.Note
		cmd.apply = func(tx pgx.Tx, d *domain.Dispute, _ *domain.Obligation, a Audit, now time.Time) error {
			r, err := decideReview(ctx, tx, d, reviewID, domain.WithdrawalReviewApproved, req, hold, a, now)
			if err != nil {
				return err
			}
			rv = r
			wo, by, reason := domain.OutcomeWithdrawn, r.RequestedBy, r.WithdrawalReason
			d.WithdrawalLegalHoldCheck = hold
			d.WithdrawnBy, d.WithdrawnAt, d.WithdrawalReason, d.OutcomeCode = &by, &now, &reason, &wo
			return s.emit(ctx, tx, d.TenantID, EventDisputeWithdrawalReviewApprove, d.ObligationID, d.LegalEntityID, withdrawalReviewPayload{d, rv})
		}
	} else {
		cmd.eventType = EventDisputeWithdrawalReviewDecline
		cmd.note = "withdrawal review " + reviewID + " declined: " + req.Note
		cmd.apply = func(tx pgx.Tx, d *domain.Dispute, _ *domain.Obligation, a Audit, now time.Time) error {
			r, err := decideReview(ctx, tx, d, reviewID, domain.WithdrawalReviewDeclined, req, hold, a, now)
			rv = r
			return err
		}
	}
	d, err := s.transition(ctx, disputeID, cmd)
	if errors.Is(err, domain.ErrDisputeWrongStatus) {
		// A resolved case is not open, so the status check fires first; a review voided by that resolution gets its own answer.
		if voided, e := s.reviewIsVoided(ctx, disputeID, reviewID); e == nil && voided {
			return nil, nil, domain.ErrWithdrawalReviewVoided
		}
	}
	if err != nil {
		return nil, nil, err
	}
	return rv, d, nil
}

func (s *PgStore) reviewIsVoided(ctx context.Context, disputeID, reviewID string) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return false, err
	}
	var st string
	if err := tx.QueryRow(ctx, `SELECT status FROM obligation_dispute_withdrawal_reviews WHERE review_id=$1 AND tenant_id=$2 AND dispute_id=$3`,
		reviewID, tenantID, disputeID).Scan(&st); err != nil {
		return false, err
	}
	return st == domain.WithdrawalReviewVoided, nil
}

// voidPendingWithdrawalReview runs inside the transaction that resolves a case (Q6): a withdrawal review still PENDING for the
// case is moot, so it becomes VOIDED with the fixed reason code, the outcome of the resolving decision, the time and the
// actor. It writes a history entry and an outbox event, and inherits the resolve command's correlation id. A review already
// decided is not matched (only PENDING rows are), and with no pending review nothing is written.
func (s *PgStore) voidPendingWithdrawalReview(ctx context.Context, tx pgx.Tx, d *domain.Dispute, a Audit, now time.Time) error {
	outcome := ""
	if d.OutcomeCode != nil {
		outcome = string(*d.OutcomeCode)
	}
	rv, err := scanReview(tx.QueryRow(ctx, `UPDATE obligation_dispute_withdrawal_reviews
		SET status='VOIDED', voided_at=$1, void_reason_code=$2, void_outcome_code=$3, voided_by=$4, voided_subject=$5, void_correlation_id=$6
		WHERE tenant_id=$7 AND dispute_id=$8 AND status='PENDING' RETURNING `+reviewColumns,
		now, domain.VoidReasonDisputeResolvedBeforeReview, outcome, a.ActorID, a.Subject(), a.CorrelationID, d.TenantID, d.DisputeID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("void withdrawal review: %w", err)
	}
	rv.DisputeRowVersion = d.RowVersion
	rv.PreservationStatement = domain.PreservationStatement
	if err := appendDisputeEvent(ctx, tx, d, domain.DisputeResolved, domain.DisputeResolved, a.ActorID,
		"withdrawal review "+rv.ReviewID+" voided ("+domain.VoidReasonDisputeResolvedBeforeReview+"): case resolved with outcome "+outcome, nil); err != nil {
		return err
	}
	return s.emit(ctx, tx, d.TenantID, EventDisputeWithdrawalReviewVoided, d.ObligationID, d.LegalEntityID, withdrawalReviewPayload{d, rv})
}

// ---------------------------------------------------------------------------------------------------------------------
// D5: remedy ordered versus fulfilled
// ---------------------------------------------------------------------------------------------------------------------

// effectiveRemedyRefs are the remedy references of the decision now in force: the latest successor decision when there is
// one, else the case's own. A decision whose outcome orders no remedy (REJECTED) has none.
func effectiveRemedyRefs(ctx context.Context, tx pgx.Tx, d *domain.Dispute) ([]string, error) {
	if d.Status != domain.DisputeResolved {
		return []string{}, nil
	}
	var outcome string
	var refs []byte
	err := tx.QueryRow(ctx, `SELECT outcome_code, remedy_command_refs FROM obligation_dispute_successors WHERE tenant_id=$1 AND dispute_id=$2
		ORDER BY successor_version DESC LIMIT 1`, d.TenantID, d.DisputeID).Scan(&outcome, &refs)
	if errors.Is(err, pgx.ErrNoRows) {
		if d.OutcomeCode != nil && d.OutcomeCode.RequiresRemedy() {
			return append([]string{}, d.RemedyCommandRefs...), nil
		}
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []string{}
	if domain.OutcomeCode(outcome).RequiresRemedy() {
		_ = json.Unmarshal(refs, &out)
	}
	return out, nil
}

const fulfilmentColumns = `fulfilment_id, dispute_id, remedy_ref, evidence_ref, evidence_verification, note, recorded_by, recorded_at, idempotency_key`

func scanFulfilment(row pgx.Row) (*domain.RemedyFulfilment, error) {
	var f domain.RemedyFulfilment
	if err := row.Scan(&f.FulfilmentID, &f.DisputeID, &f.RemedyRef, &f.EvidenceRef, &f.EvidenceVerification, &f.Note, &f.RecordedBy, &f.RecordedAt, &f.IdempotencyKey); err != nil {
		return nil, err
	}
	return &f, nil
}

// attachFulfilments loads the recorded fulfilments of a case and derives RemedyFulfilment from them and the decision in force.
func attachFulfilments(ctx context.Context, tx pgx.Tx, d *domain.Dispute) error {
	rows, err := tx.Query(ctx, `SELECT `+fulfilmentColumns+` FROM obligation_dispute_remedy_fulfilments WHERE tenant_id=$1 AND dispute_id=$2 ORDER BY recorded_at, fulfilment_id`, d.TenantID, d.DisputeID)
	if err != nil {
		return err
	}
	recs := []domain.RemedyFulfilment{}
	for rows.Next() {
		f, err := scanFulfilment(rows)
		if err != nil {
			rows.Close()
			return err
		}
		recs = append(recs, *f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	ordered, err := effectiveRemedyRefs(ctx, tx, d)
	if err != nil {
		return err
	}
	d.RemedyFulfilments = recs
	d.RemedyFulfilment = domain.FulfilmentState(ordered, recs)
	return nil
}

type fulfilmentPayload struct {
	*domain.Dispute
	Fulfilment *domain.RemedyFulfilment `json:"remedy_fulfilment_record"`
}

// RecordRemedyFulfilment records that a remedy the decision ordered was carried out, with the evidence reference. The second
// result is true when the idempotency key was already used for this same record (a replay: nothing new is written).
//
// It needs the case's expected_version (428 without it), a RESOLVED case, and a remedy_ref the decision in force actually
// ordered. It writes one append-only row, a history entry and an event: the case row, the remedy ordered, the obligation, its
// due date and every clock are untouched; nothing is completed, tolled or reversed. Evidence enters as UNVERIFIED.
func (s *PgStore) RecordRemedyFulfilment(ctx context.Context, disputeID string, req domain.RecordRemedyFulfilmentRequest) (*domain.RemedyFulfilment, bool, error) {
	if err := req.Validate(); err != nil {
		return nil, false, err
	}
	if _, ok := ctx.Value(expectedDisputeVersionKey{}).(int64); !ok {
		return nil, false, domain.ErrExpectedVersionRequired
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, false, err
	}
	a, ok := AuditFrom(ctx)
	if !ok {
		return nil, false, ErrAuditMissing
	}
	d, err := s.lockDispute(ctx, tx, disputeID, tenantID)
	if err != nil {
		return nil, false, err
	}
	if d.Status != domain.DisputeResolved {
		return nil, false, domain.ErrDisputeNotDecided
	}
	if prev, err := scanFulfilment(tx.QueryRow(ctx, `SELECT `+fulfilmentColumns+` FROM obligation_dispute_remedy_fulfilments
		WHERE tenant_id=$1 AND dispute_id=$2 AND idempotency_key=$3`, tenantID, disputeID, req.IdempotencyKey)); err == nil {
		if prev.RemedyRef == req.RemedyRef && prev.EvidenceRef == req.EvidenceRef {
			return prev, true, nil
		}
		return nil, false, domain.ErrIdempotencyKeyReused
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, err
	}
	ordered, err := effectiveRemedyRefs(ctx, tx, d)
	if err != nil {
		return nil, false, err
	}
	found := false
	for _, o := range ordered {
		found = found || strings.TrimSpace(o) == req.RemedyRef
	}
	if !found {
		return nil, false, domain.ErrRemedyNotOrdered
	}
	now := time.Now().UTC()
	f := &domain.RemedyFulfilment{FulfilmentID: "rfl-" + uuid.NewString(), DisputeID: disputeID, RemedyRef: req.RemedyRef, EvidenceRef: req.EvidenceRef,
		EvidenceVerification: domain.EvidenceUnverified, Note: req.Note, RecordedBy: a.ActorID, RecordedAt: now, IdempotencyKey: req.IdempotencyKey}
	if _, err := tx.Exec(ctx, `INSERT INTO obligation_dispute_remedy_fulfilments
		(fulfilment_id, tenant_id, dispute_id, obligation_id, legal_entity_id, remedy_ref, evidence_ref, evidence_verification, note,
		 recorded_by, recorded_subject, recorded_at, idempotency_key, correlation_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,'UNVERIFIED',$8,$9,$10,$11,$12,$13)`,
		f.FulfilmentID, tenantID, disputeID, d.ObligationID, d.LegalEntityID, f.RemedyRef, f.EvidenceRef, f.Note, a.ActorID, a.Subject(), now, f.IdempotencyKey, a.CorrelationID); err != nil {
		return nil, false, fmt.Errorf("insert remedy fulfilment: %w", err)
	}
	if err := insertDisputeEvidence(ctx, tx, d, []string{f.EvidenceRef}, "dispute "+disputeID+" remedy fulfilment "+f.FulfilmentID+" (UNVERIFIED)", a.ActorID); err != nil {
		return nil, false, err
	}
	if err := appendDisputeEvent(ctx, tx, d, domain.DisputeResolved, domain.DisputeResolved, a.ActorID,
		"remedy fulfilment recorded for "+f.RemedyRef+" (evidence UNVERIFIED)", []string{f.EvidenceRef}); err != nil {
		return nil, false, err
	}
	if err := attachFulfilments(ctx, tx, d); err != nil {
		return nil, false, err
	}
	if err := s.emit(ctx, tx, tenantID, EventDisputeRemedyFulfilmentRecord, d.ObligationID, d.LegalEntityID, fulfilmentPayload{d, f}); err != nil {
		return nil, false, err
	}
	return f, false, tx.Commit(ctx)
}
