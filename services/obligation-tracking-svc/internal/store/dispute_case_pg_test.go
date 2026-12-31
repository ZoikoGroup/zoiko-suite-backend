package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/obligation-tracking-svc/internal/domain"
	"zoiko.io/obligation-tracking-svc/internal/middleware"
	"zoiko.io/obligation-tracking-svc/internal/store"
)

// Tests of the CTO directive Q1-Q4 dispute case behaviour (migration 000008). They need TEST_DATABASE_URL naming a
// throwaway database, like the rest of this package's Postgres tests.

// asSubject is a call by actor, delegated for subject (X-On-Behalf-Of).
func asSubject(tenantID, actor, subject string) context.Context {
	return store.WithAudit(middleware.WithTenant(context.Background(), tenantID), store.Audit{ActorID: actor, SubjectID: subject, CorrelationID: "corr-1"})
}

// resolveWith is a complete decision under the Q8 rules for the given merits outcome.
func resolveWith(outcome domain.OutcomeCode) domain.ResolveDisputeRequest {
	r := domain.ResolveDisputeRequest{Resolution: "decided on the evidence", OutcomeCode: outcome, PolicyVersion: "dp-2026.1", EvidenceRefs: []string{"v://decision-1"},
		DecisionDate: "2026-12-01", EffectiveDate: "2026-12-15"}
	if outcome == domain.OutcomePartiallyUpheld {
		r.ScopeItems = []domain.ScopeItem{{Issue: "late-delivery penalty", Reason: "acceptance note proves delivery on time"}}
	}
	if outcome != domain.OutcomeRejected {
		r.RemedyCommandRefs = []string{"cmd://remedy/1"}
	}
	return r
}

func openCase(t *testing.T, s *store.PgStore, alice context.Context, obligationID string) *domain.Dispute {
	t.Helper()
	d, err := s.RaiseDispute(alice, obligationID, raiseReq())
	if err != nil {
		t.Fatalf("raise: %v", err)
	}
	return d
}

func TestCase_RaiseRecordsRevisionScopeOriginatorAndOverlay_UnderlyingStateUntouched(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	o := activeObligation(t, s, ctx, "tenant-a", "le-us", "2027-06-01", "HIGH", domain.ScheduleBasis{})
	alice := asSubject("tenant-a", "alice", "subject-alice")

	d := openCase(t, s, alice, o.ObligationID)
	if d.ObligationRevision == nil || *d.ObligationRevision != o.RowVersion {
		t.Fatalf("obligation_revision = %v, want the revision raised against (%d)", d.ObligationRevision, o.RowVersion)
	}
	if d.DisputedScope != domain.ScopeObligation || d.CaseState != "OPEN" || d.OriginatorSubject == nil || *d.OriginatorSubject != "subject-alice" || d.LegacyOrigin {
		t.Fatalf("case = %+v", d)
	}
	if d.ObligationStatusAtRaise == nil || *d.ObligationStatusAtRaise != "ACTIVE" {
		t.Fatalf("status at raise = %v", d.ObligationStatusAtRaise)
	}
	got, _ := s.GetObligation(ctx, o.ObligationID)
	if got.Status != domain.ObligationStatusActive || got.EffectiveStatus != "DISPUTED" || got.DisputeOverlay == nil ||
		got.DisputeOverlay.CaseID != d.DisputeID || got.DisputeOverlay.CaseState != "OPEN" {
		t.Fatalf("obligation = status %s effective %s overlay %+v", got.Status, got.EffectiveStatus, got.DisputeOverlay)
	}
	if got.RowVersion <= o.RowVersion {
		t.Fatalf("obligation row_version %d did not move past %d", got.RowVersion, o.RowVersion)
	}
	// the overlay disappears with the case, never sticking as a terminal flag
	bob := asActor("tenant-a", "bob")
	if _, err := s.StartDisputeReview(bob, d.DisputeID, domain.StartDisputeReviewRequest{}); err != nil {
		t.Fatalf("review: %v", err)
	}
	if _, err := s.ResolveDispute(bob, d.DisputeID, resolveWith(domain.OutcomeRejected)); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	got, _ = s.GetObligation(ctx, o.ObligationID)
	if got.Status != domain.ObligationStatusActive || got.EffectiveStatus != "ACTIVE" || got.DisputeOverlay != nil {
		t.Fatalf("after resolution: status %s effective %s overlay %+v", got.Status, got.EffectiveStatus, got.DisputeOverlay)
	}
}

func TestCase_DuplicateRaiseRejected_AlsoThroughLegacyCommand_AndByTheDatabase(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	o := activeObligation(t, s, ctx, "tenant-a", "le-us", "2027-06-01", "HIGH", domain.ScheduleBasis{})
	alice, bob := asActor("tenant-a", "alice"), asActor("tenant-a", "bob")
	d := openCase(t, s, alice, o.ObligationID)
	if _, err := s.RaiseDispute(bob, o.ObligationID, raiseReq()); !errors.Is(err, domain.ErrDisputeOpen) {
		t.Fatalf("duplicate raise = %v, want ErrDisputeOpen", err)
	}
	if _, err := s.Dispute(bob, o.ObligationID, &domain.DisputeObligationRequest{DisputeReason: "again"}); !errors.Is(err, domain.ErrDisputeOpen) {
		t.Fatalf("legacy duplicate = %v, want ErrDisputeOpen", err)
	}
	if _, err := pool.Exec(context.Background(), `INSERT INTO obligation_disputes (dispute_id, tenant_id, obligation_id, legal_entity_id, status, reason, raised_by)
		VALUES ('dsp-raw','tenant-a',$1,'le-us','OPEN','x','carol')`, o.ObligationID); err == nil {
		t.Fatal("the database accepted a second open case")
	}
	if list, _ := s.ListDisputes(ctx, o.ObligationID); len(list) != 1 || list[0].DisputeID != d.DisputeID {
		t.Fatalf("cases = %+v, want exactly the first", list)
	}
}

