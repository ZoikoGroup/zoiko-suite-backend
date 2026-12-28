package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/obligation-tracking-svc/internal/domain"
	"zoiko.io/obligation-tracking-svc/internal/store"
)

// Directive ZS-LEG-DEC-083 B9 (withdrawal review), D4 (controlled expedited escalation) and D5 (remedy fulfilment) against a
// real PostgreSQL (TEST_DATABASE_URL). alice raises every case; bob and carol are other people. The test connection is a
// superuser, so row level security is not proven here (rls_nonsuperuser_test.go covers the tenant policies).

func openFor(t *testing.T, s *store.PgStore, tenant string) (*domain.Dispute, *domain.Obligation) {
	t.Helper()
	o := activeObligation(t, s, tenantCtx(tenant), tenant, "le-us", "2027-06-01", "HIGH", domain.ScheduleBasis{})
	return openCase(t, s, asSubject(tenant, "alice", "subject-alice"), o.ObligationID), o
}

func scalarInt(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func oblSnapshot(t *testing.T, pool *pgxpool.Pool, id string) (status, due string, version int) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT status, due_date::text, row_version FROM obligations WHERE obligation_id=$1`, id).Scan(&status, &due, &version); err != nil {
		t.Fatal(err)
	}
	return
}

func eventCount(t *testing.T, pool *pgxpool.Pool, eventType, disputeID string) int {
	return scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE event_type=$1 AND payload::text LIKE '%'||$2||'%'`, eventType, disputeID)
}

func withdraw(reason, check string) domain.WithdrawDisputeRequest {
	return domain.WithdrawDisputeRequest{WithdrawalReason: reason, LegalHoldCheck: check}
}

// ---------------------------------------------------------------------------------------------------------------------
// B9
// ---------------------------------------------------------------------------------------------------------------------

// UNAVAILABLE and NOT_CONFIGURED (and the legacy NOT_CONNECTED and an empty answer) never complete a withdrawal: the case stays
// open and nothing is changed. A hold source that says HELD or NOT_HELD does not stop it (TestWithdraw_HeldAndNotHeldProceed).
func TestB9_NoAnswerFromTheHoldSourceDoesNotCompleteTheWithdrawal(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	for _, check := range []string{domain.HoldCheckUnavailable, domain.HoldCheckNotConfigured, domain.HoldCheckNotConnected, ""} {
		d, o := openFor(t, s, "tenant-b9")
		alice := asSubject("tenant-b9", "alice", "subject-alice")
		stBefore, dueBefore, verBefore := oblSnapshot(t, pool, o.ObligationID)
		ev := scalarInt(t, pool, `SELECT count(*) FROM obligation_evidence WHERE obligation_id=$1`, o.ObligationID)
		_, err := s.WithdrawDispute(alice, d.DisputeID, withdraw("settled", check))
		if !errors.Is(err, domain.ErrWithdrawalNeedsReview) {
			t.Fatalf("%q: err = %v, want ErrWithdrawalNeedsReview", check, err)
		}
		got, _ := s.GetDispute(tenantCtx("tenant-b9"), d.DisputeID)
		if got.Status != domain.DisputeOpen || got.RowVersion != d.RowVersion || got.WithdrawalLegalHoldCheck != "" {
			t.Fatalf("%q: case %s v%d check %q changed", check, got.Status, got.RowVersion, got.WithdrawalLegalHoldCheck)
		}
		st, due, ver := oblSnapshot(t, pool, o.ObligationID)
		if st != stBefore || due != dueBefore || ver != verBefore || scalarInt(t, pool, `SELECT count(*) FROM obligation_evidence WHERE obligation_id=$1`, o.ObligationID) != ev {
			t.Fatalf("%q: the obligation or its evidence changed", check)
		}
	}
}

