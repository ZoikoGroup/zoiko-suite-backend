package store_test

import (
	"context"
	"errors"
	"fmt"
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
	"zoiko.io/obligation-tracking-svc/internal/store"
)

// CTO round-2 directive Q8 (migration 000010): lifecycle, outcome taxonomy, one open case, independent adjudicator,
// successor decisions, and the migration of historical rows. They need TEST_DATABASE_URL naming a throwaway database.
// The test database user is a superuser, so row level security is NOT proven by these tests.

// caseInState drives a fresh case on a fresh obligation to the wanted state. alice raised it; bob decides.
func caseInState(t *testing.T, s *store.PgStore, tenant string, status domain.DisputeStatus) (*domain.Dispute, *domain.Obligation) {
	t.Helper()
	ctx := tenantCtx(tenant)
	o := activeObligation(t, s, ctx, tenant, "le-us", "2027-06-01", "HIGH", domain.ScheduleBasis{})
	alice, bob := asActor(tenant, "alice"), asActor(tenant, "bob")
	d := openCase(t, s, alice, o.ObligationID)
	var err error
	step := func(to domain.DisputeStatus) {
		switch to {
		case domain.DisputeInReview:
			d, err = s.StartDisputeReview(bob, d.DisputeID, domain.StartDisputeReviewRequest{})
		case domain.DisputeEscalated:
			d, err = s.EscalateDispute(bob, d.DisputeID, domain.EscalateDisputeRequest{EscalationReason: "needs counsel"})
		case domain.DisputeResolved:
			d, err = s.ResolveDispute(bob, d.DisputeID, resolveWith(domain.OutcomeRejected))
		case domain.DisputeWithdrawn:
			d, err = s.WithdrawDispute(alice, d.DisputeID, domain.WithdrawDisputeRequest{WithdrawalReason: "settled elsewhere", LegalHoldCheck: domain.HoldCheckNotHeld})
		}
		if err != nil {
			t.Fatalf("drive to %s: %v", to, err)
		}
	}
	switch status {
	case domain.DisputeOpen:
	case domain.DisputeInReview:
		step(domain.DisputeInReview)
	case domain.DisputeEscalated:
		step(domain.DisputeInReview)
		step(domain.DisputeEscalated)
	case domain.DisputeResolved:
		step(domain.DisputeInReview)
		step(domain.DisputeResolved)
	case domain.DisputeWithdrawn:
		step(domain.DisputeWithdrawn)
	}
	if d.Status != status {
		t.Fatalf("case is %s, want %s", d.Status, status)
	}
	return d, o
}

func TestQ8_EveryPermittedAndDeniedTransitionThroughTheService(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	const tenant = "tenant-a"
	alice, bob := asActor(tenant, "alice"), asActor(tenant, "bob")
	states := []domain.DisputeStatus{domain.DisputeOpen, domain.DisputeInReview, domain.DisputeEscalated, domain.DisputeResolved, domain.DisputeWithdrawn}
	type command struct {
		name    string
		to      domain.DisputeStatus
		allowed []domain.DisputeStatus
		run     func(id string) error
	}
	commands := []command{
		{"start-review", domain.DisputeInReview, []domain.DisputeStatus{domain.DisputeOpen}, func(id string) error {
			_, err := s.StartDisputeReview(bob, id, domain.StartDisputeReviewRequest{})
			return err
		}},
		{"escalate", domain.DisputeEscalated, []domain.DisputeStatus{domain.DisputeInReview}, func(id string) error {
			_, err := s.EscalateDispute(bob, id, domain.EscalateDisputeRequest{EscalationReason: "counsel"})
			return err
		}},
		{"resolve", domain.DisputeResolved, []domain.DisputeStatus{domain.DisputeInReview, domain.DisputeEscalated}, func(id string) error {
			_, err := s.ResolveDispute(bob, id, resolveWith(domain.OutcomeUpheld))
			return err
		}},
		{"withdraw", domain.DisputeWithdrawn, []domain.DisputeStatus{domain.DisputeOpen, domain.DisputeInReview, domain.DisputeEscalated}, func(id string) error {
			_, err := s.WithdrawDispute(alice, id, domain.WithdrawDisputeRequest{WithdrawalReason: "no longer pursued", LegalHoldCheck: domain.HoldCheckNotHeld})
			return err
		}},
	}
	for _, from := range states {
		for _, c := range commands {
			d, _ := caseInState(t, s, tenant, from)
			permitted := false
			for _, a := range c.allowed {
				permitted = permitted || a == from
			}
			if permitted != domain.CanTransition(from, c.to) {
				t.Fatalf("service matrix disagrees with the domain matrix for %s -> %s", from, c.to)
			}
			err := c.run(d.DisputeID)
			switch {
			case permitted && err != nil:
				t.Errorf("%s from %s: %v, want it permitted", c.name, from, err)
			case !permitted && !errors.Is(err, domain.ErrDisputeWrongStatus):
				t.Errorf("%s from %s = %v, want ErrDisputeWrongStatus", c.name, from, err)
			}
			got, _ := s.GetDispute(tenantCtx(tenant), d.DisputeID)
			wantStatus := from
			if permitted {
				wantStatus = c.to
			}
			if got.Status != wantStatus {
				t.Errorf("%s from %s left the case %s, want %s", c.name, from, got.Status, wantStatus)
			}
		}
	}
}