func TestCase_LegacyMarkDisputedDelegatesToCanonicalPath(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	o := activeObligation(t, s, ctx, "tenant-a", "le-us", "2027-06-01", "HIGH", domain.ScheduleBasis{})
	got, err := s.Dispute(asActor("tenant-a", "disputer-1"), o.ObligationID, &domain.DisputeObligationRequest{DisputeReason: "we paid"})
	if err != nil {
		t.Fatalf("legacy dispute: %v", err)
	}
	if got.Status != domain.ObligationStatusActive || got.EffectiveStatus != "DISPUTED" || got.DisputeOverlay == nil ||
		got.DisputedBy == nil || *got.DisputedBy != "disputer-1" || got.DisputeReason == nil || *got.DisputeReason != "we paid" {
		t.Fatalf("legacy result = status %s effective %s overlay %+v", got.Status, got.EffectiveStatus, got.DisputeOverlay)
	}
	list, _ := s.ListDisputes(ctx, o.ObligationID)
	if len(list) != 1 || list[0].RaisedBy != "disputer-1" || list[0].Reason != "we paid" || list[0].ObligationRevision == nil {
		t.Fatalf("legacy command did not create a canonical case: %+v", list)
	}
	if got := outboxTypes(t, pool, o.ObligationID); !contains(got, "obligation.dispute_raised", "obligation.disputed") {
		t.Fatalf("events = %v, want both the canonical and the legacy event", got)
	}
	// it is a real case: the full lifecycle applies to it
	bob := asActor("tenant-a", "bob")
	if _, err := s.StartDisputeReview(bob, list[0].DisputeID, domain.StartDisputeReviewRequest{}); err != nil {
		t.Fatalf("review: %v", err)
	}
}

func TestCase_ResolutionNeedsOutcomePolicyEvidence_AndRecordsDecisionFacts(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	o := activeObligation(t, s, ctx, "tenant-a", "le-us", "2027-06-01", "HIGH", domain.ScheduleBasis{})
	alice, bob := asActor("tenant-a", "alice"), asActor("tenant-a", "bob")
	d := openCase(t, s, alice, o.ObligationID)
	if _, err := s.StartDisputeReview(bob, d.DisputeID, domain.StartDisputeReviewRequest{}); err != nil {
		t.Fatalf("review: %v", err)
	}
	for name, r := range map[string]domain.ResolveDisputeRequest{
		"no outcome":  {Resolution: "r", PolicyVersion: "p", EvidenceRefs: []string{"v"}, DecisionDate: "2026-12-01", EffectiveDate: "2026-12-15"},
		"bad outcome": {Resolution: "r", OutcomeCode: "MAYBE", PolicyVersion: "p", EvidenceRefs: []string{"v"}, DecisionDate: "2026-12-01", EffectiveDate: "2026-12-15"},
		"no policy":   {Resolution: "r", OutcomeCode: domain.OutcomeRejected, EvidenceRefs: []string{"v"}, DecisionDate: "2026-12-01", EffectiveDate: "2026-12-15"},
		"no reason":   {OutcomeCode: domain.OutcomeRejected, PolicyVersion: "p", EvidenceRefs: []string{"v"}, DecisionDate: "2026-12-01", EffectiveDate: "2026-12-15"},
		"no evidence": {Resolution: "r", OutcomeCode: domain.OutcomeRejected, PolicyVersion: "p", DecisionDate: "2026-12-01", EffectiveDate: "2026-12-15"},
	} {
		if name == "scope clash" || name == "settled fine" {
			continue
		}
		if _, err := s.ResolveDispute(bob, d.DisputeID, r); err == nil {
			t.Fatalf("%s: resolve succeeded", name)
		}
	}
	req := resolveWith(domain.OutcomeSettled)
	req.RemedyCommandRefs = []string{"cmd://waive/42"}
	got, err := s.ResolveDispute(asSubject("tenant-a", "bob", "subject-bob"), d.DisputeID, req)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got.OutcomeCode == nil || *got.OutcomeCode != domain.OutcomeSettled || got.PolicyVersion == nil || *got.PolicyVersion != "dp-2026.1" ||
		got.ResolutionScope == nil || *got.ResolutionScope != domain.ScopeObligation || got.ResolvedAt == nil || got.ResolvedBy == nil || *got.ResolvedBy != "bob" ||
		got.ResolvedSubject == nil || *got.ResolvedSubject != "subject-bob" || got.ReviewerID == nil || *got.ReviewerID != "bob" ||
		len(got.RemedyCommandRefs) != 1 || got.RemedyCommandRefs[0] != "cmd://waive/42" {
		t.Fatalf("resolved case = %+v", got)
	}
	// the database also refuses a RESOLVED case without the decision facts (non-legacy)
	d2 := openCase(t, s, alice, o.ObligationID)
	if _, err := pool.Exec(context.Background(), `UPDATE obligation_disputes SET status='RESOLVED', resolved_by='bob', resolution='x' WHERE dispute_id=$1`, d2.DisputeID); err == nil {
		t.Fatal("database accepted a resolution without outcome and policy version")
	}
}