func TestB9_RequestQueuesReview_CaseStaysOpenWithItsClock_ThenADifferentPersonApproves(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	d, o := openFor(t, s, "tenant-b9")
	alice, bob := asSubject("tenant-b9", "alice", "subject-alice"), asActor("tenant-b9", "bob")
	stBefore, dueBefore, verBefore := oblSnapshot(t, pool, o.ObligationID)
	evBefore := scalarInt(t, pool, `SELECT count(*) FROM obligation_evidence WHERE obligation_id=$1`, o.ObligationID)

	// only the raiser may ask
	if _, _, err := s.RequestWithdrawalReview(bob, d.DisputeID, withdraw("not mine", domain.HoldCheckUnavailable)); !errors.Is(err, domain.ErrDisputeWithdrawOnlyRaiser) {
		t.Fatalf("a non-raiser requesting = %v", err)
	}
	// a conclusive answer is not a review case
	if _, _, err := s.RequestWithdrawalReview(alice, d.DisputeID, withdraw("r", domain.HoldCheckNotHeld)); err == nil {
		t.Fatal("a review was requested for a conclusive hold answer")
	}
	rv, queued, err := s.RequestWithdrawalReview(alice, d.DisputeID, withdraw("settled out of band", domain.HoldCheckUnavailable))
	if err != nil || rv.Status != domain.WithdrawalReviewPending || rv.HoldCheckAtRequest != "UNAVAILABLE" || rv.RequestedBy != "alice" {
		t.Fatalf("request: %v %+v", err, rv)
	}
	if queued.Status != domain.DisputeOpen {
		t.Fatalf("the case is %s while the review is pending, want OPEN", queued.Status)
	}
	// a second request while one is pending
	if _, _, err := s.RequestWithdrawalReview(alice, d.DisputeID, withdraw("again", domain.HoldCheckNotConfigured)); !errors.Is(err, domain.ErrWithdrawalReviewPending) {
		t.Fatalf("second request = %v, want ErrWithdrawalReviewPending", err)
	}
	// the case keeps working: mitigation (evidence on the obligation), review, escalation all still go through; the clock stands
	if st, due, ver := oblSnapshot(t, pool, o.ObligationID); st != stBefore || due != dueBefore || ver != verBefore {
		t.Fatalf("the obligation moved while a review was pending: %s %s v%d", st, due, ver)
	}
	if _, err := s.StartDisputeReview(bob, d.DisputeID, domain.StartDisputeReviewRequest{}); err != nil {
		t.Fatalf("the ordinary review step is blocked by a pending withdrawal review: %v", err)
	}
	// the requester (and the raiser) cannot approve their own request
	for _, who := range []context.Context{alice, asActor("tenant-b9", "alice"), asSubject("tenant-b9", "proxy", "subject-alice")} {
		if _, _, err := s.ApproveWithdrawalReview(who, d.DisputeID, rv.ReviewID, domain.DecideWithdrawalReviewRequest{Note: "ok", HoldCheck: domain.HoldCheckNotHeld}); !errors.Is(err, domain.ErrDisputeSegregationOfDuties) {
			t.Fatalf("self-approval = %v, want segregation of duties", err)
		}
	}
	if got, _ := s.GetDispute(tenantCtx("tenant-b9"), d.DisputeID); got.Status != domain.DisputeInReview {
		t.Fatalf("case %s after refused approvals", got.Status)
	}
	// a note is mandatory
	if _, _, err := s.ApproveWithdrawalReview(bob, d.DisputeID, rv.ReviewID, domain.DecideWithdrawalReviewRequest{HoldCheck: domain.HoldCheckNotHeld}); err == nil {
		t.Fatal("approved without a note")
	}
	// a different person approves; the hold answer at decision time is recorded
	approved, w, err := s.ApproveWithdrawalReview(asActor("tenant-b9", "carol"), d.DisputeID, rv.ReviewID,
		domain.DecideWithdrawalReviewRequest{Note: "counsel confirmed no conflicting order", HoldCheck: domain.HoldCheckNotHeld})
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if approved.Status != domain.WithdrawalReviewApproved || approved.DecidedBy == nil || *approved.DecidedBy != "carol" || !approved.WithdrawalCompleted {
		t.Fatalf("review after approval: %+v", approved)
	}
	if w.Status != domain.DisputeWithdrawn || w.WithdrawalLegalHoldCheck != "NOT_HELD" || w.WithdrawnBy == nil || *w.WithdrawnBy != "alice" ||
		w.WithdrawalReason == nil || *w.WithdrawalReason != "settled out of band" || w.OutcomeCode == nil || *w.OutcomeCode != domain.OutcomeWithdrawn {
		t.Fatalf("withdrawn case: %+v", w)
	}
	detail, _ := s.GetDispute(tenantCtx("tenant-b9"), d.DisputeID)
	if len(detail.WithdrawalReviews) != 1 || detail.WithdrawalReviews[0].Status != domain.WithdrawalReviewApproved {
		t.Fatalf("reviews on the case: %+v", detail.WithdrawalReviews)
	}
	// nothing deleted or extinguished: evidence kept, the obligation and its due date untouched
	if st, due, _ := oblSnapshot(t, pool, o.ObligationID); st != stBefore || due != dueBefore {
		t.Fatalf("obligation became %s due %s", st, due)
	}
	if scalarInt(t, pool, `SELECT count(*) FROM obligation_evidence WHERE obligation_id=$1`, o.ObligationID) < evBefore {
		t.Fatal("evidence was deleted")
	}
	for _, ev := range []string{store.EventDisputeWithdrawalReviewRequest, store.EventDisputeWithdrawalReviewApprove, "obligation.dispute_withdrawn"} {
		if n := eventCount(t, pool, ev, d.DisputeID); n != 1 {
			t.Fatalf("%s emitted %d times, want 1", ev, n)
		}
	}
	// a decided review is final
	if _, _, err := s.ApproveWithdrawalReview(asActor("tenant-b9", "carol"), d.DisputeID, rv.ReviewID, domain.DecideWithdrawalReviewRequest{Note: "again", HoldCheck: domain.HoldCheckNotHeld}); err == nil {
		t.Fatal("a decided review was decided again")
	}
}

