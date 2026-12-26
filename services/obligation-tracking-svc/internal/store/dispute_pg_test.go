package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"zoiko.io/obligation-tracking-svc/internal/domain"
	"zoiko.io/obligation-tracking-svc/internal/store"
)

func raiseReq() domain.RaiseDisputeRequest {
	return domain.RaiseDisputeRequest{Reason: "delivery was accepted on 2026-03-02", CounterpartyPosition: "supplier says it was late",
		EvidenceRefs: []string{"vault://acceptance-note-1", "vault://email-2"}}
}

func resolveReq(reason string) domain.ResolveDisputeRequest {
	return domain.ResolveDisputeRequest{Resolution: reason, OutcomeCode: domain.OutcomeRejected, PolicyVersion: "dp-1", EvidenceRefs: []string{"v://1"},
		DecisionDate: "2026-12-01", EffectiveDate: "2026-12-15"}
}

func TestDispute_FullPath_MakerChecker_History_AndEvents(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	o := activeObligation(t, s, ctx, "tenant-a", "le-us", "2027-06-01", "HIGH", domain.ScheduleBasis{})
	alice, bob := asActor("tenant-a", "alice"), asActor("tenant-a", "bob")

	if _, err := s.RaiseDispute(alice, o.ObligationID, domain.RaiseDisputeRequest{Reason: "r"}); !errors.Is(err, domain.ErrEvidenceRequired) {
		t.Fatalf("raise without evidence = %v, want ErrEvidenceRequired", err)
	}
	d, err := s.RaiseDispute(alice, o.ObligationID, raiseReq())
	if err != nil {
		t.Fatalf("raise: %v", err)
	}
	if d.Status != domain.DisputeOpen || d.RaisedBy != "alice" || d.RowVersion != 1 || len(d.EvidenceRefs) != 2 {
		t.Fatalf("raised = %+v", d)
	}
	if n, _ := s.CountEvidence(ctx, o.ObligationID, domain.EvidenceDispute); n != 2 {
		t.Fatalf("DISPUTE evidence rows = %d, want 2", n)
	}
	if _, err := s.RaiseDispute(bob, o.ObligationID, raiseReq()); !errors.Is(err, domain.ErrDisputeOpen) {
		t.Fatalf("second open dispute = %v, want ErrDisputeOpen", err)
	}
	if got, _ := s.GetObligation(ctx, o.ObligationID); got.Status != domain.ObligationStatusActive {
		t.Fatalf("obligation status = %s, a dispute must not change it", got.Status)
	}

	// maker-checker
	if _, err := s.StartDisputeReview(alice, d.DisputeID, domain.StartDisputeReviewRequest{}); !errors.Is(err, domain.ErrDisputeSegregationOfDuties) {
		t.Fatalf("raiser starting review = %v, want segregation of duties", err)
	}
	if _, err := s.ResolveDispute(bob, d.DisputeID, resolveReq("x")); !errors.Is(err, domain.ErrDisputeWrongStatus) {
		t.Fatalf("resolve from OPEN = %v, want wrong status", err)
	}
	if d, err = s.StartDisputeReview(bob, d.DisputeID, domain.StartDisputeReviewRequest{Note: "taking it"}); err != nil || d.Status != domain.DisputeInReview || d.RowVersion != 2 {
		t.Fatalf("start review = %+v, %v", d, err)
	}
	if _, err := s.ResolveDispute(alice, d.DisputeID, resolveReq("mine")); !errors.Is(err, domain.ErrDisputeSegregationOfDuties) {
		t.Fatalf("raiser resolving = %v, want segregation of duties", err)
	}
	if _, err := s.ResolveDispute(bob, d.DisputeID, domain.ResolveDisputeRequest{Resolution: "upheld", OutcomeCode: domain.OutcomeRejected, PolicyVersion: "dp-1", DecisionDate: "2026-12-01", EffectiveDate: "2026-12-15"}); !errors.Is(err, domain.ErrEvidenceRequired) {
		t.Fatalf("resolve without evidence = %v, want ErrEvidenceRequired", err)
	}
	if d, err = s.ResolveDispute(bob, d.DisputeID, domain.ResolveDisputeRequest{Resolution: "acceptance note confirms on-time delivery", OutcomeCode: domain.OutcomeUpheld, PolicyVersion: "dp-1", EvidenceRefs: []string{"v://decision-9"},
		DecisionDate: "2026-12-01", EffectiveDate: "2026-12-15", RemedyCommandRefs: []string{"cmd://remedy/9"}}); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if d.Status != domain.DisputeResolved || d.ResolvedBy == nil || *d.ResolvedBy != "bob" {
		t.Fatalf("resolved = %+v", d)
	}
	if _, err := s.WithdrawDispute(alice, d.DisputeID, domain.WithdrawDisputeRequest{WithdrawalReason: "late"}); !errors.Is(err, domain.ErrDisputeWrongStatus) {
		t.Fatalf("withdraw closed = %v, want wrong status", err)
	}

	detail, err := s.GetDispute(ctx, d.DisputeID)
	if err != nil || len(detail.History) != 3 {
		t.Fatalf("history = %+v, %v; want 3 rows", detail, err)
	}
	if h := detail.History; h[0].ToStatus != "OPEN" || h[1].ToStatus != "IN_REVIEW" || h[2].ToStatus != "RESOLVED" || h[2].ActorID != "bob" || h[2].CorrelationID != "corr-1" {
		t.Fatalf("history = %+v", h)
	}
	if got := outboxTypes(t, pool, o.ObligationID); !contains(got, "obligation.dispute_raised", "obligation.dispute_review_started", "obligation.dispute_resolved") {
		t.Fatalf("outbox types = %v", got)
	}
	// closed: the database refuses a change, the history refuses any edit or delete, rows are never deleted
	bg := context.Background()
	if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET resolution='other' WHERE dispute_id=$1`, d.DisputeID); err == nil {
		t.Fatal("a closed dispute was updatable")
	}
	if _, err := pool.Exec(bg, `DELETE FROM obligation_disputes WHERE dispute_id=$1`, d.DisputeID); err == nil {
		t.Fatal("a dispute was deletable")
	}
	if _, err := pool.Exec(bg, `UPDATE obligation_dispute_events SET note='x' WHERE dispute_id=$1`, d.DisputeID); err == nil {
		t.Fatal("dispute history was updatable")
	}
	if _, err := pool.Exec(bg, `DELETE FROM obligation_dispute_events WHERE dispute_id=$1`, d.DisputeID); err == nil {
		t.Fatal("dispute history was deletable")
	}
	// the maker-checker rule also holds in the database
	d2, err := s.RaiseDispute(alice, o.ObligationID, raiseReq())
	if err != nil {
		t.Fatalf("raise again after close: %v", err)
	}
	if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET status='RESOLVED', resolved_by='alice', resolution='self' WHERE dispute_id=$1`, d2.DisputeID); err == nil {
		t.Fatal("database allowed the raiser to resolve their own dispute")
	}
	// another tenant sees nothing
	if _, err := s.GetDispute(tenantCtx("tenant-b"), d.DisputeID); !errors.Is(err, domain.ErrDisputeNotFound) {
		t.Fatalf("tenant-b read tenant-a dispute: %v", err)
	}
	if _, err := s.ListDisputes(tenantCtx("tenant-b"), o.ObligationID); !errors.Is(err, domain.ErrObligationNotFound) {
		t.Fatalf("tenant-b list: %v", err)
	}
}