func TestCase_ResolutionDoesNotApplyAnyRemedy_BreachFactAndDueDateUntouched(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	o := activeObligation(t, s, ctx, "tenant-a", "le-us", "2026-01-15", "HIGH", domain.ScheduleBasis{})
	alice, bob := asActor("tenant-a", "alice"), asActor("tenant-a", "bob")
	breached, err := s.RecordBreach(alice, o.ObligationID, &domain.RecordBreachRequest{BreachNote: "missed delivery"})
	if err != nil {
		t.Fatalf("breach: %v", err)
	}

	// Q3: a BREACHED occurrence can be challenged
	d, err := s.RaiseDispute(alice, o.ObligationID, domain.RaiseDisputeRequest{Reason: "delivery was on time", EvidenceRefs: []string{"v://pod-1"}})
	if err != nil {
		t.Fatalf("challenge a breach: %v", err)
	}
	if d.DisputedScope != domain.ScopeBreach || len(d.BreachSnapshot) == 0 || d.ObligationStatusAtRaise == nil || *d.ObligationStatusAtRaise != "BREACHED" {
		t.Fatalf("breach challenge = %+v", d)
	}
	if !strings.Contains(string(d.BreachSnapshot), "missed delivery") || !strings.Contains(string(d.BreachSnapshot), "2026-01-15") {
		t.Fatalf("breach snapshot lost the fact: %s", d.BreachSnapshot)
	}
	pending, _ := s.GetObligation(ctx, o.ObligationID)
	if pending.Status != domain.ObligationStatusBreached || pending.DisputeOverlay == nil || !pending.DisputeOverlay.BreachChallengePending ||
		pending.BreachedAt == nil || !pending.BreachedAt.Truncate(time.Microsecond).Equal(breached.BreachedAt.Truncate(time.Microsecond)) || pending.EffectiveStatus != "DISPUTED" {
		t.Fatalf("pending challenge: status %s effective %s overlay %+v", pending.Status, pending.EffectiveStatus, pending.DisputeOverlay)
	}

	if _, err := s.StartDisputeReview(bob, d.DisputeID, domain.StartDisputeReviewRequest{}); err != nil {
		t.Fatalf("review: %v", err)
	}
	req := resolveWith(domain.OutcomeUpheld) // the challenge is upheld
	req.RemedyCommandRefs = []string{"cmd://correct-breach/7"}
	if _, err := s.ResolveDispute(bob, d.DisputeID, req); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	after, _ := s.GetObligation(ctx, o.ObligationID)
	if after.Status != domain.ObligationStatusBreached || after.BreachedAt == nil || !after.BreachedAt.Truncate(time.Microsecond).Equal(breached.BreachedAt.Truncate(time.Microsecond)) ||
		after.BreachNote == nil || *after.BreachNote != "missed delivery" || after.DueDate != "2026-01-15" ||
		after.SatisfiedAt != nil || after.WaivedAt != nil || after.DisputeOverlay != nil {
		t.Fatalf("resolution changed the obligation: %+v", after)
	}
	if got := outboxTypes(t, pool, o.ObligationID); contains(got, "obligation.satisfied", "obligation.waived") {
		t.Fatalf("events %v include a remedy the resolution must not apply", got)
	}
}