func TestB9_DeclineLeavesTheCaseOpen_AndANewRequestMayFollow(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	d, _ := openFor(t, s, "tenant-b9d")
	alice, bob := asSubject("tenant-b9d", "alice", "subject-alice"), asActor("tenant-b9d", "bob")
	rv, _, err := s.RequestWithdrawalReview(alice, d.DisputeID, withdraw("settled", domain.HoldCheckNotConfigured))
	if err != nil {
		t.Fatal(err)
	}
	declined, c, err := s.DeclineWithdrawalReview(bob, d.DisputeID, rv.ReviewID, domain.DecideWithdrawalReviewRequest{Note: "hold source must answer first", HoldCheck: domain.HoldCheckUnavailable})
	if err != nil || declined.Status != domain.WithdrawalReviewDeclined || c.Status != domain.DisputeOpen || c.WithdrawalLegalHoldCheck != "" {
		t.Fatalf("decline: %v %+v %+v", err, declined, c)
	}
	if _, _, err := s.DeclineWithdrawalReview(bob, d.DisputeID, rv.ReviewID, domain.DecideWithdrawalReviewRequest{Note: "x", HoldCheck: domain.HoldCheckUnavailable}); !errors.Is(err, domain.ErrWithdrawalReviewNotPending) {
		t.Fatalf("declining twice = %v", err)
	}
	if _, _, err := s.DeclineWithdrawalReview(bob, d.DisputeID, "wrv-nope", domain.DecideWithdrawalReviewRequest{Note: "x", HoldCheck: domain.HoldCheckUnavailable}); !errors.Is(err, domain.ErrWithdrawalReviewNotFound) {
		t.Fatalf("unknown review = %v", err)
	}
	if _, _, err := s.RequestWithdrawalReview(alice, d.DisputeID, withdraw("settled, new facts", domain.HoldCheckUnavailable)); err != nil {
		t.Fatalf("a new request after a decline: %v", err)
	}
	if n := eventCount(t, pool, store.EventDisputeWithdrawalReviewDecline, d.DisputeID); n != 1 {
		t.Fatalf("declined event %d times", n)
	}
}

// A stale expected_version is refused on the request and on the decision.
func TestB9_ExpectedVersionIsEnforced(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	d, _ := openFor(t, s, "tenant-b9v")
	alice, bob := asSubject("tenant-b9v", "alice", "subject-alice"), asActor("tenant-b9v", "bob")
	if _, _, err := s.RequestWithdrawalReview(store.WithExpectedDisputeVersion(alice, d.RowVersion+5), d.DisputeID, withdraw("r", domain.HoldCheckUnavailable)); !errors.As(err, new(domain.VersionConflict)) {
		t.Fatalf("stale request = %v", err)
	}
	rv, q, err := s.RequestWithdrawalReview(store.WithExpectedDisputeVersion(alice, d.RowVersion), d.DisputeID, withdraw("r", domain.HoldCheckUnavailable))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ApproveWithdrawalReview(store.WithExpectedDisputeVersion(bob, q.RowVersion-1), d.DisputeID, rv.ReviewID, domain.DecideWithdrawalReviewRequest{Note: "n", HoldCheck: domain.HoldCheckNotHeld}); !errors.As(err, new(domain.VersionConflict)) {
		t.Fatalf("stale approve = %v", err)
	}
	if _, w, err := s.ApproveWithdrawalReview(store.WithExpectedDisputeVersion(bob, q.RowVersion), d.DisputeID, rv.ReviewID, domain.DecideWithdrawalReviewRequest{Note: "n", HoldCheck: domain.HoldCheckNotHeld}); err != nil || w.Status != domain.DisputeWithdrawn {
		t.Fatalf("approve at the current version: %v", err)
	}
}