func contains(got []string, want ...string) bool {
	for _, w := range want {
		found := false
		for _, g := range got {
			found = found || g == w
		}
		if !found {
			return false
		}
	}
	return true
}

func TestDispute_OpenCaseDoesNotHideOverdueOrStopTheSweep_ButDeniesBreachUntilClosed(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	disputed := activeObligation(t, s, ctx, "tenant-a", "le-us", "2026-12-01", "CRITICAL", domain.ScheduleBasis{})
	free := activeObligation(t, s, ctx, "tenant-a", "le-us", "2026-12-02", "CRITICAL", domain.ScheduleBasis{})
	alice, bob := asActor("tenant-a", "alice"), asActor("tenant-a", "bob")

	d, err := s.RaiseDispute(alice, disputed.ObligationID, raiseReq())
	if err != nil {
		t.Fatalf("raise: %v", err)
	}
	if _, err := s.RecordBreach(alice, disputed.ObligationID, &domain.RecordBreachRequest{BreachNote: "late"}); !errors.Is(err, domain.ErrDisputeOpen) {
		t.Fatalf("breach while disputed = %v, want ErrDisputeOpen", err)
	}
	// Overdue health is automatic: both stay listed, the disputed one carries the badge.
	crit, _ := s.GetOverdueCritical(ctx, "", now)
	if len(crit) != 2 {
		t.Fatalf("overdue critical = %d rows, want 2 (an open case never hides overdue)", len(crit))
	}
	for _, o := range crit {
		if (o.ObligationID == disputed.ObligationID) != (o.DisputeOverlay != nil) {
			t.Fatalf("overlay badge wrong on %s: %+v", o.ObligationID, o.DisputeOverlay)
		}
	}
	ds, _ := s.GetDueSchedule(ctx, "", 30, now)
	if len(ds.Overdue) != 2 || ds.HeldByDispute != 1 {
		t.Fatalf("schedule overdue=%d disputed=%d, want 2 and 1", len(ds.Overdue), ds.HeldByDispute)
	}
	if n, err := s.MarkDueSweep(context.Background(), now, 100); err != nil || n != 2 {
		t.Fatalf("sweep announced %d (%v), want 2: no automatic pause for a case", n, err)
	}
	got, _ := s.GetObligation(ctx, disputed.ObligationID)
	if got.Status != domain.ObligationStatusDue || got.EffectiveStatus != "DISPUTED" {
		t.Fatalf("status=%s effective=%s, want DUE underneath and DISPUTED overlaid", got.Status, got.EffectiveStatus)
	}
	_ = free

	// escalation keeps the case open; withdrawal is the raiser's alone
	if _, err = s.StartDisputeReview(bob, d.DisputeID, domain.StartDisputeReviewRequest{}); err != nil {
		t.Fatalf("start review: %v", err)
	}
	if d, err = s.EscalateDispute(bob, d.DisputeID, domain.EscalateDisputeRequest{EscalationReason: "needs the general counsel"}); err != nil || d.Status != domain.DisputeEscalated {
		t.Fatalf("escalate = %+v, %v", d, err)
	}
	if _, err := s.RecordBreach(alice, disputed.ObligationID, &domain.RecordBreachRequest{}); !errors.Is(err, domain.ErrDisputeOpen) {
		t.Fatalf("breach while escalated = %v, want ErrDisputeOpen", err)
	}
	if _, err := s.WithdrawDispute(bob, d.DisputeID, domain.WithdrawDisputeRequest{WithdrawalReason: "x"}); !errors.Is(err, domain.ErrDisputeWithdrawOnlyRaiser) {
		t.Fatalf("withdraw by other = %v, want raiser only", err)
	}
	if d, err = s.WithdrawDispute(alice, d.DisputeID, domain.WithdrawDisputeRequest{WithdrawalReason: "settled out of band", LegalHoldCheck: domain.HoldCheckNotHeld}); err != nil || d.Status != domain.DisputeWithdrawn {
		t.Fatalf("withdraw = %+v, %v", d, err)
	}
	// closed: a breach may now be recorded; withdrawal never erased or cancelled anything
	if _, err := s.RecordBreach(alice, disputed.ObligationID, &domain.RecordBreachRequest{BreachNote: "late"}); err != nil {
		t.Fatalf("breach after withdrawal: %v", err)
	}
}