func TestCase_ClosedObligationsRefuseAChallenge(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	alice := asActor("tenant-a", "alice")
	satisfied := activeObligation(t, s, ctx, "tenant-a", "le-us", "2027-06-01", "LOW", domain.ScheduleBasis{})
	if _, err := s.Complete(alice, satisfied.ObligationID, "alice"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	waived := activeObligation(t, s, ctx, "tenant-a", "le-us", "2027-06-01", "LOW", domain.ScheduleBasis{})
	if _, err := s.Waive(alice, waived.ObligationID, &domain.WaiveObligationRequest{WaiverAuthorityReference: "board-1"}); err != nil {
		t.Fatalf("waive: %v", err)
	}
	superseded := activeObligation(t, s, ctx, "tenant-a", "le-us", "2027-06-01", "LOW", domain.ScheduleBasis{})
	if _, err := s.Supersede(alice, superseded.ObligationID, "obl-next"); err != nil {
		t.Fatalf("supersede: %v", err)
	}
	for name, id := range map[string]string{"satisfied": satisfied.ObligationID, "waived": waived.ObligationID, "superseded": superseded.ObligationID} {
		if _, err := s.RaiseDispute(alice, id, raiseReq()); !errors.Is(err, domain.ErrDisputeTargetClosed) {
			t.Fatalf("%s: raise = %v, want ErrDisputeTargetClosed", name, err)
		}
		if _, err := s.Dispute(alice, id, &domain.DisputeObligationRequest{DisputeReason: "r"}); !errors.Is(err, domain.ErrDisputeTargetClosed) {
			t.Fatalf("%s: legacy dispute = %v, want ErrDisputeTargetClosed", name, err)
		}
	}
}

func TestCase_OrdinaryClosureDeniedWhileOpen_ButEvidenceAndWorkContinue(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	alice, bob := asActor("tenant-a", "alice"), asActor("tenant-a", "bob")
	// a due obligation, so MarkInProgress is available
	o := activeObligation(t, s, ctx, "tenant-a", "le-us", "2026-02-01", "HIGH", domain.ScheduleBasis{})
	if n, err := s.MarkDueSweep(context.Background(), time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), 100); err != nil || n != 1 {
		t.Fatalf("sweep: %d, %v", n, err)
	}
	d := openCase(t, s, alice, o.ObligationID)

	var blocks domain.DisputeBlocks
	if _, err := s.Complete(bob, o.ObligationID, "bob"); !errors.As(err, &blocks) || blocks.CaseID != d.DisputeID || !errors.Is(err, domain.ErrDisputeOpen) {
		t.Fatalf("complete while open = %v", err)
	}
	if _, err := s.Waive(bob, o.ObligationID, &domain.WaiveObligationRequest{WaiverAuthorityReference: "board-1"}); !errors.As(err, &blocks) {
		t.Fatalf("waive while open = %v", err)
	}
	if _, err := s.Supersede(bob, o.ObligationID, "obl-next"); !errors.As(err, &blocks) {
		t.Fatalf("supersede while open = %v", err)
	}
	if _, err := s.RecordBreach(bob, o.ObligationID, &domain.RecordBreachRequest{}); !errors.As(err, &blocks) {
		t.Fatalf("breach while open = %v", err)
	}
	// not blocked: evidence, work in progress, escalation, the legacy-visible reads
	if _, err := s.RecordEvidence(alice, o.ObligationID, domain.RecordEvidenceRequest{Kind: "NOTICE", Reference: "v://notice-1"}); err != nil {
		t.Fatalf("evidence while open: %v", err)
	}
	if _, err := s.MarkInProgress(alice, o.ObligationID, "alice"); err != nil {
		t.Fatalf("mark in progress while open: %v", err)
	}
	if _, err := s.StartDisputeReview(bob, d.DisputeID, domain.StartDisputeReviewRequest{}); err != nil {
		t.Fatalf("start review: %v", err)
	}
	if _, err := s.EscalateDispute(bob, d.DisputeID, domain.EscalateDisputeRequest{EscalationReason: "urgent"}); err != nil {
		t.Fatalf("escalate: %v", err)
	}
	// still denied while escalated; allowed once decided
	if _, err := s.Complete(bob, o.ObligationID, "bob"); !errors.As(err, &blocks) {
		t.Fatalf("complete while escalated = %v", err)
	}
	if _, err := s.ResolveDispute(bob, d.DisputeID, resolveWith(domain.OutcomeRejected)); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got, _ := s.GetObligation(ctx, o.ObligationID); got.Status != domain.ObligationStatusInProgress {
		t.Fatalf("resolution changed the status to %s", got.Status)
	}
	if done, err := s.Complete(bob, o.ObligationID, "bob"); err != nil || done.Status != domain.ObligationStatusSatisfied {
		t.Fatalf("complete after resolution = %+v, %v", done, err)
	}
}

func TestCase_SameScopeOnly_DueDateCaseDoesNotBlockComplete(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	alice, bob := asActor("tenant-a", "alice"), asActor("tenant-a", "bob")
	o := activeObligation(t, s, ctx, "tenant-a", "le-us", "2027-06-01", "LOW", domain.ScheduleBasis{})
	if _, err := s.RaiseDispute(alice, o.ObligationID, domain.RaiseDisputeRequest{DisputedScope: domain.ScopeDueDate, Reason: "wrong date", EvidenceRefs: []string{"v://c"}}); err != nil {
		t.Fatalf("raise: %v", err)
	}
	if _, err := s.Waive(bob, o.ObligationID, &domain.WaiveObligationRequest{WaiverAuthorityReference: "b"}); !errors.Is(err, domain.ErrDisputeOpen) {
		t.Fatalf("waive = %v, want blocked", err)
	}
	if done, err := s.Complete(bob, o.ObligationID, "bob"); err != nil || done.Status != domain.ObligationStatusSatisfied {
		t.Fatalf("complete on a due-date-only case = %+v, %v; the case does not dispute fulfilment", done, err)
	}
}