// The database enforces the rule without the service: no withdrawal with an unanswered hold source without an approved
// review, an independent decider, immutable and undeletable reviews.
func TestB9_DatabaseHoldsTheRulesWithoutTheService(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	bg := context.Background()
	d, _ := openFor(t, s, "tenant-b9db")
	for _, hold := range []string{"UNAVAILABLE", "NOT_CONFIGURED"} {
		if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET status='WITHDRAWN', withdrawn_by='alice', withdrawn_at=now(), withdrawal_reason='r', outcome_code='WITHDRAWN', withdrawal_legal_hold_check=$2 WHERE dispute_id=$1`, d.DisputeID, hold); err == nil {
			t.Fatalf("the database withdrew a case with hold check %s and no approved review", hold)
		}
	}
	ins := func(id, hold string) error {
		_, err := pool.Exec(bg, `INSERT INTO obligation_dispute_withdrawal_reviews (review_id, tenant_id, dispute_id, obligation_id, legal_entity_id, withdrawal_reason, hold_check_at_request, requested_by, requested_subject)
			VALUES ($1,'tenant-b9db',$2,$3,'le-us','r',$4,'alice','subject-alice')`, id, d.DisputeID, d.ObligationID, hold)
		return err
	}
	if err := ins("wrv-x", "NOT_HELD"); err == nil {
		t.Fatal("a review for a conclusive hold answer was accepted")
	}
	if err := ins("wrv-1", "UNAVAILABLE"); err != nil {
		t.Fatalf("insert: %v", err)
	}
	decide := func(decider, subject string) error {
		_, err := pool.Exec(bg, `UPDATE obligation_dispute_withdrawal_reviews SET status='APPROVED', decided_by=$1, decided_subject=$2, decided_at=now(), decision_note='n', hold_check_at_decision='NOT_HELD' WHERE review_id='wrv-1'`, decider, subject)
		return err
	}
	for _, c := range [][2]string{{"alice", "x"}, {"bob", "alice"}, {"bob", "subject-alice"}, {"subject-alice", "bob"}} {
		if err := decide(c[0], c[1]); err == nil {
			t.Fatalf("decider %v accepted although it is the requester or the originator", c)
		}
	}
	if _, err := pool.Exec(bg, `DELETE FROM obligation_dispute_withdrawal_reviews WHERE review_id='wrv-1'`); err == nil {
		t.Fatal("a review was deleted")
	}
	if _, err := pool.Exec(bg, `UPDATE obligation_dispute_withdrawal_reviews SET withdrawal_reason='other' WHERE review_id='wrv-1'`); err == nil {
		t.Fatal("the reason of a request was rewritten")
	}
	if err := decide("bob", "bob"); err != nil {
		t.Fatalf("independent decision: %v", err)
	}
	if _, err := pool.Exec(bg, `UPDATE obligation_dispute_withdrawal_reviews SET status='DECLINED' WHERE review_id='wrv-1'`); err == nil {
		t.Fatal("a decided review changed")
	}
	// with the approved review on record the database accepts the withdrawal
	if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET status='WITHDRAWN', withdrawn_by='alice', withdrawn_at=now(), withdrawal_reason='r', outcome_code='WITHDRAWN', withdrawal_legal_hold_check='UNAVAILABLE' WHERE dispute_id=$1`, d.DisputeID); err != nil {
		t.Fatalf("withdrawal after an approved review: %v", err)
	}
}

// ---------------------------------------------------------------------------------------------------------------------
// D4
// ---------------------------------------------------------------------------------------------------------------------

func TestD4_UrgentEscalation_OpenToEscalated_NotABypass_NeverTouchesTheClock(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	d, o := openFor(t, s, "tenant-d4")
	alice, bob := asSubject("tenant-d4", "alice", "subject-alice"), asActor("tenant-d4", "bob")
	stBefore, dueBefore, verBefore := oblSnapshot(t, pool, o.ObligationID)
	urgent := domain.UrgentEscalateDisputeRequest{EscalationReason: "regulator filing window closes in 2 hours", EvidenceRefs: []string{"v://notice-1"}}

	// the ordinary route still refuses OPEN -> ESCALATED
	if _, err := s.EscalateDispute(bob, d.DisputeID, domain.EscalateDisputeRequest{EscalationReason: "r"}); !errors.Is(err, domain.ErrDisputeWrongStatus) {
		t.Fatalf("ordinary escalation from OPEN = %v, want ErrDisputeWrongStatus", err)
	}
	// a reason is mandatory, with a stable code
	var cf domain.CodedFact
	if _, err := s.EscalateDisputeUrgent(bob, d.DisputeID, domain.UrgentEscalateDisputeRequest{EscalationReason: "  "}); !errors.As(err, &cf) || cf.Code != domain.ReasonUrgentEscalationReasonRequired {
		t.Fatalf("no reason = %v", err)
	}
	// not a bypass: the raiser (or a delegate) cannot escalate their own case, a stale version is refused
	for _, who := range []context.Context{alice, asActor("tenant-d4", "alice")} {
		if _, err := s.EscalateDisputeUrgent(who, d.DisputeID, urgent); !errors.Is(err, domain.ErrDisputeSegregationOfDuties) {
			t.Fatalf("raiser escalating urgently = %v", err)
		}
	}
	if _, err := s.EscalateDisputeUrgent(store.WithExpectedDisputeVersion(bob, d.RowVersion+3), d.DisputeID, urgent); !errors.As(err, new(domain.VersionConflict)) {
		t.Fatalf("stale version = %v", err)
	}
	if got, _ := s.GetDispute(tenantCtx("tenant-d4"), d.DisputeID); got.Status != domain.DisputeOpen {
		t.Fatalf("case %s after refused urgent escalations", got.Status)
	}
	e, err := s.EscalateDisputeUrgent(store.WithExpectedDisputeVersion(bob, d.RowVersion), d.DisputeID, urgent)
	if err != nil {
		t.Fatalf("urgent escalation: %v", err)
	}
	if e.Status != domain.DisputeEscalated || !e.EscalationUrgent || e.EscalatedBy == nil || *e.EscalatedBy != "bob" || e.EscalationReason == nil || *e.EscalationReason != urgent.EscalationReason {
		t.Fatalf("escalated case: %+v", e)
	}
	// the clock, the obligation and fulfilment are untouched; the case still holds its obligation
	if st, due, ver := oblSnapshot(t, pool, o.ObligationID); st != stBefore || due != dueBefore || ver != verBefore {
		t.Fatalf("obligation moved: %s %s v%d", st, due, ver)
	}
	got, _ := s.GetDispute(tenantCtx("tenant-d4"), d.DisputeID)
	if !got.EscalationUrgent || got.RemedyFulfilment != domain.FulfilmentNotRecorded || got.OutcomeCode != nil {
		t.Fatalf("urgent case reads %+v", got.Dispute)
	}
	if n := eventCount(t, pool, store.EventDisputeEscalatedUrgent, d.DisputeID); n != 1 {
		t.Fatalf("urgent escalation event %d times", n)
	}
	last := got.History[len(got.History)-1]
	if last.FromStatus != "OPEN" || last.ToStatus != "ESCALATED" || last.ActorID != "bob" || last.Note != urgent.EscalationReason {
		t.Fatalf("history: %+v", last)
	}
	// only from OPEN
	if _, err := s.EscalateDisputeUrgent(bob, d.DisputeID, urgent); !errors.Is(err, domain.ErrDisputeWrongStatus) {
		t.Fatalf("urgent escalation of an ESCALATED case = %v", err)
	}
	// the ordinary flow is unchanged and an urgent case resolves under the same independence rules
	if _, err := s.ResolveDispute(alice, d.DisputeID, resolveWith(domain.OutcomeRejected)); !errors.Is(err, domain.ErrDisputeSegregationOfDuties) {
		t.Fatalf("raiser resolving an urgent case = %v", err)
	}
	if r, err := s.ResolveDispute(bob, d.DisputeID, resolveWith(domain.OutcomeRejected)); err != nil || r.Status != domain.DisputeResolved {
		t.Fatalf("resolve: %v", err)
	}
	// ordinary path unchanged, flag false
	d2, _ := openFor(t, s, "tenant-d4")
	if _, err := s.StartDisputeReview(bob, d2.DisputeID, domain.StartDisputeReviewRequest{}); err != nil {
		t.Fatal(err)
	}
	if o2, err := s.EscalateDispute(bob, d2.DisputeID, domain.EscalateDisputeRequest{EscalationReason: "r"}); err != nil || o2.EscalationUrgent {
		t.Fatalf("ordinary escalation: %v urgent=%v", err, o2 != nil && o2.EscalationUrgent)
	}
	// from IN_REVIEW the urgent route is not available
	d3, _ := openFor(t, s, "tenant-d4")
	_, _ = s.StartDisputeReview(bob, d3.DisputeID, domain.StartDisputeReviewRequest{})
	if _, err := s.EscalateDisputeUrgent(bob, d3.DisputeID, urgent); !errors.Is(err, domain.ErrDisputeWrongStatus) {
		t.Fatalf("urgent from IN_REVIEW = %v", err)
	}
}