func TestDispute_ExpectedVersion(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	o := activeObligation(t, s, tenantCtx("tenant-a"), "tenant-a", "le-us", "2027-06-01", "LOW", domain.ScheduleBasis{})
	alice, bob := asActor("tenant-a", "alice"), asActor("tenant-a", "bob")
	d, err := s.RaiseDispute(alice, o.ObligationID, raiseReq())
	if err != nil {
		t.Fatalf("raise: %v", err)
	}
	var vc domain.VersionConflict
	if _, err := s.StartDisputeReview(store.WithExpectedDisputeVersion(bob, 7), d.DisputeID, domain.StartDisputeReviewRequest{}); !errors.As(err, &vc) || vc.Current != 1 {
		t.Fatalf("stale version = %v, want conflict with current 1", err)
	}
	if got, _ := s.GetDispute(bob, d.DisputeID); got.Status != domain.DisputeOpen {
		t.Fatalf("a refused stale write changed the dispute: %s", got.Status)
	}
	if d, err = s.StartDisputeReview(store.WithExpectedDisputeVersion(bob, 1), d.DisputeID, domain.StartDisputeReviewRequest{}); err != nil || d.RowVersion != 2 {
		t.Fatalf("matching version = %+v, %v", d, err)
	}
	// the obligation's own expected version still guards raising (withdrawing moved it, so read it after)
	if _, err := s.WithdrawDispute(alice, d.DisputeID, domain.WithdrawDisputeRequest{WithdrawalReason: "r", LegalHoldCheck: domain.HoldCheckNotHeld}); err != nil {
		t.Fatalf("withdraw: %v", err)
	}
	cur, _ := s.GetObligation(bob, o.ObligationID)
	if _, err := s.RaiseDispute(store.WithExpectedVersion(alice, cur.RowVersion+5), o.ObligationID, raiseReq()); !errors.As(err, &vc) {
		t.Fatalf("raise with stale obligation version = %v, want conflict", err)
	}
	if _, err := s.RaiseDispute(store.WithExpectedVersion(alice, cur.RowVersion), o.ObligationID, raiseReq()); err != nil {
		t.Fatalf("raise with current obligation version: %v", err)
	}
}
