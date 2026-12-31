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

// Round 2 decision Q6 (migration 000018): resolving a case voids its pending withdrawal review, in the same transaction.

const q6Version = "000018_withdrawal_review_voided_on_resolve"

func q6Review(t *testing.T, pool *pgxpool.Pool, reviewID string) (status string, reason, outcome, by, corr *string, voidedAt bool, ver int) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT status, void_reason_code, void_outcome_code, voided_by, void_correlation_id, voided_at IS NOT NULL, row_version
		FROM obligation_dispute_withdrawal_reviews WHERE review_id=$1`, reviewID).Scan(&status, &reason, &outcome, &by, &corr, &voidedAt, &ver); err != nil {
		t.Fatal(err)
	}
	return
}

// q6Pending raises a case as alice, queues a withdrawal review, and puts the case in review (bob) so it can be resolved.
func q6Pending(t *testing.T, s *store.PgStore, tenant string) (*domain.Dispute, *domain.WithdrawalReview) {
	t.Helper()
	d, _ := openFor(t, s, tenant)
	rv, _, err := s.RequestWithdrawalReview(asSubject(tenant, "alice", "subject-alice"), d.DisputeID, withdraw("settled", domain.HoldCheckUnavailable))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartDisputeReview(asActor(tenant, "bob"), d.DisputeID, domain.StartDisputeReviewRequest{}); err != nil {
		t.Fatal(err)
	}
	return d, rv
}

func TestQ6_ResolveVoidsThePendingWithdrawalReview_WithReasonAuditAndEvent(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	d, rv := q6Pending(t, s, "tenant-q6a")
	bob := asActor("tenant-q6a", "bob")
	res, err := s.ResolveDispute(bob, d.DisputeID, resolveWith(domain.OutcomeRejected))
	if err != nil || res.Status != domain.DisputeResolved {
		t.Fatalf("resolve: %v", err)
	}
	st, reason, outcome, by, corr, at, ver := q6Review(t, pool, rv.ReviewID)
	if st != "VOIDED" || reason == nil || *reason != domain.VoidReasonDisputeResolvedBeforeReview || outcome == nil || *outcome != string(domain.OutcomeRejected) ||
		by == nil || *by != "bob" || corr == nil || *corr != "corr-1" || !at || ver != 2 {
		t.Fatalf("review: %s reason=%v outcome=%v by=%v corr=%v at=%v v%d", st, reason, outcome, by, corr, at, ver)
	}
	// history (audit) row, naming the review and the reason code
	if n := scalarInt(t, pool, `SELECT count(*) FROM obligation_dispute_events WHERE dispute_id=$1 AND note LIKE '%'||$2||'%' AND note LIKE '%DISPUTE_RESOLVED_BEFORE_REVIEW%'`, d.DisputeID, rv.ReviewID); n != 1 {
		t.Fatalf("audit rows = %d, want 1", n)
	}
	// outbox event with the resolve command's correlation id, A10 context and the review as payload
	if n := eventCount(t, pool, store.EventDisputeWithdrawalReviewVoided, d.DisputeID); n != 1 {
		t.Fatalf("voided events = %d, want 1", n)
	}
	var corrID, payload string
	if err := pool.QueryRow(context.Background(), `SELECT correlation_id, payload::text FROM outbox_events WHERE event_type=$1 AND payload::text LIKE '%'||$2||'%'`,
		store.EventDisputeWithdrawalReviewVoided, d.DisputeID).Scan(&corrID, &payload); err != nil {
		t.Fatal(err)
	}
	if corrID != "corr-1" || !strings.Contains(payload, "obligation-dispute.withdrawal-review-voided") || !strings.Contains(payload, "aggregaterowversion") ||
		!strings.Contains(payload, "jurisdictionstate") || !strings.Contains(payload, "DISPUTE_RESOLVED_BEFORE_REVIEW") {
		t.Fatalf("event: corr=%q payload=%s", corrID, payload)
	}
	// the case detail shows the voided review
	got, err := s.GetDispute(tenantCtx("tenant-q6a"), d.DisputeID)
	if err != nil || len(got.WithdrawalReviews) != 1 || got.WithdrawalReviews[0].Status != domain.WithdrawalReviewVoided || got.WithdrawalReviews[0].WithdrawalCompleted {
		t.Fatalf("detail: %v %+v", err, got.WithdrawalReviews)
	}
}

func TestQ6_DecidingAVoidedReviewIs409_NeverSucceeds(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	d, rv := q6Pending(t, s, "tenant-q6b")
	if _, err := s.ResolveDispute(asActor("tenant-q6b", "bob"), d.DisputeID, resolveWith(domain.OutcomeRejected)); err != nil {
		t.Fatal(err)
	}
	carol := asActor("tenant-q6b", "carol")
	note := domain.DecideWithdrawalReviewRequest{Note: "n", HoldCheck: domain.HoldCheckNotHeld}
	if _, _, err := s.ApproveWithdrawalReview(carol, d.DisputeID, rv.ReviewID, note); !errors.Is(err, domain.ErrWithdrawalReviewVoided) {
		t.Fatalf("approve after void = %v", err)
	}
	if _, _, err := s.DeclineWithdrawalReview(carol, d.DisputeID, rv.ReviewID, note); !errors.Is(err, domain.ErrWithdrawalReviewVoided) {
		t.Fatalf("decline after void = %v", err)
	}
	if st, _, _, _, _, _, _ := q6Review(t, pool, rv.ReviewID); st != "VOIDED" {
		t.Fatalf("status after refused decisions = %s", st)
	}
	got, _ := s.GetDispute(tenantCtx("tenant-q6b"), d.DisputeID)
	if got.Status != domain.DisputeResolved || got.WithdrawalLegalHoldCheck != "" {
		t.Fatalf("case changed: %s %q", got.Status, got.WithdrawalLegalHoldCheck)
	}
	// the database itself refuses to decide or edit a voided review
	if _, err := pool.Exec(context.Background(), `UPDATE obligation_dispute_withdrawal_reviews SET status='PENDING' WHERE review_id=$1`, rv.ReviewID); err == nil {
		t.Fatal("a voided review went back to PENDING")
	}
	if _, err := pool.Exec(context.Background(), `DELETE FROM obligation_dispute_withdrawal_reviews WHERE review_id=$1`, rv.ReviewID); err == nil {
		t.Fatal("a voided review was deleted")
	}
}

func TestQ6_AlreadyDecidedReviewIsUntouched(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	d, _ := openFor(t, s, "tenant-q6c")
	alice, bob := asSubject("tenant-q6c", "alice", "subject-alice"), asActor("tenant-q6c", "bob")
	rv, _, err := s.RequestWithdrawalReview(alice, d.DisputeID, withdraw("settled", domain.HoldCheckUnavailable))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.DeclineWithdrawalReview(bob, d.DisputeID, rv.ReviewID, domain.DecideWithdrawalReviewRequest{Note: "not yet", HoldCheck: domain.HoldCheckUnavailable}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartDisputeReview(bob, d.DisputeID, domain.StartDisputeReviewRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResolveDispute(bob, d.DisputeID, resolveWith(domain.OutcomeRejected)); err != nil {
		t.Fatal(err)
	}
	st, reason, _, _, _, at, ver := q6Review(t, pool, rv.ReviewID)
	if st != "DECLINED" || reason != nil || at || ver != 2 {
		t.Fatalf("decided review changed: %s %v %v v%d", st, reason, at, ver)
	}
	if n := eventCount(t, pool, store.EventDisputeWithdrawalReviewVoided, d.DisputeID); n != 0 {
		t.Fatalf("voided events = %d, want 0", n)
	}
	// deciding it again is still "already decided", not "voided"
	if _, _, err := s.DeclineWithdrawalReview(asActor("tenant-q6c", "carol"), d.DisputeID, rv.ReviewID, domain.DecideWithdrawalReviewRequest{Note: "x", HoldCheck: domain.HoldCheckUnavailable}); errors.Is(err, domain.ErrWithdrawalReviewVoided) {
		t.Fatalf("a declined review reads as voided: %v", err)
	}
}

func TestQ6_ResolveWithNoPendingReviewWorksAsBefore(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	d, _ := openFor(t, s, "tenant-q6d")
	bob := asActor("tenant-q6d", "bob")
	if _, err := s.StartDisputeReview(bob, d.DisputeID, domain.StartDisputeReviewRequest{}); err != nil {
		t.Fatal(err)
	}
	if res, err := s.ResolveDispute(bob, d.DisputeID, resolveWith(domain.OutcomeRejected)); err != nil || res.Status != domain.DisputeResolved {
		t.Fatalf("resolve: %v", err)
	}
	if n := scalarInt(t, pool, `SELECT count(*) FROM obligation_dispute_withdrawal_reviews WHERE dispute_id=$1`, d.DisputeID); n != 0 {
		t.Fatalf("reviews = %d", n)
	}
	if n := eventCount(t, pool, store.EventDisputeWithdrawalReviewVoided, d.DisputeID); n != 0 {
		t.Fatalf("voided events = %d, want 0", n)
	}
	if n := scalarInt(t, pool, `SELECT count(*) FROM obligation_dispute_events WHERE dispute_id=$1 AND note LIKE '%voided%'`, d.DisputeID); n != 0 {
		t.Fatalf("void audit rows = %d, want 0", n)
	}
}

// Another tenant's pending review is never voided by this tenant's resolve, and cannot be decided across tenants.
func TestQ6_TenantIsolation(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	dA, rvA := q6Pending(t, s, "tenant-q6e-a")
	_, rvB := q6Pending(t, s, "tenant-q6e-b")
	if _, err := s.ResolveDispute(asActor("tenant-q6e-a", "bob"), dA.DisputeID, resolveWith(domain.OutcomeRejected)); err != nil {
		t.Fatal(err)
	}
	if st, _, _, _, _, _, _ := q6Review(t, pool, rvA.ReviewID); st != "VOIDED" {
		t.Fatalf("tenant A review = %s", st)
	}
	if st, _, _, _, _, _, _ := q6Review(t, pool, rvB.ReviewID); st != "PENDING" {
		t.Fatalf("tenant B review = %s, want PENDING", st)
	}
	// tenant B cannot see or decide tenant A's voided review
	if _, _, err := s.DeclineWithdrawalReview(asActor("tenant-q6e-b", "carol"), dA.DisputeID, rvA.ReviewID, domain.DecideWithdrawalReviewRequest{Note: "n", HoldCheck: domain.HoldCheckNotHeld}); err == nil || errors.Is(err, domain.ErrWithdrawalReviewVoided) {
		t.Fatalf("cross-tenant decide = %v, want a not-found style refusal", err)
	}
}

func TestMigration000018_UpDownUp_AndDownRefusesWhileVoidedReviewsExist(t *testing.T) {
	pool := openTestPool(t)
	bg := context.Background()
	const up, down = q6Version + ".up.sql", q6Version + ".down.sql"
	exec := func(sql string) error { _, err := pool.Exec(bg, sql); return err }
	hasCol := func() (b bool) {
		_ = pool.QueryRow(bg, `SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name='obligation_dispute_withdrawal_reviews' AND column_name='voided_at')`).Scan(&b)
		return
	}
	guardKnowsVoid := func() (b bool) {
		_ = pool.QueryRow(bg, `SELECT prosrc LIKE '%VOIDED%' FROM pg_proc WHERE proname='obligation_dispute_withdrawal_reviews_guard'`).Scan(&b)
		return
	}
	if !hasCol() || !guardKnowsVoid() {
		t.Fatal("000018 up left something out")
	}
	for i := 0; i < 2; i++ { // down is idempotent
		if err := exec(readMigration(t, down)); err != nil {
			t.Fatalf("down #%d: %v", i+1, err)
		}
	}
	if hasCol() || guardKnowsVoid() {
		t.Fatal("down left something behind")
	}
	var forced bool
	if err := pool.QueryRow(bg, `SELECT relforcerowsecurity FROM pg_class WHERE relname='obligation_dispute_withdrawal_reviews'`).Scan(&forced); err != nil || !forced {
		t.Fatalf("down left FORCE RLS off: %v %v", forced, err)
	}
	for i := 0; i < 2; i++ { // and so is up
		if err := exec(readMigration(t, up)); err != nil {
			t.Fatalf("up #%d: %v", i+1, err)
		}
	}
	if !hasCol() || !guardKnowsVoid() {
		t.Fatal("up after down did not restore everything")
	}
	// the 000017 behaviour survives the round trip: a review still queues and is decided
	s := store.NewPgStore(pool)
	d, rv := q6Pending(t, s, "tenant-mig18")
	if _, err := s.ResolveDispute(asActor("tenant-mig18", "bob"), d.DisputeID, resolveWith(domain.OutcomeRejected)); err != nil {
		t.Fatal(err)
	}
	if st, _, _, _, _, _, _ := q6Review(t, pool, rv.ReviewID); st != "VOIDED" {
		t.Fatalf("status = %s", st)
	}
	// a voided review is a legal record: down refuses and drops nothing
	if err := exec(readMigration(t, down)); err == nil || !strings.Contains(err.Error(), "000018 down refused") {
		t.Fatalf("down with a voided review = %v, want a refusal", err)
	}
	if !hasCol() {
		t.Fatal("a refused down still dropped the columns")
	}
}