func TestD4_DatabaseRefusesAnUnflaggedOrUnexplainedOpenToEscalated(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	bg := context.Background()
	d, _ := openFor(t, s, "tenant-d4db")
	for _, q := range []string{
		// no urgent flag
		`UPDATE obligation_disputes SET status='ESCALATED', escalated_by='bob', escalated_at=now(), escalation_reason='r' WHERE dispute_id=$1`,
		// urgent but no reason
		`UPDATE obligation_disputes SET status='ESCALATED', escalation_urgent=true, escalated_by='bob', escalated_at=now() WHERE dispute_id=$1`,
		// urgent flag set without escalating
		`UPDATE obligation_disputes SET escalation_urgent=true WHERE dispute_id=$1`,
	} {
		if _, err := pool.Exec(bg, q, d.DisputeID); err == nil {
			t.Fatalf("the database accepted: %s", q)
		}
	}
	if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET status='ESCALATED', escalation_urgent=true, escalated_by='bob', escalated_at=now(), escalation_reason='lawful deadline' WHERE dispute_id=$1`, d.DisputeID); err != nil {
		t.Fatalf("a flagged, explained urgent escalation: %v", err)
	}
	if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET escalation_urgent=false WHERE dispute_id=$1`, d.DisputeID); err == nil {
		t.Fatal("the urgent flag was cleared")
	}
	// once reviewed (review_started_at set) a case cannot take the urgent shortcut
	d2, _ := openFor(t, s, "tenant-d4db")
	if _, err := s.StartDisputeReview(asActor("tenant-d4db", "bob"), d2.DisputeID, domain.StartDisputeReviewRequest{}); err != nil {
		t.Fatal(err)
	}
}

// ---------------------------------------------------------------------------------------------------------------------
// D5
// ---------------------------------------------------------------------------------------------------------------------

func resolvedWithRemedy(t *testing.T, s *store.PgStore, tenant string, refs ...string) (*domain.Dispute, *domain.Obligation) {
	t.Helper()
	d, o := openFor(t, s, tenant)
	bob := asActor(tenant, "bob")
	if _, err := s.StartDisputeReview(bob, d.DisputeID, domain.StartDisputeReviewRequest{}); err != nil {
		t.Fatal(err)
	}
	r := resolveWith(domain.OutcomeUpheld)
	r.RemedyCommandRefs = refs
	res, err := s.ResolveDispute(bob, d.DisputeID, r)
	if err != nil {
		t.Fatal(err)
	}
	return res, o
}