func TestQ8_DatabaseRefusesStateDriftEvenWithoutTheService(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	bg := context.Background()
	// every transition outside the matrix, written straight to the table
	for _, c := range []struct{ from, to domain.DisputeStatus }{
		{domain.DisputeOpen, domain.DisputeEscalated},
		{domain.DisputeOpen, domain.DisputeResolved},
		{domain.DisputeInReview, domain.DisputeOpen},
		{domain.DisputeEscalated, domain.DisputeOpen},
		{domain.DisputeEscalated, domain.DisputeInReview},
	} {
		d, _ := caseInState(t, s, "tenant-a", c.from)
		extra := ""
		if c.to == domain.DisputeResolved {
			// a complete decision, so only the transition itself can be what is refused
			extra = `, resolved_by='bob', resolved_subject='bob', resolution='r', outcome_code='REJECTED', resolution_scope='OBLIGATION', policy_version='p',
				decision_date='2026-12-01', effective_date='2026-12-15', resolution_evidence_refs='["v"]'`
		}
		_, err := pool.Exec(bg, `UPDATE obligation_disputes SET status=$1`+extra+` WHERE dispute_id=$2`, string(c.to), d.DisputeID)
		if err == nil || !strings.Contains(err.Error(), "illegal obligation dispute transition") {
			t.Errorf("%s -> %s written directly: %v, want the guard to refuse the transition", c.from, c.to, err)
		}
	}
	// terminal states never move
	for _, from := range []domain.DisputeStatus{domain.DisputeResolved, domain.DisputeWithdrawn} {
		d, _ := caseInState(t, s, "tenant-a", from)
		for _, to := range []string{"OPEN", "IN_REVIEW", "ESCALATED"} {
			if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET status=$1 WHERE dispute_id=$2`, to, d.DisputeID); err == nil {
				t.Errorf("%s -> %s accepted by the database", from, to)
			}
		}
	}
	// the retired names are no longer states
	d, _ := caseInState(t, s, "tenant-a", domain.DisputeOpen)
	if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET status='UNDER_REVIEW' WHERE dispute_id=$1`, d.DisputeID); err == nil {
		t.Error("the retired status name UNDER_REVIEW was accepted")
	}
}

func TestQ8_FreeTextOutcomeRejected_InTheServiceAndInTheDatabase(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	d, _ := caseInState(t, s, "tenant-a", domain.DisputeInReview)
	bob := asActor("tenant-a", "bob")
	for _, bad := range []domain.OutcomeCode{"granted in part", "upheld", "UPHELD ", "", "RESOLVED"} {
		r := resolveWith(domain.OutcomeUpheld)
		r.OutcomeCode = bad
		if _, err := s.ResolveDispute(bob, d.DisputeID, r); err == nil {
			t.Errorf("free-text outcome %q accepted", bad)
		}
	}
	// the database is the second line: a writer that skips the service still cannot store free text
	for _, bad := range []string{"granted in part", "upheld"} {
		if _, err := pool.Exec(context.Background(), `UPDATE obligation_disputes SET outcome_code=$1 WHERE dispute_id=$2`, bad, d.DisputeID); err == nil {
			t.Errorf("database stored outcome %q", bad)
		}
	}
	if got, _ := s.GetDispute(tenantCtx("tenant-a"), d.DisputeID); got.Status != domain.DisputeInReview || got.OutcomeCode != nil {
		t.Fatalf("a refused resolution changed the case: %+v", got.Dispute)
	}
}

func TestQ8_ResolvedNeedsAMeritsOutcome_WithdrawnIsNeverOne(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	bg := context.Background()
	bob := asActor("tenant-a", "bob")
	d, _ := caseInState(t, s, "tenant-a", domain.DisputeInReview)
	r := resolveWith(domain.OutcomeUpheld)
	r.OutcomeCode = domain.OutcomeWithdrawn
	if _, err := s.ResolveDispute(bob, d.DisputeID, r); err == nil || !strings.Contains(err.Error(), "WITHDRAWN") {
		t.Fatalf("resolving with outcome WITHDRAWN = %v, want a refusal that says so", err)
	}
	r.OutcomeCode = ""
	if _, err := s.ResolveDispute(bob, d.DisputeID, r); err == nil {
		t.Fatal("RESOLVED without an outcome accepted")
	}
	complete := ` resolved_by='bob', resolved_subject='bob', resolution='r', resolution_scope='OBLIGATION', policy_version='p',
		decision_date='2026-12-01', effective_date='2026-12-15', resolution_evidence_refs='["v"]', remedy_command_refs='["c"]'`
	// database: RESOLVED with no outcome, with WITHDRAWN, or with free text
	for _, oc := range []string{"NULL", "'WITHDRAWN'", "'maybe'"} {
		if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET status='RESOLVED', outcome_code=`+oc+`,`+complete+` WHERE dispute_id=$1`, d.DisputeID); err == nil {
			t.Errorf("database accepted RESOLVED with outcome %s", oc)
		}
	}
	// a complete merits decision is accepted by the same statement (so the refusals above were about the outcome)
	if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET status='RESOLVED', outcome_code='UPHELD',`+complete+` WHERE dispute_id=$1`, d.DisputeID); err != nil {
		t.Fatalf("control: a complete UPHELD decision was refused: %v", err)
	}
	// withdrawal: terminal state and outcome WITHDRAWN, and nothing else
	w, _ := caseInState(t, s, "tenant-a", domain.DisputeWithdrawn)
	if w.OutcomeCode == nil || *w.OutcomeCode != domain.OutcomeWithdrawn || w.ResolvedAt != nil {
		t.Fatalf("withdrawn case = outcome %v resolved_at %v", w.OutcomeCode, w.ResolvedAt)
	}
	open, _ := caseInState(t, s, "tenant-a", domain.DisputeOpen)
	if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET status='WITHDRAWN', withdrawn_by='alice', withdrawal_reason='x', outcome_code='UPHELD' WHERE dispute_id=$1`, open.DisputeID); err == nil {
		t.Error("database accepted a WITHDRAWN case carrying a merits outcome")
	}
	if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET status='WITHDRAWN', withdrawn_by='alice', withdrawal_reason='x' WHERE dispute_id=$1`, open.DisputeID); err == nil {
		t.Error("database accepted a WITHDRAWN case with no outcome")
	}
}