func TestCase_SameAndDelegatedPersonCannotReviewOrResolve(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	o := activeObligation(t, s, ctx, "tenant-a", "le-us", "2027-06-01", "LOW", domain.ScheduleBasis{})
	alice := asSubject("tenant-a", "alice", "person-7")
	d := openCase(t, s, alice, o.ObligationID)

	for name, c := range map[string]context.Context{
		"same principal":           asActor("tenant-a", "alice"),
		"same principal, any case": asActor("tenant-a", " ALICE "),
		"delegate for originator":  asSubject("tenant-a", "assistant-9", "person-7"),
		"originator by subject":    asActor("tenant-a", "person-7"),
	} {
		if _, err := s.StartDisputeReview(c, d.DisputeID, domain.StartDisputeReviewRequest{}); !errors.Is(err, domain.ErrDisputeSegregationOfDuties) {
			t.Fatalf("%s: review = %v, want segregation of duties", name, err)
		}
	}
	bob := asActor("tenant-a", "bob")
	if _, err := s.StartDisputeReview(bob, d.DisputeID, domain.StartDisputeReviewRequest{}); err != nil {
		t.Fatalf("independent review: %v", err)
	}
	if _, err := s.ResolveDispute(asSubject("tenant-a", "assistant-9", "person-7"), d.DisputeID, resolveWith(domain.OutcomeRejected)); !errors.Is(err, domain.ErrDisputeSegregationOfDuties) {
		t.Fatalf("delegate resolving = %v, want segregation of duties", err)
	}
	// and the database refuses it too
	if _, err := pool.Exec(context.Background(), `UPDATE obligation_disputes SET reviewer_subject='person-7' WHERE dispute_id=$1`, d.DisputeID); err == nil {
		t.Fatal("database accepted the originator's subject as reviewer")
	}
	// the delegate of the originator may still withdraw: they are the same party
	if _, err := s.WithdrawDispute(asSubject("tenant-a", "assistant-9", "person-7"), d.DisputeID, domain.WithdrawDisputeRequest{WithdrawalReason: "r", LegalHoldCheck: domain.HoldCheckNotHeld}); err != nil {
		t.Fatalf("withdraw by the originator's delegate: %v", err)
	}
}

func TestCase_ConcurrentResolution_StaleVersionIs409_AndExactlyOneWins(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	o := activeObligation(t, s, ctx, "tenant-a", "le-us", "2027-06-01", "LOW", domain.ScheduleBasis{})
	alice, bob, carol := asActor("tenant-a", "alice"), asActor("tenant-a", "bob"), asActor("tenant-a", "carol")
	d := openCase(t, s, alice, o.ObligationID)
	d, err := s.StartDisputeReview(bob, d.DisputeID, domain.StartDisputeReviewRequest{})
	if err != nil {
		t.Fatalf("review: %v", err)
	}

	var wg sync.WaitGroup
	results := make([]error, 2)
	for i, c := range []context.Context{bob, carol} {
		wg.Add(1)
		go func(i int, c context.Context) {
			defer wg.Done()
			_, results[i] = s.ResolveDispute(store.WithExpectedDisputeVersion(c, d.RowVersion), d.DisputeID, resolveWith(domain.OutcomeUpheld))
		}(i, c)
	}
	wg.Wait()
	won, conflicts := 0, 0
	for _, err := range results {
		var vc domain.VersionConflict
		switch {
		case err == nil:
			won++
		case errors.As(err, &vc) && vc.Current == d.RowVersion+1:
			conflicts++
		default:
			t.Fatalf("unexpected result %v", err)
		}
	}
	if won != 1 || conflicts != 1 {
		t.Fatalf("won=%d conflicts=%d, want exactly one of each", won, conflicts)
	}
	// a later stale attempt is a version conflict, not a silent second decision
	var vc domain.VersionConflict
	if _, err := s.ResolveDispute(store.WithExpectedDisputeVersion(carol, d.RowVersion), d.DisputeID, resolveWith(domain.OutcomeRejected)); !errors.As(err, &vc) {
		t.Fatalf("stale resolve = %v, want version conflict", err)
	}
	detail, _ := s.GetDispute(ctx, d.DisputeID)
	resolved := 0
	for _, h := range detail.History {
		if h.ToStatus == "RESOLVED" {
			resolved++
		}
	}
	if resolved != 1 {
		t.Fatalf("history has %d resolutions, want 1", resolved)
	}
}

func TestCase_BothAggregatesAreVersionChecked(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	o := activeObligation(t, s, ctx, "tenant-a", "le-us", "2027-06-01", "LOW", domain.ScheduleBasis{})
	alice, bob := asActor("tenant-a", "alice"), asActor("tenant-a", "bob")
	d := openCase(t, s, alice, o.ObligationID)
	cur, _ := s.GetObligation(ctx, o.ObligationID)
	var vc domain.VersionConflict
	if _, err := s.StartDisputeReview(store.WithExpectedObligationVersion(bob, cur.RowVersion+3), d.DisputeID, domain.StartDisputeReviewRequest{}); !errors.As(err, &vc) || vc.Current != cur.RowVersion {
		t.Fatalf("stale obligation version = %v, want conflict with current %d", err, cur.RowVersion)
	}
	// both versions current: accepted. A stale obligation version on raise is refused too.
	c := store.WithExpectedObligationVersion(store.WithExpectedDisputeVersion(bob, d.RowVersion), cur.RowVersion)
	if _, err := s.StartDisputeReview(c, d.DisputeID, domain.StartDisputeReviewRequest{}); err != nil {
		t.Fatalf("review with both versions: %v", err)
	}
	// raising against a stale obligation revision is refused; closing the case moves the obligation's version
	if _, err := s.EscalateDispute(bob, d.DisputeID, domain.EscalateDisputeRequest{EscalationReason: "r"}); err != nil {
		t.Fatalf("escalate: %v", err)
	}
	if _, err := s.ResolveDispute(bob, d.DisputeID, resolveWith(domain.OutcomeRejected)); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if after, _ := s.GetObligation(ctx, o.ObligationID); after.RowVersion <= cur.RowVersion {
		t.Fatalf("closing the case left the obligation row_version at %d (was %d)", after.RowVersion, cur.RowVersion)
	}
	if _, err := s.RaiseDispute(store.WithExpectedVersion(alice, cur.RowVersion), o.ObligationID, raiseReq()); !errors.As(err, &vc) {
		t.Fatalf("raise on a stale obligation revision = %v, want conflict", err)
	}
}