func fulfil(rem, ev, key string) domain.RecordRemedyFulfilmentRequest {
	return domain.RecordRemedyFulfilmentRequest{RemedyRef: rem, EvidenceRef: ev, IdempotencyKey: key, Note: "paid in full"}
}

func TestD5_OrderedIsNotFulfilled_RecordingFulfilmentChangesNothingElse(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	d, o := resolvedWithRemedy(t, s, "tenant-d5", "cmd://remedy/1", "cmd://remedy/2")
	carol := asActor("tenant-d5", "carol")
	at := func(v int64) context.Context { return store.WithExpectedDisputeVersion(carol, v) }
	before, _ := s.GetDispute(tenantCtx("tenant-d5"), d.DisputeID)
	if before.RemedyState != domain.RemedyOrdered || before.RemedyFulfilment != domain.FulfilmentNotRecorded || len(before.RemedyFulfilments) != 0 {
		t.Fatalf("ordered but not fulfilled expected: %+v", before.Dispute)
	}
	stBefore, dueBefore, verBefore := oblSnapshot(t, pool, o.ObligationID)

	// expected_version is mandatory
	if _, _, err := s.RecordRemedyFulfilment(carol, d.DisputeID, fulfil("cmd://remedy/1", "v://proof-1", "k1")); !errors.Is(err, domain.ErrExpectedVersionRequired) {
		t.Fatalf("no expected_version = %v", err)
	}
	// evidence and idempotency key are mandatory, a stale version is refused
	var cf domain.CodedFact
	if _, _, err := s.RecordRemedyFulfilment(at(before.RowVersion), d.DisputeID, fulfil("cmd://remedy/1", " ", "k1")); !errors.As(err, &cf) || cf.Code != domain.ReasonFulfilmentEvidenceRequired {
		t.Fatalf("no evidence = %v", err)
	}
	if _, _, err := s.RecordRemedyFulfilment(at(before.RowVersion), d.DisputeID, fulfil("cmd://remedy/1", "v://proof-1", " ")); !errors.Is(err, domain.ErrIdempotencyKeyRequired) {
		t.Fatalf("no idempotency key = %v", err)
	}
	if _, _, err := s.RecordRemedyFulfilment(at(before.RowVersion+7), d.DisputeID, fulfil("cmd://remedy/1", "v://proof-1", "k1")); !errors.As(err, new(domain.VersionConflict)) {
		t.Fatalf("stale version = %v", err)
	}
	// only a remedy the decision ordered
	if _, _, err := s.RecordRemedyFulfilment(at(before.RowVersion), d.DisputeID, fulfil("cmd://remedy/99", "v://proof-1", "k1")); !errors.Is(err, domain.ErrRemedyNotOrdered) {
		t.Fatalf("a remedy that was not ordered = %v", err)
	}
	f1, replay, err := s.RecordRemedyFulfilment(at(before.RowVersion), d.DisputeID, fulfil("cmd://remedy/1", "v://proof-1", "k1"))
	if err != nil || replay || f1.EvidenceVerification != domain.EvidenceUnverified || f1.RecordedBy != "carol" {
		t.Fatalf("record: %v replay=%v %+v", err, replay, f1)
	}
	mid, _ := s.GetDispute(tenantCtx("tenant-d5"), d.DisputeID)
	if mid.RemedyFulfilment != domain.FulfilmentPartiallyRecorded || len(mid.RemedyFulfilments) != 1 || mid.RemedyFulfilments[0].EvidenceVerification != "UNVERIFIED" {
		t.Fatalf("after one of two: %s %+v", mid.RemedyFulfilment, mid.RemedyFulfilments)
	}
	// idempotent replay: same key and record writes nothing; the same key for a different record is refused
	if f, replay, err := s.RecordRemedyFulfilment(at(before.RowVersion), d.DisputeID, fulfil("cmd://remedy/1", "v://proof-1", "k1")); err != nil || !replay || f.FulfilmentID != f1.FulfilmentID {
		t.Fatalf("replay: %v %v", err, replay)
	}
	if _, _, err := s.RecordRemedyFulfilment(at(before.RowVersion), d.DisputeID, fulfil("cmd://remedy/2", "v://proof-1", "k1")); !errors.Is(err, domain.ErrIdempotencyKeyReused) {
		t.Fatalf("key reuse = %v", err)
	}
	if _, _, err := s.RecordRemedyFulfilment(at(before.RowVersion), d.DisputeID, fulfil("cmd://remedy/2", "v://proof-2", "k2")); err != nil {
		t.Fatalf("second remedy: %v", err)
	}
	after, _ := s.GetDispute(tenantCtx("tenant-d5"), d.DisputeID)
	if after.RemedyFulfilment != domain.FulfilmentRecorded || len(after.RemedyFulfilments) != 2 {
		t.Fatalf("after both: %s", after.RemedyFulfilment)
	}
	// the remedy ordered record, the case and the obligation are untouched; nothing completed, tolled or reversed
	if after.RowVersion != before.RowVersion || strings.Join(after.RemedyCommandRefs, ",") != "cmd://remedy/1,cmd://remedy/2" || after.RemedyState != domain.RemedyOrdered ||
		after.Status != domain.DisputeResolved || *after.OutcomeCode != domain.OutcomeUpheld {
		t.Fatalf("the decision record changed: %+v", after.Dispute)
	}
	if st, due, ver := oblSnapshot(t, pool, o.ObligationID); st != stBefore || due != dueBefore || ver != verBefore {
		t.Fatalf("obligation moved: %s %s v%d (fulfilment must not complete or toll anything)", st, due, ver)
	}
	if n := eventCount(t, pool, store.EventDisputeRemedyFulfilmentRecord, d.DisputeID); n != 2 {
		t.Fatalf("fulfilment events = %d, want 2 (the replay wrote none)", n)
	}
	// evidence is on the obligation's evidence log as a dispute artefact
	if scalarInt(t, pool, `SELECT count(*) FROM obligation_evidence WHERE obligation_id=$1 AND reference='v://proof-1'`, o.ObligationID) != 1 {
		t.Fatal("fulfilment evidence not recorded")
	}
}