func TestQ8_ResolutionNeedsTheFullDecision_AndItemisedScopeForPartial(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	bob := asActor("tenant-a", "bob")
	d, _ := caseInState(t, s, "tenant-a", domain.DisputeInReview)
	for name, mut := range map[string]func(r *domain.ResolveDisputeRequest){
		"no decision date":   func(r *domain.ResolveDisputeRequest) { r.DecisionDate = "" },
		"no effective date":  func(r *domain.ResolveDisputeRequest) { r.EffectiveDate = "" },
		"no rule version":    func(r *domain.ResolveDisputeRequest) { r.PolicyVersion = "" },
		"no evidence":        func(r *domain.ResolveDisputeRequest) { r.EvidenceRefs = nil },
		"no reason":          func(r *domain.ResolveDisputeRequest) { r.Resolution = "" },
		"no remedy refs":     func(r *domain.ResolveDisputeRequest) { r.RemedyCommandRefs = nil },
		"partial, no items":  func(r *domain.ResolveDisputeRequest) { r.OutcomeCode = domain.OutcomePartiallyUpheld; r.ScopeItems = nil },
		"scope outside case": func(r *domain.ResolveDisputeRequest) { r.ResolutionScope = "NOPE" },
	} {
		r := resolveWith(domain.OutcomeUpheld)
		mut(&r)
		if _, err := s.ResolveDispute(bob, d.DisputeID, r); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	got, err := s.ResolveDispute(bob, d.DisputeID, resolveWith(domain.OutcomePartiallyUpheld))
	if err != nil {
		t.Fatalf("complete partial decision: %v", err)
	}
	if got.DecisionDate == nil || *got.DecisionDate != "2026-12-01" || got.EffectiveDate == nil || *got.EffectiveDate != "2026-12-15" ||
		len(got.ScopeItems) != 1 || got.ScopeItems[0].Issue != "late-delivery penalty" || len(got.ResolutionEvidenceRefs) != 1 ||
		got.DecisionModel != 2 || len(got.RemedyCommandRefs) != 1 {
		t.Fatalf("decision facts not recorded: %+v", got)
	}
	detail, _ := s.GetDispute(tenantCtx("tenant-a"), d.DisputeID)
	if detail.OutcomeCode == nil || *detail.OutcomeCode != domain.OutcomePartiallyUpheld || len(detail.ScopeItems) != 1 {
		t.Fatalf("read back = %+v", detail.Dispute)
	}
	// database: PARTIALLY_UPHELD without itemised scope, and a decision with no dates, are refused for a model-2 case
	d2, _ := caseInState(t, s, "tenant-a", domain.DisputeInReview)
	base := `UPDATE obligation_disputes SET status='RESOLVED', resolved_by='bob', resolved_subject='bob', resolution='r', resolution_scope='OBLIGATION',
		policy_version='p', resolution_evidence_refs='["v"]', remedy_command_refs='["c"]', `
	for name, set := range map[string]string{
		"partial without items": `outcome_code='PARTIALLY_UPHELD', decision_date='2026-12-01', effective_date='2026-12-15'`,
		"no dates":              `outcome_code='UPHELD'`,
		"no effective date":     `outcome_code='UPHELD', decision_date='2026-12-01'`,
	} {
		if _, err := pool.Exec(context.Background(), base+set+` WHERE dispute_id=$1`, d2.DisputeID); err == nil {
			t.Errorf("database accepted: %s", name)
		}
	}
}

func TestQ8_OneOpenCasePerOccurrence_ConcurrentCreationAndTheIndex(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	o := activeObligation(t, s, ctx, "tenant-a", "le-us", "2027-06-01", "HIGH", domain.ScheduleBasis{})
	const n = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	var created []string
	var opens, others []error
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			d, err := s.RaiseDispute(asActor("tenant-a", fmt.Sprintf("raiser-%d", i)), o.ObligationID, raiseReq())
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				created = append(created, d.DisputeID)
			case errors.Is(err, domain.ErrDisputeOpen):
				opens = append(opens, err)
			default:
				others = append(others, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if len(created) != 1 || len(opens) != n-1 || len(others) != 0 {
		t.Fatalf("concurrent creation: %d created, %d refused as dispute_open, %d other errors (%v); want exactly 1, %d, 0", len(created), len(opens), len(others), others, n-1)
	}
	var open int
	_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM obligation_disputes WHERE obligation_id=$1 AND status IN ('OPEN','IN_REVIEW','ESCALATED')`, o.ObligationID).Scan(&open)
	if open != 1 {
		t.Fatalf("open cases = %d, want 1", open)
	}
	// the index alone, in every non-terminal state: a second row is refused by the database
	bg := context.Background()
	for _, to := range []domain.DisputeStatus{domain.DisputeOpen, domain.DisputeInReview, domain.DisputeEscalated} {
		d, ob := caseInState(t, s, "tenant-a", to)
		if _, err := pool.Exec(bg, `INSERT INTO obligation_disputes (dispute_id, tenant_id, obligation_id, legal_entity_id, status, reason, raised_by)
			VALUES ($1,'tenant-a',$2,'le-us','OPEN','x','carol')`, "dsp-raw-"+string(to), ob.ObligationID); err == nil {
			t.Errorf("database accepted a second case while the first is %s", to)
		}
		_ = d
	}
	// a closed case does not hold the occurrence: a new one may be opened
	closed, ob := caseInState(t, s, "tenant-a", domain.DisputeResolved)
	if _, err := s.RaiseDispute(asActor("tenant-a", "alice"), ob.ObligationID, raiseReq()); err != nil {
		t.Fatalf("new case after %s was closed: %v", closed.DisputeID, err)
	}
}

func TestQ8_AdjudicatorMustBeIndependent_ServiceAndDatabase(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	bg := context.Background()
	d, _ := caseInState(t, s, "tenant-a", domain.DisputeInReview)
	alice := asActor("tenant-a", "alice")
	if _, err := s.ResolveDispute(alice, d.DisputeID, resolveWith(domain.OutcomeUpheld)); !errors.Is(err, domain.ErrDisputeSegregationOfDuties) {
		t.Fatalf("raiser adjudicating = %v, want segregation of duties", err)
	}
	// delegated: bob acting on behalf of alice is alice
	viaDelegate := asSubject("tenant-a", "bob", "subject-alice")
	d2 := openCaseWithSubject(t, s, "tenant-a")
	if _, err := s.StartDisputeReview(asActor("tenant-a", "bob"), d2.DisputeID, domain.StartDisputeReviewRequest{}); err != nil {
		t.Fatalf("review: %v", err)
	}
	if _, err := s.ResolveDispute(viaDelegate, d2.DisputeID, resolveWith(domain.OutcomeUpheld)); !errors.Is(err, domain.ErrDisputeSegregationOfDuties) {
		t.Fatalf("delegate of the raiser adjudicating = %v, want segregation of duties", err)
	}
	// database: the same rule on actor and on subject, written directly
	complete := `, resolution='r', outcome_code='UPHELD', resolution_scope='OBLIGATION', policy_version='p', decision_date='2026-12-01',
		effective_date='2026-12-15', resolution_evidence_refs='["v"]', remedy_command_refs='["c"]'`
	if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET status='RESOLVED', resolved_by='alice', resolved_subject='x'`+complete+` WHERE dispute_id=$1`, d.DisputeID); err == nil {
		t.Error("database let the raiser adjudicate by actor id")
	}
	if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET status='RESOLVED', resolved_by='bob', resolved_subject='subject-alice'`+complete+` WHERE dispute_id=$1`, d2.DisputeID); err == nil {
		t.Error("database let the raiser's subject adjudicate")
	}
	if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET status='RESOLVED', resolved_by='bob', resolved_subject='bob'`+complete+` WHERE dispute_id=$1`, d.DisputeID); err != nil {
		t.Fatalf("control: an independent adjudicator was refused: %v", err)
	}
}