func TestCase_DeadlineOverride_RecordedWithAuthorityAndEvidence_NeverApplied(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	o := activeObligation(t, s, ctx, "tenant-a", "le-us", "2026-12-01", "HIGH", domain.ScheduleBasis{})
	alice, bob := asActor("tenant-a", "alice"), asActor("tenant-a", "bob")
	d := openCase(t, s, alice, o.ObligationID)

	good := domain.DeadlineOverrideRequest{RevisedDueDate: "2027-01-31", AuthorityReference: "board-res-2026-114", EvidenceRefs: []string{"v://minutes-114"}}
	noEvidence, noAuthority := good, good
	noEvidence.EvidenceRefs = nil
	noAuthority.AuthorityReference = " "
	if _, err := s.RecordDeadlineOverride(bob, d.DisputeID, noEvidence); !errors.Is(err, domain.ErrEvidenceRequired) {
		t.Fatalf("no evidence = %v", err)
	}
	if _, err := s.RecordDeadlineOverride(bob, d.DisputeID, noAuthority); err == nil {
		t.Fatal("override without authority accepted")
	}
	if _, err := s.RecordDeadlineOverride(alice, d.DisputeID, good); !errors.Is(err, domain.ErrDisputeSegregationOfDuties) {
		t.Fatalf("originator override = %v, want segregation of duties", err)
	}
	wrong := good
	wrong.OriginalDueDate = "2026-11-30"
	if _, err := s.RecordDeadlineOverride(bob, d.DisputeID, wrong); !errors.Is(err, domain.ErrDisputeOverrideMismatch) {
		t.Fatalf("wrong original date = %v", err)
	}
	got, err := s.RecordDeadlineOverride(bob, d.DisputeID, good)
	if err != nil {
		t.Fatalf("override: %v", err)
	}
	ov := got.DeadlineOverride
	if ov == nil || ov.OriginalDueDate != "2026-12-01" || ov.RevisedDueDate != "2027-01-31" || ov.Authority != "board-res-2026-114" ||
		len(ov.EvidenceRefs) != 1 || ov.By != "bob" || got.Status != domain.DisputeOpen {
		t.Fatalf("override = %+v (case %+v)", ov, got)
	}
	if _, err := s.RecordDeadlineOverride(bob, d.DisputeID, good); !errors.Is(err, domain.ErrDisputeOverrideExists) {
		t.Fatalf("second override = %v", err)
	}
	// recorded, never applied: due_date is the original, the sweep and overdue lists still act on it
	cur, _ := s.GetObligation(ctx, o.ObligationID)
	if cur.DueDate != "2026-12-01" || cur.DisputeOverlay == nil || cur.DisputeOverlay.DeadlineOverride == nil || cur.DisputeOverlay.DeadlineOverride.RevisedDueDate != "2027-01-31" {
		t.Fatalf("obligation = due %s overlay %+v", cur.DueDate, cur.DisputeOverlay)
	}
	if ds, _ := s.GetDueSchedule(ctx, "", 30, now); len(ds.Overdue) != 1 {
		t.Fatalf("overdue = %d, an override must not tolle automatic overdue health", len(ds.Overdue))
	}
	if n, _ := s.MarkDueSweep(context.Background(), now, 10); n != 1 {
		t.Fatalf("sweep = %d, want 1", n)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE obligation_disputes SET override_revised_due_date='2030-01-01' WHERE dispute_id=$1`, d.DisputeID); err == nil {
		t.Fatal("a recorded override was updatable")
	}
	if got := outboxTypes(t, pool, o.ObligationID); !contains(got, "obligation.dispute_deadline_overridden") {
		t.Fatalf("events = %v", got)
	}
}

// Migration 000008 on data created by migration 000007 and the legacy mark-DISPUTED command.
func TestCase_LegacyDataMigration_KeepsHistory_FlagsAmbiguousCasesForReconciliation(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("Skipping Postgres integration test: TEST_DATABASE_URL not set")
	}
	requireThrowawayDatabase(t, dsn)
	bg := context.Background()
	pool, err := pgxpool.New(bg, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	_, _ = pool.Exec(bg, `DROP TABLE IF EXISTS obligation_dispute_withdrawal_reviews, obligation_dispute_remedy_fulfilments, obligation_dispute_successors, obligation_dispute_quarantine_reconciliations, obligation_dispute_quarantine, obligation_dispute_events, obligation_disputes, obligation_evidence, obligations, outbox_events, idempotency_keys CASCADE;`)
	_, filename, _, _ := runtime.Caller(0)
	ups, _ := filepath.Glob(filepath.Join(filepath.Dir(filename), "../../deployments/migrations", "*.up.sql"))
	sort.Strings(ups)
	apply := func(prefix string, upTo bool) {
		for _, m := range ups {
			name := filepath.Base(m)
			if (upTo && name > prefix) || (!upTo && !strings.HasPrefix(name, prefix)) {
				continue
			}
			sql, _ := os.ReadFile(m)
			if _, err := pool.Exec(bg, string(sql)); err != nil {
				t.Fatalf("apply %s: %v", name, err)
			}
		}
	}
	apply("000007_zzz", true) // everything up to and including 000007
	for _, m := range ups {
		if strings.HasPrefix(filepath.Base(m), "000008") {
			t.Logf("migration under test: %s", filepath.Base(m))
		}
	}

	ob := func(id, status string) {
		if _, err := pool.Exec(bg, `INSERT INTO obligations (obligation_id, tenant_id, legal_entity_id, source_type, source_id, title, obligation_type, status, due_date, effective_from,
			created_by, disputed_by, disputed_at, dispute_reason, breached_at)
			VALUES ($1,'tenant-a','le-us','CONTRACT','ctr-1','t','CONTRACTUAL',$2,'2026-05-01','2026-01-01','drafter-1',
			        CASE WHEN $2='DISPUTED' THEN 'olga' END, CASE WHEN $2='DISPUTED' THEN TIMESTAMPTZ '2026-04-01 10:00+00' END,
			        CASE WHEN $2='DISPUTED' THEN 'invoice already paid' END, NULL)`, id, status); err != nil {
			t.Fatalf("insert obligation %s: %v", id, err)
		}
	}
	ob("o-legacy-disputed", "DISPUTED") // legacy command only, no case
	ob("o-both", "DISPUTED")            // legacy status and an open case
	ob("o-open-case", "ACTIVE")         // open case only
	ob("o-closed-case", "ACTIVE")       // a resolved case
	cs := func(id, ob, status string) {
		extra := ""
		if status == "RESOLVED" {
			extra = `, resolved_by='bob', resolved_at=now(), resolution='paid already'`
		}
		if _, err := pool.Exec(bg, `INSERT INTO obligation_disputes (dispute_id, tenant_id, obligation_id, legal_entity_id, status, reason, raised_by, evidence_refs)
			VALUES ($1,'tenant-a',$2,'le-us','RAISED','r','alice','["v://1"]')`, id, ob); err != nil {
			t.Fatalf("insert case %s: %v", id, err)
		}
		if status == "RESOLVED" {
			if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET status='RESOLVED'`+extra+` WHERE dispute_id=$1`, id); err != nil {
				t.Fatalf("resolve case %s: %v", id, err)
			}
		}
	}
	cs("dsp-both", "o-both", "RAISED")
	cs("dsp-open", "o-open-case", "RAISED")
	cs("dsp-closed", "o-closed-case", "RESOLVED")
	var casesBefore int
	_ = pool.QueryRow(bg, `SELECT count(*) FROM obligation_disputes`).Scan(&casesBefore)

	apply("000008", false)

	var legacyN int
	if err := pool.QueryRow(bg, `SELECT count(*) FROM obligation_disputes`).Scan(&legacyN); err != nil || legacyN != casesBefore+1 {
		t.Fatalf("cases after = %d (%v), want %d: one new case for the legacy-only obligation and none deleted", legacyN, err, casesBefore+1)
	}
	type row struct {
		legacy        bool
		reconcile     string
		status, scope string
		revisionNull  bool
	}
	read := func(id string) row {
		var r row
		if err := pool.QueryRow(bg, `SELECT legacy_origin, reconciliation_status, status, disputed_scope, obligation_revision IS NULL FROM obligation_disputes WHERE dispute_id=$1`, id).
			Scan(&r.legacy, &r.reconcile, &r.status, &r.scope, &r.revisionNull); err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		return r
	}
	if r := read("dsp-legacy-o-legacy-disputed"); !r.legacy || r.reconcile != "NEEDS_RECONCILIATION" || r.status != "RAISED" || !r.revisionNull {
		t.Fatalf("synthesised case = %+v", r)
	}
	var reason, raisedBy string
	_ = pool.QueryRow(bg, `SELECT reason, raised_by FROM obligation_disputes WHERE dispute_id='dsp-legacy-o-legacy-disputed'`).Scan(&reason, &raisedBy)
	if reason != "invoice already paid" || raisedBy != "olga" {
		t.Fatalf("synthesised case invented facts: reason=%q raised_by=%q", reason, raisedBy)
	}
	if r := read("dsp-both"); !r.legacy || r.reconcile != "NEEDS_RECONCILIATION" {
		t.Fatalf("ambiguous case = %+v", r)
	}
	if r := read("dsp-open"); !r.legacy || r.reconcile != "NONE" || r.scope != "OBLIGATION" {
		t.Fatalf("unambiguous legacy case = %+v", r)
	}
	if r := read("dsp-closed"); !r.legacy || r.status != "RESOLVED" {
		t.Fatalf("closed legacy case = %+v", r)
	}
	var hist int
	_ = pool.QueryRow(bg, `SELECT count(*) FROM obligation_dispute_events WHERE dispute_id='dsp-legacy-o-legacy-disputed'`).Scan(&hist)
	var st string
	_ = pool.QueryRow(bg, `SELECT status FROM obligations WHERE obligation_id='o-legacy-disputed'`).Scan(&st)
	if hist != 1 || st != "DISPUTED" {
		t.Fatalf("history rows=%d, legacy obligation status=%s; the legacy status must be retained until reconciled", hist, st)
	}

	// Migration 000010 (Q8) maps the stored names on top of that data; nothing is lost and the flags survive.
	apply("000010", false)
	// the service reads the withdrawal hold-check column added by 000016
	apply("000012", false)
	apply("000016", false)
	apply("000011", false)
	apply("000015", false)
	apply("000017", false)
	apply("000018", false)
	var casesAfter10 int
	_ = pool.QueryRow(bg, `SELECT count(*) FROM obligation_disputes`).Scan(&casesAfter10)
	if casesAfter10 != casesBefore+1 {
		t.Fatalf("cases after 000010 = %d, want %d (no row lost)", casesAfter10, casesBefore+1)
	}
	if r := read("dsp-legacy-o-legacy-disputed"); r.status != "OPEN" || r.reconcile != "NEEDS_RECONCILIATION" || !r.legacy {
		t.Fatalf("mapped synthesised case = %+v", r)
	}
	if r := read("dsp-open"); r.status != "OPEN" || r.reconcile != "NONE" {
		t.Fatalf("mapped open case = %+v", r)
	}
	if r := read("dsp-closed"); r.status != "RESOLVED" || !r.legacy {
		t.Fatalf("closed legacy case after 000010 = %+v", r)
	}

	// Through the service: a flagged case cannot be decided until a reviewer reconciles it.
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	got, _ := s.GetObligation(ctx, "o-legacy-disputed")
	if got.Status != domain.ObligationStatusDisputed || got.EffectiveStatus != "DISPUTED" || got.DisputeOverlay == nil || got.DisputeOverlay.ReconciliationStatus != "NEEDS_RECONCILIATION" {
		t.Fatalf("legacy obligation = %s / %s / %+v", got.Status, got.EffectiveStatus, got.DisputeOverlay)
	}
	bob, olga := asActor("tenant-a", "bob"), asActor("tenant-a", "olga")
	id := "dsp-legacy-o-legacy-disputed"
	if _, err := s.StartDisputeReview(bob, id, domain.StartDisputeReviewRequest{}); err != nil {
		t.Fatalf("review: %v", err)
	}
	if _, err := s.ResolveDispute(bob, id, resolveWith(domain.OutcomeRejected)); !errors.Is(err, domain.ErrDisputeNeedsReconciliation) {
		t.Fatalf("resolve unreconciled = %v", err)
	}
	if _, err := s.WithdrawDispute(olga, id, domain.WithdrawDisputeRequest{WithdrawalReason: "r"}); !errors.Is(err, domain.ErrDisputeNeedsReconciliation) {
		t.Fatalf("withdraw unreconciled = %v", err)
	}
	rec := domain.ReconcileDisputeRequest{Note: "status before DISPUTED confirmed from the ticket history", EvidenceRefs: []string{"v://ticket-81"}}
	if _, err := s.ReconcileDispute(olga, id, rec); !errors.Is(err, domain.ErrDisputeSegregationOfDuties) {
		t.Fatalf("originator reconciling = %v", err)
	}
	if _, err := s.ReconcileDispute(bob, id, rec); err == nil {
		t.Fatal("reconcile without the underlying status accepted")
	}
	rec.UnderlyingStatus = "BREACHED"
	if _, err := s.ReconcileDispute(bob, id, rec); err == nil {
		t.Fatal("restoring BREACHED with no recorded breach accepted")
	}
	rec.UnderlyingStatus = "IN_PROGRESS"
	d, err := s.ReconcileDispute(bob, id, rec)
	if err != nil || d.ReconciliationStatus != "RECONCILED" || d.ReconciledBy == nil || *d.ReconciledBy != "bob" {
		t.Fatalf("reconcile = %+v, %v", d, err)
	}
	got, _ = s.GetObligation(ctx, "o-legacy-disputed")
	if got.Status != domain.ObligationStatusInProgress || got.EffectiveStatus != "DISPUTED" || got.DisputeOverlay == nil {
		t.Fatalf("after reconcile: %s / %s / %+v", got.Status, got.EffectiveStatus, got.DisputeOverlay)
	}
	if _, err := s.ReconcileDispute(bob, id, rec); !errors.Is(err, domain.ErrDisputeNotReconcilable) {
		t.Fatalf("second reconcile = %v", err)
	}
	if _, err := s.ResolveDispute(bob, id, resolveWith(domain.OutcomeUpheld)); err != nil {
		t.Fatalf("resolve after reconcile: %v", err)
	}
	if got, _ = s.GetObligation(ctx, "o-legacy-disputed"); got.EffectiveStatus != "IN_PROGRESS" || got.DisputeOverlay != nil {
		t.Fatalf("after resolution: %s / %+v", got.EffectiveStatus, got.DisputeOverlay)
	}
}