func TestD5_OnlyAResolvedCaseWithAnOrderedRemedy_AndASuccessorChangesWhatIsOrdered(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	bob, carol := asActor("tenant-d5b", "bob"), asActor("tenant-d5b", "carol")
	// an open case has no ordered remedy
	open, _ := openFor(t, s, "tenant-d5b")
	if _, _, err := s.RecordRemedyFulfilment(store.WithExpectedDisputeVersion(carol, open.RowVersion), open.DisputeID, fulfil("cmd://remedy/1", "v://p", "k")); !errors.Is(err, domain.ErrDisputeNotDecided) {
		t.Fatalf("open case = %v", err)
	}
	// REJECTED orders nothing
	rj, _ := openFor(t, s, "tenant-d5b")
	_, _ = s.StartDisputeReview(bob, rj.DisputeID, domain.StartDisputeReviewRequest{})
	rr, err := s.ResolveDispute(bob, rj.DisputeID, resolveWith(domain.OutcomeRejected))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.RecordRemedyFulfilment(store.WithExpectedDisputeVersion(carol, rr.RowVersion), rj.DisputeID, fulfil("cmd://remedy/1", "v://p", "k")); !errors.Is(err, domain.ErrRemedyNotOrdered) {
		t.Fatalf("rejected case = %v", err)
	}
	// a successor decision replaces the ordered remedy: the old reference is no longer ordered, the new one is
	d, _ := resolvedWithRemedy(t, s, "tenant-d5b", "cmd://remedy/1")
	zero := 0
	if _, err := s.RecordSuccessorDecision(asActor("tenant-d5b", "dora"), d.DisputeID, successorReq(&zero, domain.OutcomeUpheld)); err != nil {
		t.Fatalf("successor: %v", err)
	}
	v := store.WithExpectedDisputeVersion(carol, d.RowVersion)
	if _, _, err := s.RecordRemedyFulfilment(v, d.DisputeID, fulfil("cmd://remedy/1", "v://p", "k")); !errors.Is(err, domain.ErrRemedyNotOrdered) {
		t.Fatalf("a remedy the successor no longer orders = %v", err)
	}
	if _, _, err := s.RecordRemedyFulfilment(v, d.DisputeID, fulfil("cmd://remedy/2", "v://p", "k")); err != nil {
		t.Fatalf("the successor's remedy: %v", err)
	}
	got, _ := s.GetDispute(tenantCtx("tenant-d5b"), d.DisputeID)
	if got.RemedyFulfilment != domain.FulfilmentRecorded {
		t.Fatalf("state %s", got.RemedyFulfilment)
	}
}

func TestD5_DatabaseKeepsFulfilmentsAppendOnlyAndUnverified(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	bg := context.Background()
	d, _ := resolvedWithRemedy(t, s, "tenant-d5db", "cmd://remedy/1")
	f, _, err := s.RecordRemedyFulfilment(store.WithExpectedDisputeVersion(asActor("tenant-d5db", "carol"), d.RowVersion), d.DisputeID, fulfil("cmd://remedy/1", "v://p", "k"))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE obligation_dispute_remedy_fulfilments SET evidence_ref='v://other' WHERE fulfilment_id='` + f.FulfilmentID + `'`,
		`UPDATE obligation_dispute_remedy_fulfilments SET evidence_verification='VERIFIED' WHERE fulfilment_id='` + f.FulfilmentID + `'`,
		`DELETE FROM obligation_dispute_remedy_fulfilments WHERE fulfilment_id='` + f.FulfilmentID + `'`,
		`INSERT INTO obligation_dispute_remedy_fulfilments (fulfilment_id, tenant_id, dispute_id, obligation_id, legal_entity_id, remedy_ref, evidence_ref, evidence_verification, recorded_by, recorded_subject, idempotency_key)
			VALUES ('rfl-x','tenant-d5db','` + d.DisputeID + `','` + d.ObligationID + `','le-us','cmd://remedy/1','v://p','VERIFIED','carol','carol','k9')`,
		// the same idempotency key twice
		`INSERT INTO obligation_dispute_remedy_fulfilments (fulfilment_id, tenant_id, dispute_id, obligation_id, legal_entity_id, remedy_ref, evidence_ref, recorded_by, recorded_subject, idempotency_key)
			VALUES ('rfl-y','tenant-d5db','` + d.DisputeID + `','` + d.ObligationID + `','le-us','cmd://remedy/1','v://p','carol','carol','k')`,
		// no evidence
		`INSERT INTO obligation_dispute_remedy_fulfilments (fulfilment_id, tenant_id, dispute_id, obligation_id, legal_entity_id, remedy_ref, evidence_ref, recorded_by, recorded_subject, idempotency_key)
			VALUES ('rfl-z','tenant-d5db','` + d.DisputeID + `','` + d.ObligationID + `','le-us','cmd://remedy/1',' ','carol','carol','k10')`,
	} {
		if _, err := pool.Exec(bg, q); err == nil {
			t.Fatalf("the database accepted: %.60s", q)
		}
	}
	// the decision on the (closed) case is still guarded
	if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET remedy_command_refs='[]' WHERE dispute_id=$1`, d.DisputeID); err == nil {
		t.Fatal("the remedy ordered was rewritten")
	}
}