func openCaseWithSubject(t *testing.T, s *store.PgStore, tenant string) *domain.Dispute {
	t.Helper()
	o := activeObligation(t, s, tenantCtx(tenant), tenant, "le-us", "2027-06-01", "HIGH", domain.ScheduleBasis{})
	return openCase(t, s, asSubject(tenant, "alice", "subject-alice"), o.ObligationID)
}

func TestQ8_ResolvingChangesNothingOnTheObligation_OverdueAndMissedDatesPreserved(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	now := time.Now().UTC()
	alice, bob := asActor("tenant-a", "alice"), asActor("tenant-a", "bob")
	for _, outcome := range []domain.OutcomeCode{domain.OutcomeUpheld, domain.OutcomeRejected, domain.OutcomePartiallyUpheld, domain.OutcomeSettled} {
		o := activeObligation(t, s, ctx, "tenant-a", "le-us", "2026-01-15", "CRITICAL", domain.ScheduleBasis{})
		if _, err := s.RecordBreach(alice, o.ObligationID, &domain.RecordBreachRequest{BreachNote: "missed the date"}); err != nil {
			t.Fatalf("breach: %v", err)
		}
		before, _ := s.GetObligation(ctx, o.ObligationID)
		d := openCase(t, s, alice, o.ObligationID)
		if _, err := s.StartDisputeReview(bob, d.DisputeID, domain.StartDisputeReviewRequest{}); err != nil {
			t.Fatalf("review: %v", err)
		}
		mid, _ := s.GetObligation(ctx, o.ObligationID)
		if mid.Status != before.Status || mid.DueDate != before.DueDate || mid.EffectiveStatus != "DISPUTED" {
			t.Fatalf("%s: open case changed the obligation: status %s -> %s, due %s -> %s", outcome, before.Status, mid.Status, before.DueDate, mid.DueDate)
		}
		if _, err := s.ResolveDispute(bob, d.DisputeID, resolveWith(outcome)); err != nil {
			t.Fatalf("%s: resolve: %v", outcome, err)
		}
		after, _ := s.GetObligation(ctx, o.ObligationID)
		if after.Status != domain.ObligationStatusBreached || after.EffectiveStatus != "BREACHED" || after.DisputeOverlay != nil {
			t.Fatalf("%s: obligation after resolution = %s / %s / %+v, want BREACHED untouched and the overlay gone", outcome, after.Status, after.EffectiveStatus, after.DisputeOverlay)
		}
		if after.DueDate != before.DueDate || after.BreachedAt == nil || before.BreachedAt == nil || !after.BreachedAt.Equal(*before.BreachedAt) ||
			after.BreachNote == nil || *after.BreachNote != "missed the date" || after.SatisfiedAt != nil || after.WaivedAt != nil {
			t.Fatalf("%s: a resolution rewrote the obligation facts: due %s -> %s, breached_at %v -> %v", outcome, before.DueDate, after.DueDate, before.BreachedAt, after.BreachedAt)
		}
	}
	// an overdue obligation that was merely disputed stays overdue, with its missed due date, after every resolution
	want := map[string]string{}
	for _, outcome := range []domain.OutcomeCode{domain.OutcomeUpheld, domain.OutcomeRejected, domain.OutcomePartiallyUpheld, domain.OutcomeSettled} {
		o := activeObligation(t, s, ctx, "tenant-a", "le-us", "2026-02-01", "CRITICAL", domain.ScheduleBasis{})
		d := openCase(t, s, alice, o.ObligationID)
		if _, err := s.StartDisputeReview(bob, d.DisputeID, domain.StartDisputeReviewRequest{}); err != nil {
			t.Fatalf("review: %v", err)
		}
		if _, err := s.ResolveDispute(bob, d.DisputeID, resolveWith(outcome)); err != nil {
			t.Fatalf("%s: resolve: %v", outcome, err)
		}
		want[o.ObligationID] = o.DueDate
	}
	crit, err := s.GetOverdueCritical(ctx, "", now)
	if err != nil {
		t.Fatalf("overdue critical: %v", err)
	}
	seen := 0
	for _, o := range crit {
		if due, ok := want[o.ObligationID]; ok {
			seen++
			if o.DueDate != due || o.DisputeOverlay != nil || o.EffectiveStatus == "DISPUTED" {
				t.Errorf("%s after resolution: due %s (want %s) overlay %+v effective %s", o.ObligationID, o.DueDate, due, o.DisputeOverlay, o.EffectiveStatus)
			}
		}
	}
	if seen != len(want) {
		t.Fatalf("overdue critical lists %d of the %d resolved-but-overdue obligations: a resolution must not hide overdue", seen, len(want))
	}
}

func TestQ8_StaleVersionIsRefused_OnTheDecisionAndOnTheSuccessor(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	bob := asActor("tenant-a", "bob")
	d, _ := caseInState(t, s, "tenant-a", domain.DisputeInReview)
	stale := store.WithExpectedDisputeVersion(bob, d.RowVersion-1)
	var vc domain.VersionConflict
	if _, err := s.ResolveDispute(stale, d.DisputeID, resolveWith(domain.OutcomeUpheld)); !errors.As(err, &vc) || vc.Current != d.RowVersion {
		t.Fatalf("stale resolve = %v, want VersionConflict{Current: %d}", err, d.RowVersion)
	}
	if got, _ := s.GetDispute(tenantCtx("tenant-a"), d.DisputeID); got.Status != domain.DisputeInReview {
		t.Fatalf("a stale write changed the case: %s", got.Status)
	}
	if _, err := s.ResolveDispute(store.WithExpectedDisputeVersion(bob, d.RowVersion), d.DisputeID, resolveWith(domain.OutcomeUpheld)); err != nil {
		t.Fatalf("current version refused: %v", err)
	}
	// successor: supersedes_version is the token
	carol := asActor("tenant-a", "carol")
	zero, one := 0, 1
	req := successorReq(&zero, domain.OutcomeSettled)
	if _, err := s.RecordSuccessorDecision(carol, d.DisputeID, successorReq(&one, domain.OutcomeSettled)); !errors.As(err, &vc) || vc.Current != 0 {
		t.Fatalf("successor against a version that does not exist = %v, want VersionConflict{Current: 0}", err)
	}
	if _, err := s.RecordSuccessorDecision(carol, d.DisputeID, req); err != nil {
		t.Fatalf("successor v1: %v", err)
	}
	if _, err := s.RecordSuccessorDecision(carol, d.DisputeID, req); !errors.As(err, &vc) || vc.Current != 1 {
		t.Fatalf("second successor against the already superseded version = %v, want VersionConflict{Current: 1}", err)
	}
}