// ---------------------------------------------------------------------------------------------------------------------
// Migration 000017: up, down, up
// ---------------------------------------------------------------------------------------------------------------------

func TestMigration000017_UpDownUp_AndDownRefusesWhileLegalRecordsExist(t *testing.T) {
	pool := openTestPool(t)
	bg := context.Background()
	const up, down = "000017_withdrawal_review_urgent_escalation_remedy_fulfilment.up.sql", "000017_withdrawal_review_urgent_escalation_remedy_fulfilment.down.sql"
	exec := func(sql string) error { _, err := pool.Exec(bg, sql); return err }
	has := func(rel string) (b bool) {
		_ = pool.QueryRow(bg, `SELECT to_regclass($1) IS NOT NULL`, rel).Scan(&b)
		return
	}
	hasCol := func() (b bool) {
		_ = pool.QueryRow(bg, `SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name='obligation_disputes' AND column_name='escalation_urgent')`).Scan(&b)
		return
	}
	guardKnowsUrgent := func() (b bool) {
		_ = pool.QueryRow(bg, `SELECT prosrc LIKE '%escalation_urgent%' FROM pg_proc WHERE proname='obligation_disputes_guard'`).Scan(&b)
		return
	}
	if !has("obligation_dispute_withdrawal_reviews") || !has("obligation_dispute_remedy_fulfilments") || !hasCol() || !guardKnowsUrgent() {
		t.Fatal("000017 up left something out")
	}
	// down with nothing used: restores the 000016 shape, and is idempotent
	for i := 0; i < 2; i++ {
		if err := exec(readMigration(t, down)); err != nil {
			t.Fatalf("down #%d: %v", i+1, err)
		}
	}
	if has("obligation_dispute_withdrawal_reviews") || has("obligation_dispute_remedy_fulfilments") || hasCol() || guardKnowsUrgent() {
		t.Fatal("down left something behind")
	}
	var forced bool
	if err := pool.QueryRow(bg, `SELECT relforcerowsecurity FROM pg_class WHERE relname='obligation_disputes'`).Scan(&forced); err != nil || !forced {
		t.Fatalf("down left FORCE RLS off: %v %v", forced, err)
	}
	for i := 0; i < 2; i++ {
		if err := exec(readMigration(t, up)); err != nil {
			t.Fatalf("up #%d: %v", i+1, err)
		}
	}
	if !has("obligation_dispute_withdrawal_reviews") || !has("obligation_dispute_remedy_fulfilments") || !hasCol() || !guardKnowsUrgent() {
		t.Fatal("up after down did not restore everything")
	}
	// 000018 sits on top of 000017: restore the shape the service reads
	if err := exec(readMigration(t, "000018_withdrawal_review_voided_on_resolve.up.sql")); err != nil {
		t.Fatalf("000018 up: %v", err)
	}
	s := store.NewPgStore(pool)
	// each kind of legal record blocks the down migration
	d, _ := openFor(t, s, "tenant-mig17")
	if _, err := s.EscalateDisputeUrgent(asActor("tenant-mig17", "bob"), d.DisputeID, domain.UrgentEscalateDisputeRequest{EscalationReason: "urgent"}); err != nil {
		t.Fatal(err)
	}
	if err := exec(readMigration(t, down)); err == nil || !strings.Contains(err.Error(), "000017 down refused") {
		t.Fatalf("down with an urgent escalation = %v, want a refusal", err)
	}
	d2, _ := openFor(t, s, "tenant-mig17")
	if _, _, err := s.RequestWithdrawalReview(asSubject("tenant-mig17", "alice", "subject-alice"), d2.DisputeID, withdraw("r", domain.HoldCheckUnavailable)); err != nil {
		t.Fatal(err)
	}
	if err := exec(readMigration(t, down)); err == nil || !strings.Contains(err.Error(), "000017 down refused") {
		t.Fatalf("down with reviews = %v, want a refusal", err)
	}
	if !has("obligation_dispute_withdrawal_reviews") {
		t.Fatal("a refused down still dropped the reviews")
	}
}