func successorReq(supersedes *int, outcome domain.OutcomeCode) domain.SuccessorDecisionRequest {
	r := domain.SuccessorDecisionRequest{SupersedesVersion: supersedes, OutcomeCode: outcome, Reason: "corrected on new evidence", EvidenceRefs: []string{"v://new-evidence"},
		PolicyVersion: "dp-2026.2", DecisionDate: "2026-12-10", EffectiveDate: "2026-12-20", RemedyCommandRefs: []string{"cmd://remedy/2"}}
	if outcome == domain.OutcomeRejected {
		r.RemedyCommandRefs = nil
	}
	if outcome == domain.OutcomePartiallyUpheld {
		r.ScopeItems = []domain.ScopeItem{{Issue: "interest", Reason: "accrued only after the cure date"}}
	}
	return r
}

func TestQ8_CorrectionIsAVersionedSuccessor_TheFinalDecisionIsNeverEdited(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	bg := context.Background()
	d, o := caseInState(t, s, "tenant-a", domain.DisputeResolved)
	before, _ := s.GetDispute(ctx, d.DisputeID)
	obBefore, _ := s.GetObligation(ctx, o.ObligationID)
	zero := 0
	carol := asActor("tenant-a", "carol")

	// refused: the raiser, a case that is not decided, WITHDRAWN, free text
	if _, err := s.RecordSuccessorDecision(asActor("tenant-a", "alice"), d.DisputeID, successorReq(&zero, domain.OutcomeUpheld)); !errors.Is(err, domain.ErrDisputeSegregationOfDuties) {
		t.Fatalf("raiser recording a successor = %v, want segregation of duties", err)
	}
	if _, err := s.RecordSuccessorDecision(asSubject("tenant-a", "dave", "alice"), d.DisputeID, successorReq(&zero, domain.OutcomeUpheld)); !errors.Is(err, domain.ErrDisputeSegregationOfDuties) {
		t.Fatalf("raiser's delegate recording a successor = %v, want segregation of duties", err)
	}
	bad := successorReq(&zero, domain.OutcomeUpheld)
	bad.OutcomeCode = domain.OutcomeWithdrawn
	if _, err := s.RecordSuccessorDecision(carol, d.DisputeID, bad); err == nil {
		t.Fatal("a successor with outcome WITHDRAWN was accepted")
	}
	bad.OutcomeCode = "kind of upheld"
	if _, err := s.RecordSuccessorDecision(carol, d.DisputeID, bad); err == nil {
		t.Fatal("a successor with a free-text outcome was accepted")
	}
	for _, st := range []domain.DisputeStatus{domain.DisputeOpen, domain.DisputeInReview, domain.DisputeEscalated, domain.DisputeWithdrawn} {
		other, _ := caseInState(t, s, "tenant-a", st)
		if _, err := s.RecordSuccessorDecision(carol, other.DisputeID, successorReq(&zero, domain.OutcomeUpheld)); !errors.Is(err, domain.ErrDisputeNotDecided) {
			t.Errorf("successor on a %s case = %v, want ErrDisputeNotDecided", st, err)
		}
	}
	if _, err := s.RecordSuccessorDecision(carol, "dsp-nope", successorReq(&zero, domain.OutcomeUpheld)); !errors.Is(err, domain.ErrDisputeNotFound) {
		t.Fatalf("unknown case = %v", err)
	}

	// accepted: a chain of two corrections
	v1, err := s.RecordSuccessorDecision(carol, d.DisputeID, successorReq(&zero, domain.OutcomeUpheld))
	if err != nil || v1.SuccessorVersion != 1 || v1.SupersedesVersion != 0 || v1.AdjudicatorID != "carol" {
		t.Fatalf("v1 = %+v, %v", v1, err)
	}
	one := 1
	v2, err := s.RecordSuccessorDecision(carol, d.DisputeID, successorReq(&one, domain.OutcomePartiallyUpheld))
	if err != nil || v2.SuccessorVersion != 2 || v2.SupersedesVersion != 1 || len(v2.ScopeItems) != 1 {
		t.Fatalf("v2 = %+v, %v", v2, err)
	}

	// the finalised decision, the case and the obligation are exactly as they were
	after, _ := s.GetDispute(ctx, d.DisputeID)
	if after.RowVersion != before.RowVersion || after.Status != domain.DisputeResolved || *after.OutcomeCode != *before.OutcomeCode ||
		*after.Resolution != *before.Resolution || *after.DecisionDate != *before.DecisionDate || !after.ResolvedAt.Equal(*before.ResolvedAt) {
		t.Fatalf("a successor edited the finalised decision: before %+v after %+v", before.Dispute, after.Dispute)
	}
	if len(after.Successors) != 2 || after.Successors[0].SuccessorVersion != 1 || after.Successors[1].OutcomeCode != domain.OutcomePartiallyUpheld {
		t.Fatalf("successors = %+v", after.Successors)
	}
	obAfter, _ := s.GetObligation(ctx, o.ObligationID)
	if obAfter.Status != obBefore.Status || obAfter.RowVersion != obBefore.RowVersion || obAfter.DueDate != obBefore.DueDate {
		t.Fatalf("a successor decision changed the obligation: %+v -> %+v", obBefore.Status, obAfter.Status)
	}
	if got := outboxTypes(t, pool, o.ObligationID); !contains(got, "obligation.dispute_successor_recorded") {
		t.Fatalf("events = %v, want obligation.dispute_successor_recorded", got)
	}
	var histTail string
	_ = pool.QueryRow(bg, `SELECT note FROM obligation_dispute_events WHERE dispute_id=$1 ORDER BY seq DESC LIMIT 1`, d.DisputeID).Scan(&histTail)
	if !strings.Contains(histTail, "successor decision v2") {
		t.Fatalf("history tail = %q", histTail)
	}

	// append-only and decision-locked in the database
	if _, err := pool.Exec(bg, `UPDATE obligation_dispute_successors SET reason='rewritten' WHERE dispute_id=$1`, d.DisputeID); err == nil {
		t.Error("a successor row was updatable")
	}
	if _, err := pool.Exec(bg, `DELETE FROM obligation_dispute_successors WHERE dispute_id=$1`, d.DisputeID); err == nil {
		t.Error("a successor row was deletable")
	}
	if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET outcome_code='REJECTED' WHERE dispute_id=$1`, d.DisputeID); err == nil {
		t.Error("the finalised decision was editable in place")
	}
	// the database also refuses a successor that skips a version or comes from the raiser
	ins := `INSERT INTO obligation_dispute_successors (tenant_id, dispute_id, successor_version, supersedes_version, obligation_id, legal_entity_id, outcome_code, reason,
		resolution_scope, evidence_refs, adjudicator_id, adjudicator_subject, policy_version, decision_date, effective_date, remedy_command_refs)
		VALUES ('tenant-a',$1,$2,$3,$4,'le-us','UPHELD','r','OBLIGATION','["v"]',$5,$5,'p','2026-12-01','2026-12-02','["c"]')`
	if _, err := pool.Exec(bg, ins, d.DisputeID, 4, 3, o.ObligationID, "carol"); err == nil {
		t.Error("database accepted a successor that skips versions")
	}
	if _, err := pool.Exec(bg, ins, d.DisputeID, 3, 2, o.ObligationID, "alice"); err == nil {
		t.Error("database accepted a successor adjudicated by the raiser")
	}
	if _, err := pool.Exec(bg, ins, d.DisputeID, 3, 2, o.ObligationID, "carol"); err != nil {
		t.Errorf("control: a correct successor was refused by the database: %v", err)
	}
}

func TestQ8_ConcurrentCorrections_ExactlyOneWins(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	d, _ := caseInState(t, s, "tenant-a", domain.DisputeResolved)
	zero := 0
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins, conflicts := 0, 0
	var other []error
	start := make(chan struct{})
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, err := s.RecordSuccessorDecision(asActor("tenant-a", fmt.Sprintf("judge-%d", i)), d.DisputeID, successorReq(&zero, domain.OutcomeSettled))
			mu.Lock()
			defer mu.Unlock()
			var vc domain.VersionConflict
			switch {
			case err == nil:
				wins++
			case errors.As(err, &vc):
				conflicts++
			default:
				other = append(other, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if wins != 1 || conflicts != 5 || len(other) != 0 {
		t.Fatalf("wins=%d conflicts=%d other=%v, want 1, 5, none", wins, conflicts, other)
	}
}

// --- historical rows ---------------------------------------------------------------------------------------------------

// migrationHarness applies every migration up to and including upTo to an empty schema, then lets the test apply more.
type migrationHarness struct {
	t    *testing.T
	pool *pgxpool.Pool
	ups  []string
	down map[string]string
}

func newMigrationHarness(t *testing.T) *migrationHarness {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("Skipping Postgres integration test: TEST_DATABASE_URL not set")
	}
	requireThrowawayDatabase(t, dsn)
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	_, _ = pool.Exec(context.Background(), `DROP TABLE IF EXISTS obligation_dispute_withdrawal_reviews, obligation_dispute_remedy_fulfilments, obligation_dispute_successors, obligation_dispute_quarantine_reconciliations, obligation_dispute_quarantine, obligation_dispute_events, obligation_disputes, obligation_evidence, obligations, outbox_events, idempotency_keys CASCADE;`)
	_, filename, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(filename), "../../deployments/migrations")
	ups, _ := filepath.Glob(filepath.Join(dir, "*.up.sql"))
	sort.Strings(ups)
	return &migrationHarness{t: t, pool: pool, ups: ups, down: map[string]string{"dir": dir}}
}

func (m *migrationHarness) applyThrough(prefix string) {
	m.t.Helper()
	for _, f := range m.ups {
		name := filepath.Base(f)
		if name[:6] > prefix {
			break
		}
		m.exec(f)
	}
}

func (m *migrationHarness) exec(path string) error {
	m.t.Helper()
	sql, err := os.ReadFile(path)
	if err != nil {
		m.t.Fatalf("read %s: %v", path, err)
	}
	_, err = m.pool.Exec(context.Background(), string(sql))
	return err
}

func (m *migrationHarness) mustExec(sql string, args ...any) {
	m.t.Helper()
	if _, err := m.pool.Exec(context.Background(), sql, args...); err != nil {
		m.t.Fatalf("%s: %v", strings.Fields(sql)[0], err)
	}
}

func (m *migrationHarness) up(prefix string) error {
	m.t.Helper()
	g, _ := filepath.Glob(filepath.Join(m.down["dir"], prefix+"*.up.sql"))
	if len(g) != 1 {
		m.t.Fatalf("migration %s not found", prefix)
	}
	return m.exec(g[0])
}

func (m *migrationHarness) downMigration(prefix string) error {
	m.t.Helper()
	g, _ := filepath.Glob(filepath.Join(m.down["dir"], prefix+"*.down.sql"))
	if len(g) != 1 {
		m.t.Fatalf("down migration %s not found", prefix)
	}
	return m.exec(g[0])
}

// historicalDisputeData writes the shapes the pre-Q8 service could produce, using only what migrations 000007-000009 allow.
func historicalDisputeData(m *migrationHarness) {
	for _, id := range []string{"o-raised", "o-review", "o-escalated", "o-resolved", "o-resolved-wd", "o-withdrawn", "o-withdrawn-merits", "o-withdrawn-null"} {
		m.mustExec(`INSERT INTO obligations (obligation_id, tenant_id, legal_entity_id, source_type, source_id, title, obligation_type, status, due_date, effective_from, created_by)
			VALUES ($1,'tenant-a','le-us','CONTRACT','ctr-1','t','CONTRACTUAL','ACTIVE','2026-05-01','2026-01-01','drafter-1')`, id)
	}
	raise := func(id, ob string) {
		m.mustExec(`INSERT INTO obligation_disputes (dispute_id, tenant_id, obligation_id, legal_entity_id, status, reason, raised_by, evidence_refs, legacy_origin, originator_subject)
			VALUES ($1,'tenant-a',$2,'le-us','RAISED','r','alice','["v://1"]', FALSE, 'alice')`, id, ob)
		m.mustExec(`INSERT INTO obligation_dispute_events (tenant_id, dispute_id, seq, obligation_id, from_status, to_status, actor_id) VALUES ('tenant-a',$1,1,$2,'','RAISED','alice')`, id, ob)
	}
	for id, ob := range map[string]string{"d-raised": "o-raised", "d-review": "o-review", "d-escalated": "o-escalated", "d-resolved": "o-resolved",
		"d-resolved-wd": "o-resolved-wd", "d-withdrawn": "o-withdrawn", "d-withdrawn-merits": "o-withdrawn-merits", "d-withdrawn-null": "o-withdrawn-null"} {
		raise(id, ob)
	}
	m.mustExec(`UPDATE obligation_disputes SET status='UNDER_REVIEW', review_started_by='bob', reviewer_id='bob', reviewer_subject='bob' WHERE dispute_id='d-review'`)
	m.mustExec(`INSERT INTO obligation_dispute_events (tenant_id, dispute_id, seq, obligation_id, from_status, to_status, actor_id) VALUES ('tenant-a','d-review',2,'o-review','RAISED','UNDER_REVIEW','bob')`)
	m.mustExec(`UPDATE obligation_disputes SET status='ESCALATED', escalated_by='bob', escalation_reason='x' WHERE dispute_id='d-escalated'`)
	res := `, resolved_by='bob', resolved_subject='bob', resolved_at=now(), resolution='decided', resolution_scope='OBLIGATION', policy_version='dp-1'`
	m.mustExec(`UPDATE obligation_disputes SET status='RESOLVED', outcome_code='UPHELD'`+res+` WHERE dispute_id='d-resolved'`)
	m.mustExec(`UPDATE obligation_disputes SET status='RESOLVED', outcome_code='WITHDRAWN'`+res+` WHERE dispute_id='d-resolved-wd'`)
	wd := `, withdrawn_by='alice', withdrawn_at=now(), withdrawal_reason='no longer pursued'`
	m.mustExec(`UPDATE obligation_disputes SET status='WITHDRAWN', outcome_code='WITHDRAWN'`+wd+` WHERE dispute_id='d-withdrawn'`)
	m.mustExec(`UPDATE obligation_disputes SET status='WITHDRAWN', outcome_code='UPHELD'`+wd+` WHERE dispute_id='d-withdrawn-merits'`)
	m.mustExec(`UPDATE obligation_disputes SET status='WITHDRAWN'`+wd+` WHERE dispute_id='d-withdrawn-null'`)
}

func TestQ8_HistoricalRowsMigrate_MappedQuarantinedAndNeverLost(t *testing.T) {
	m := newMigrationHarness(t)
	m.applyThrough("000009")
	historicalDisputeData(m)
	bg := context.Background()
	var before int
	_ = m.pool.QueryRow(bg, `SELECT count(*) FROM obligation_disputes`).Scan(&before)
	var rvBefore int64
	_ = m.pool.QueryRow(bg, `SELECT row_version FROM obligation_disputes WHERE dispute_id='d-resolved'`).Scan(&rvBefore)

	if err := m.up("000010"); err != nil {
		t.Fatalf("000010 up: %v", err)
	}
	var after int
	_ = m.pool.QueryRow(bg, `SELECT count(*) FROM obligation_disputes`).Scan(&after)
	if after != before {
		t.Fatalf("disputes after = %d, before = %d: rows were lost", after, before)
	}
	type row struct {
		status, outcome, recon string
		model                  int
		decisionDate           *string
	}
	read := func(id string) row {
		var r row
		var oc *string
		if err := m.pool.QueryRow(bg, `SELECT status, outcome_code, reconciliation_status, decision_model, TO_CHAR(decision_date,'YYYY-MM-DD') FROM obligation_disputes WHERE dispute_id=$1`, id).
			Scan(&r.status, &oc, &r.recon, &r.model, &r.decisionDate); err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		if oc != nil {
			r.outcome = *oc
		}
		return r
	}
	for id, want := range map[string]row{
		"d-raised":           {status: "OPEN", recon: "NONE", model: 1},
		"d-review":           {status: "IN_REVIEW", recon: "NONE", model: 1},
		"d-escalated":        {status: "ESCALATED", recon: "NONE", model: 1},
		"d-resolved":         {status: "RESOLVED", outcome: "UPHELD", recon: "NONE", model: 1},
		"d-withdrawn":        {status: "WITHDRAWN", outcome: "WITHDRAWN", recon: "NONE", model: 1},
		"d-withdrawn-null":   {status: "WITHDRAWN", outcome: "WITHDRAWN", recon: "NONE", model: 1}, // mapped: a withdrawal's outcome is WITHDRAWN
		"d-resolved-wd":      {status: "RESOLVED", outcome: "WITHDRAWN", recon: "QUARANTINED", model: 1},
		"d-withdrawn-merits": {status: "WITHDRAWN", outcome: "UPHELD", recon: "QUARANTINED", model: 1},
	} {
		got := read(id)
		if got.status != want.status || got.outcome != want.outcome || got.recon != want.recon || got.model != want.model || got.decisionDate != nil {
			t.Errorf("%s = %+v, want %+v (and no invented decision date)", id, got, want)
		}
	}
	var q int
	_ = m.pool.QueryRow(bg, `SELECT count(*) FROM obligation_dispute_quarantine`).Scan(&q)
	var snap string
	_ = m.pool.QueryRow(bg, `SELECT row_snapshot->>'outcome_code' FROM obligation_dispute_quarantine WHERE dispute_id='d-resolved-wd'`).Scan(&snap)
	if q != 2 || snap != "WITHDRAWN" {
		t.Fatalf("quarantine rows = %d, snapshot outcome = %q; want 2 and the original value preserved", q, snap)
	}
	// the data that was already decided keeps its row_version and facts (the guard was lifted for the mapping, not used)
	var rvAfter int64
	_ = m.pool.QueryRow(bg, `SELECT row_version FROM obligation_disputes WHERE dispute_id='d-resolved'`).Scan(&rvAfter)
	if rvAfter != rvBefore {
		t.Fatalf("closed case row_version %d -> %d", rvBefore, rvAfter)
	}
	// history keeps the names it was written with, and the service reads them under the directive's names
	var hist string
	_ = m.pool.QueryRow(bg, `SELECT to_status FROM obligation_dispute_events WHERE dispute_id='d-review' AND seq=2`).Scan(&hist)
	if hist != "UNDER_REVIEW" {
		t.Fatalf("append-only history was rewritten: %q", hist)
	}
	// the service reads the reconciliation records of a case, so it needs 000012 as well
	if err := m.up("000012"); err != nil {
		t.Fatalf("000012 up: %v", err)
	}
	// and 000016, the withdrawal hold-check column the service now reads
	if err := m.up("000016"); err != nil {
		t.Fatalf("000016 up: %v", err)
	}
	// and 000011 + 000015 (containment tables) and 000017 (withdrawal reviews, urgent flag, remedy fulfilments)
	for _, p := range []string{"000011", "000015", "000017", "000018"} {
		if err := m.up(p); err != nil {
			t.Fatalf("%s up: %v", p, err)
		}
	}
	s := store.NewPgStore(m.pool)
	detail, err := s.GetDispute(tenantCtx("tenant-a"), "d-review")
	if err != nil || detail.Status != domain.DisputeInReview || len(detail.History) != 2 || detail.History[0].ToStatus != "OPEN" || detail.History[1].ToStatus != "IN_REVIEW" || detail.History[1].FromStatus != "OPEN" {
		t.Fatalf("detail = %+v, %v", detail, err)
	}
	// a migrated open case still holds its occurrence, and the old decision model is flagged, not rewritten
	if _, err := s.RaiseDispute(asActor("tenant-a", "carol"), "o-review", raiseReq()); !errors.Is(err, domain.ErrDisputeOpen) {
		t.Fatalf("second case on a migrated open case = %v, want ErrDisputeOpen", err)
	}
	if detail, _ := s.GetDispute(tenantCtx("tenant-a"), "d-resolved"); detail.DecisionModel != 1 || detail.DecisionDate != nil {
		t.Fatalf("pre-Q8 decision = %+v", detail.Dispute)
	}
	// a migrated case can finish its life under the new rules
	if _, err := s.ResolveDispute(asActor("tenant-a", "bob"), "d-review", resolveWith(domain.OutcomeSettled)); err != nil {
		t.Fatalf("resolve a migrated case: %v", err)
	}
	// down is refused while it would lose the quarantine record or successor data
	if err := m.downMigration("000010"); err == nil || !strings.Contains(err.Error(), "000010 down refused") {
		t.Fatalf("down with quarantined rows = %v, want a refusal", err)
	}
	var still int
	_ = m.pool.QueryRow(bg, `SELECT count(*) FROM obligation_dispute_quarantine`).Scan(&still)
	if still != 2 {
		t.Fatalf("a refused down migration changed data: quarantine rows = %d", still)
	}
	// 000010 is idempotent to re-run on migrated data
	if err := m.up("000010"); err != nil {
		t.Fatalf("000010 re-run: %v", err)
	}
}

func TestQ8_DownMigrationMapsBackLosslesslyWhenNothingWouldBeLost(t *testing.T) {
	m := newMigrationHarness(t)
	m.applyThrough("000009")
	for _, id := range []string{"o-1", "o-2"} {
		m.mustExec(`INSERT INTO obligations (obligation_id, tenant_id, legal_entity_id, source_type, source_id, title, obligation_type, status, due_date, effective_from, created_by)
			VALUES ($1,'tenant-a','le-us','CONTRACT','ctr-1','t','CONTRACTUAL','ACTIVE','2026-05-01','2026-01-01','drafter-1')`, id)
	}
	m.mustExec(`INSERT INTO obligation_disputes (dispute_id, tenant_id, obligation_id, legal_entity_id, status, reason, raised_by, legacy_origin) VALUES ('d-1','tenant-a','o-1','le-us','RAISED','r','alice',FALSE)`)
	m.mustExec(`INSERT INTO obligation_disputes (dispute_id, tenant_id, obligation_id, legal_entity_id, status, reason, raised_by, legacy_origin) VALUES ('d-2','tenant-a','o-2','le-us','RAISED','r','alice',FALSE)`)
	m.mustExec(`UPDATE obligation_disputes SET status='UNDER_REVIEW', reviewer_id='bob', review_started_by='bob' WHERE dispute_id='d-2'`)
	if err := m.up("000010"); err != nil {
		t.Fatalf("up: %v", err)
	}
	var st1, st2 string
	_ = m.pool.QueryRow(context.Background(), `SELECT status FROM obligation_disputes WHERE dispute_id='d-1'`).Scan(&st1)
	_ = m.pool.QueryRow(context.Background(), `SELECT status FROM obligation_disputes WHERE dispute_id='d-2'`).Scan(&st2)
	if st1 != "OPEN" || st2 != "IN_REVIEW" {
		t.Fatalf("after up: %s, %s", st1, st2)
	}
	if err := m.downMigration("000010"); err != nil {
		t.Fatalf("down with nothing to lose: %v", err)
	}
	_ = m.pool.QueryRow(context.Background(), `SELECT status FROM obligation_disputes WHERE dispute_id='d-1'`).Scan(&st1)
	_ = m.pool.QueryRow(context.Background(), `SELECT status FROM obligation_disputes WHERE dispute_id='d-2'`).Scan(&st2)
	if st1 != "RAISED" || st2 != "UNDER_REVIEW" {
		t.Fatalf("after down: %s, %s", st1, st2)
	}
	if err := m.up("000010"); err != nil {
		t.Fatalf("forward again after down: %v", err)
	}
	// the service reads the quarantine and withdrawal hold-check columns added by 000012 and 000016
	for _, p := range []string{"000012", "000016", "000011", "000015", "000017", "000018"} {
		if err := m.up(p); err != nil {
			t.Fatalf("%s up: %v", p, err)
		}
	}
	// a decision recorded under the Q8 rules (dates, itemised scope, successors) blocks the down migration
	s := store.NewPgStore(m.pool)
	if _, err := s.StartDisputeReview(asActor("tenant-a", "bob"), "d-1", domain.StartDisputeReviewRequest{}); err != nil {
		t.Fatalf("review: %v", err)
	}
	if _, err := s.ResolveDispute(asActor("tenant-a", "bob"), "d-1", resolveWith(domain.OutcomeRejected)); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if err := m.downMigration("000010"); err == nil || !strings.Contains(err.Error(), "000010 down refused") {
		t.Fatalf("down with Q8 decision data = %v, want a refusal", err)
	}
}
