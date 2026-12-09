//go:build integration

package store_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/workforce-console-svc/internal/domain"
	"zoiko.io/workforce-console-svc/internal/middleware"
	"zoiko.io/workforce-console-svc/internal/store"
)

// Run: go test -tags=integration -count=1 -timeout=400s ./internal/store/
//
// The store is exercised through an unprivileged role. A superuser bypasses
// row level security even when it is FORCEd, so a test run as one would pass
// whether or not tenant isolation worked.
var appDSN, adminDSN string

func TestMain(m *testing.M) {
	if adminDSN = os.Getenv("TEST_DATABASE_URL"); adminDSN != "" {
		appDSN = os.Getenv("TEST_APP_DATABASE_URL")
		os.Exit(m.Run())
	}
	port := uint32(18601 + uint32(os.Getpid()%499))
	runtime, err := os.MkdirTemp("", "workforce-pg-")
	if err != nil {
		fmt.Println("temp dir:", err)
		os.Exit(1)
	}
	pg := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		RuntimePath(runtime).Version(embeddedpostgres.V16).Port(port).
		Database("workforce_test").Username("postgres").Password("postgres"))
	if err := pg.Start(); err != nil {
		fmt.Println("failed to start embedded postgres:", err)
		os.Exit(1)
	}
	adminDSN = fmt.Sprintf("postgres://postgres:postgres@localhost:%d/workforce_test?sslmode=disable", port)
	appDSN = fmt.Sprintf("postgres://wf_app:wf_app@localhost:%d/workforce_test?sslmode=disable", port)
	code := m.Run()
	_ = pg.Stop()
	_ = os.RemoveAll(runtime)
	os.Exit(code)
}

func setup(t *testing.T) (*store.PgStore, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	for _, stmt := range []string{
		`DROP TABLE IF EXISTS workforce_notifications, workforce_console_outbox, workforce_handoff_receipts, workforce_handoffs, workforce_decision_receipts, workforce_actions CASCADE`,
		`DROP FUNCTION IF EXISTS workforce_handoff_receipts_immutable() CASCADE`,
		`DROP FUNCTION IF EXISTS workforce_receipts_immutable() CASCADE`,
	} {
		if _, err := admin.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	files, _ := filepath.Glob("../../deployments/migrations/*.up.sql")
	sort.Strings(files)
	if len(files) == 0 {
		t.Fatal("no migrations found")
	}
	for _, f := range files {
		sql, _ := os.ReadFile(f)
		if _, err := admin.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("migration %s: %v", filepath.Base(f), err)
		}
	}
	_, _ = admin.Exec(ctx, `DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname='wf_app')
		THEN CREATE ROLE wf_app LOGIN PASSWORD 'wf_app' NOSUPERUSER NOBYPASSRLS; END IF; END $$`)
	for _, g := range []string{
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO wf_app`,
		`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO wf_app`,
	} {
		if _, err := admin.Exec(ctx, g); err != nil {
			t.Fatal(err)
		}
	}
	app, err := pgxpool.New(ctx, appDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	return store.New(app), app
}

func tctx(tenant string) context.Context {
	return middleware.WithTenant(context.Background(), tenant)
}

var seq int

func newAction(entity, typ, ref string, assigned string, due *time.Time) *domain.Action {
	a := &domain.Action{
		ActionID: uuid.NewString(), LegalEntityID: entity, ActionType: domain.ActionType(typ),
		SourceService: "leave-absence-svc", SourceRef: ref, Title: "Leave approval", OwnerRole: "Line manager",
		DueAt: due, Timezone: "UTC", PrivacyClass: domain.PrivacyInternal,
	}
	if assigned != "" {
		a.AssignedTo = &assigned
	}
	return a
}

func meta(actor string) store.Meta {
	seq++
	return store.Meta{Actor: actor, CorrelationID: uuid.NewString(), IdempotencyKey: fmt.Sprintf("key-%d-%s", seq, uuid.NewString())}
}

func mustRegister(t *testing.T, s *store.PgStore, tenant string, a *domain.Action) *domain.Action {
	t.Helper()
	if _, err := s.RegisterAction(tctx(tenant), a, meta("seed")); err != nil {
		t.Fatal(err)
	}
	return a
}

func receiptCount(t *testing.T, s *store.PgStore, tenant, id string) int {
	t.Helper()
	r, _, err := s.ListReceipts(tctx(tenant), id, 0, 200)
	if err != nil {
		t.Fatal(err)
	}
	return len(r)
}

func TestRegisterIsIdempotentOnSource(t *testing.T) {
	s, _ := setup(t)
	a := newAction("E1", "LEAVE", "req-1", "", nil)
	created, err := s.RegisterAction(tctx("T1"), a, meta("seed"))
	if err != nil || !created {
		t.Fatalf("first register: created=%v err=%v", created, err)
	}
	again := newAction("E1", "LEAVE", "req-1", "", nil)
	created, err = s.RegisterAction(tctx("T1"), again, meta("seed"))
	if err != nil || created {
		t.Fatalf("repeat register: created=%v err=%v", created, err)
	}
	if again.ActionID != a.ActionID {
		t.Fatal("repeat must resolve to the original action")
	}
	if n := receiptCount(t, s, "T1", a.ActionID); n != 1 {
		t.Fatalf("one registration receipt expected, got %d", n)
	}
}

func TestLifecycleWithSeparationOfDuties(t *testing.T) {
	s, _ := setup(t)
	a := mustRegister(t, s, "T1", newAction("E1", "ONBOARDING", "emp-1", "ann", nil))
	ctx := tctx("T1")

	if _, err := s.Transition(ctx, a.ActionID, domain.TransitionRequest{ExpectedVersion: 1, NextState: domain.StateInProgress}, meta("bob")); err != domain.ErrNotAssigned {
		t.Fatalf("a non-assignee must not start it: %v", err)
	}
	res, err := s.Transition(ctx, a.ActionID, domain.TransitionRequest{ExpectedVersion: 1, NextState: domain.StateInProgress}, meta("ann"))
	if err != nil || res.Action.State != domain.StateInProgress || res.Action.RowVersion != 2 {
		t.Fatalf("start: %+v %v", res, err)
	}
	if _, err := s.Transition(ctx, a.ActionID, domain.TransitionRequest{ExpectedVersion: 2, NextState: domain.StateWaitingReview}, meta("ann")); err != domain.ErrEvidenceRequired {
		t.Fatalf("submitting without evidence: %v", err)
	}
	res, err = s.Transition(ctx, a.ActionID, domain.TransitionRequest{ExpectedVersion: 2, NextState: domain.StateWaitingReview, EvidenceRef: "vault:doc-1"}, meta("ann"))
	if err != nil || res.Action.State != domain.StateWaitingReview || len(res.Action.EvidenceRefs) != 1 {
		t.Fatalf("submit: %+v %v", res, err)
	}
	if _, err := s.Transition(ctx, a.ActionID, domain.TransitionRequest{ExpectedVersion: 3, NextState: domain.StateCompleted, Reason: "looks fine"}, meta("ann")); err != domain.ErrSeparationOfDuties {
		t.Fatalf("the submitter must not verify their own work: %v", err)
	}
	res, err = s.Transition(ctx, a.ActionID, domain.TransitionRequest{ExpectedVersion: 3, NextState: domain.StateCompleted, Reason: "verified against vault"}, meta("bob"))
	if err != nil || res.Action.State != domain.StateCompleted {
		t.Fatalf("independent completion: %+v %v", res, err)
	}
	// Registered + start + submit + complete; refusals write nothing.
	if n := receiptCount(t, s, "T1", a.ActionID); n != 4 {
		t.Fatalf("expected 4 receipts, got %d", n)
	}
	if _, err := s.Transition(ctx, a.ActionID, domain.TransitionRequest{ExpectedVersion: 4, NextState: domain.StateInProgress, Reason: "reopen"}, meta("bob")); err != domain.ErrTerminal {
		t.Fatalf("a completed action is final: %v", err)
	}
}

func TestVersionConflictDoesNotOverwrite(t *testing.T) { // AT-12
	s, _ := setup(t)
	a := mustRegister(t, s, "T1", newAction("E1", "HR_CASE", "case-1", "ann", nil))
	ctx := tctx("T1")
	if _, err := s.Transition(ctx, a.ActionID, domain.TransitionRequest{ExpectedVersion: 1, NextState: domain.StateInProgress}, meta("ann")); err != nil {
		t.Fatal(err)
	}
	before := receiptCount(t, s, "T1", a.ActionID)
	_, err := s.Transition(ctx, a.ActionID, domain.TransitionRequest{ExpectedVersion: 1, NextState: domain.StateCancelled, Reason: "stale client"}, meta("ann"))
	if err != domain.ErrVersionConflict {
		t.Fatalf("stale version must conflict: %v", err)
	}
	got, _ := s.GetAction(ctx, a.ActionID)
	if got.State != domain.StateInProgress || got.RowVersion != 2 {
		t.Fatalf("the concurrent update was overwritten: %+v", got)
	}
	if receiptCount(t, s, "T1", a.ActionID) != before {
		t.Fatal("a refused command must not write a receipt")
	}
}

func TestIdempotentReplay(t *testing.T) { // AT-13
	s, _ := setup(t)
	a := mustRegister(t, s, "T1", newAction("E1", "LEAVE", "r1", "ann", nil))
	b := mustRegister(t, s, "T1", newAction("E1", "LEAVE", "r2", "ann", nil))
	ctx := tctx("T1")
	m := store.Meta{Actor: "ann", CorrelationID: "c1", IdempotencyKey: "same-key"}
	first, err := s.Transition(ctx, a.ActionID, domain.TransitionRequest{ExpectedVersion: 1, NextState: domain.StateInProgress}, m)
	if err != nil || first.Replayed {
		t.Fatalf("first: %+v %v", first, err)
	}
	again, err := s.Transition(ctx, a.ActionID, domain.TransitionRequest{ExpectedVersion: 1, NextState: domain.StateInProgress}, m)
	if err != nil || !again.Replayed || again.Receipt.ReceiptID != first.Receipt.ReceiptID {
		t.Fatalf("replay must return the original receipt: %+v %v", again, err)
	}
	if n := receiptCount(t, s, "T1", a.ActionID); n != 2 {
		t.Fatalf("one registration + one transition expected, got %d", n)
	}
	if _, err := s.Transition(ctx, b.ActionID, domain.TransitionRequest{ExpectedVersion: 1, NextState: domain.StateInProgress}, m); err != domain.ErrIdempotencyReuse {
		t.Fatalf("a key reused on another action must be refused: %v", err)
	}
}

func TestReceiptsAreAppendOnly(t *testing.T) { // AT-22
	s, app := setup(t)
	a := mustRegister(t, s, "T1", newAction("E1", "LEAVE", "r1", "", nil))
	ctx := context.Background()
	// Inside the tenant, so row level security admits the rows and it is the
	// trigger, not the policy, that has to refuse.
	for _, stmt := range []string{
		`UPDATE workforce_decision_receipts SET reason = 'edited'`,
		`DELETE FROM workforce_decision_receipts`,
	} {
		tx, err := app.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', 'T1', true)"); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, stmt); err == nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("%q must be refused", stmt)
		}
		_ = tx.Rollback(ctx)
	}
	if _, err := app.Exec(ctx, `TRUNCATE workforce_decision_receipts`); err == nil {
		t.Fatal("TRUNCATE must be refused")
	}
	if receiptCount(t, s, "T1", a.ActionID) != 1 {
		t.Fatal("the receipt must survive")
	}
}

func TestTenantIsolation(t *testing.T) { // AT-01
	s, _ := setup(t)
	a := mustRegister(t, s, "T1", newAction("E1", "LEAVE", "r1", "", nil))
	if _, err := s.GetAction(tctx("T2"), a.ActionID); err != domain.ErrNotFound {
		t.Fatalf("another tenant must not see the action: %v", err)
	}
	items, _, total, err := s.ListActions(tctx("T2"), store.ListFilter{EntityID: "E1"})
	if err != nil || len(items) != 0 || total != 0 {
		t.Fatalf("another tenant's list must be empty: %d %d %v", len(items), total, err)
	}
	if _, err := s.Transition(tctx("T2"), a.ActionID, domain.TransitionRequest{ExpectedVersion: 1, NextState: domain.StateCancelled, Reason: "x"}, meta("eve")); err != domain.ErrNotFound {
		t.Fatalf("another tenant must not change the action: %v", err)
	}
	rows, _ := s.Summary(tctx("T2"), []string{"E1"})
	if len(rows) != 0 {
		t.Fatal("another tenant's summary must be empty")
	}
}

func TestKeysetPagination(t *testing.T) {
	s, _ := setup(t)
	base := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		d := base.AddDate(0, 0, i)
		mustRegister(t, s, "T1", newAction("E1", "LEAVE", fmt.Sprintf("dated-%d", i), "", &d))
	}
	mustRegister(t, s, "T1", newAction("E1", "LEAVE", "undated-a", "", nil))
	mustRegister(t, s, "T1", newAction("E1", "LEAVE", "undated-b", "", nil))
	mustRegister(t, s, "T1", newAction("E2", "LEAVE", "other-entity", "", nil))

	var seen []string
	cursor := ""
	for page := 0; page < 10; page++ {
		items, next, total, err := s.ListActions(tctx("T1"), store.ListFilter{EntityID: "E1", Limit: 3, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		if total != 7 {
			t.Fatalf("total counts every match, not the page: %d", total)
		}
		for _, it := range items {
			seen = append(seen, it.SourceRef)
		}
		if next == "" {
			break
		}
		cursor = next
	}
	if len(seen) != 7 {
		t.Fatalf("every action once, got %v", seen)
	}
	uniq := map[string]bool{}
	for _, r := range seen {
		if uniq[r] {
			t.Fatalf("duplicate across pages: %s", r)
		}
		uniq[r] = true
	}
	for i := 0; i < 5; i++ {
		if seen[i] != fmt.Sprintf("dated-%d", i) {
			t.Fatalf("dated actions come first, by due date: %v", seen)
		}
	}
	if _, _, _, err := s.ListActions(tctx("T1"), store.ListFilter{EntityID: "E1", Cursor: "garbage"}); err != store.ErrInvalidCursor {
		t.Fatalf("a bad cursor is refused: %v", err)
	}
}

func TestOverdueIsDerivedInTheActionsZone(t *testing.T) { // AT-15
	s, _ := setup(t)
	past := time.Now().UTC().AddDate(0, 0, -3)
	future := time.Now().UTC().AddDate(0, 0, 3)
	od := mustRegister(t, s, "T1", newAction("E1", "LEAVE", "past", "", &past))
	mustRegister(t, s, "T1", newAction("E1", "LEAVE", "future", "", &future))
	done := newAction("E1", "LEAVE", "done", "ann", &past)
	mustRegister(t, s, "T1", done)
	ctx := tctx("T1")
	for _, st := range []domain.State{domain.StateInProgress} {
		if _, err := s.Transition(ctx, done.ActionID, domain.TransitionRequest{ExpectedVersion: 1, NextState: st}, meta("ann")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Transition(ctx, done.ActionID, domain.TransitionRequest{ExpectedVersion: 2, NextState: domain.StateCancelled, Reason: "withdrawn"}, meta("ann")); err != nil {
		t.Fatal(err)
	}
	items, _, total, err := s.ListActions(ctx, store.ListFilter{EntityID: "E1", DueWindow: "overdue"})
	if err != nil || total != 1 || len(items) != 1 || items[0].ActionID != od.ActionID {
		t.Fatalf("only the open past-due action is overdue: %d %v", total, err)
	}
	if !items[0].Overdue || items[0].State != domain.StateOpen {
		t.Fatal("overdue is a flag; the business state stays OPEN")
	}
	rows, _ := s.Summary(ctx, []string{"E1"})
	over := 0
	for _, r := range rows {
		over += r.Overdue
	}
	if over != 1 {
		t.Fatalf("summary overdue count: %d", over)
	}
	// The same calendar instant is a different date in different zones.
	d := time.Now().UTC().Add(-30 * time.Hour)
	odd := newAction("E1", "LEAVE", "tz", "", &d)
	odd.Timezone = "Pacific/Kiritimati" // UTC+14: already two calendar days later
	mustRegister(t, s, "T1", odd)
	got, _ := s.GetAction(ctx, odd.ActionID)
	if !got.Overdue {
		t.Fatal("overdue must be judged on the calendar date in the action's zone")
	}
}

func TestEventsAreWrittenWithTheChangeAndRelayedOnce(t *testing.T) {
	s, _ := setup(t)
	a := mustRegister(t, s, "T1", newAction("E1", "LEAVE", "r1", "ann", nil))
	if _, err := s.Transition(tctx("T1"), a.ActionID, domain.TransitionRequest{ExpectedVersion: 1, NextState: domain.StateInProgress}, meta("ann")); err != nil {
		t.Fatal(err)
	}
	// A refused command writes no event.
	_, _ = s.Transition(tctx("T1"), a.ActionID, domain.TransitionRequest{ExpectedVersion: 1, NextState: domain.StateCancelled, Reason: "stale"}, meta("ann"))

	var got []store.OutboxRecord
	if err := s.ClaimOutbox(context.Background(), 50, func(r []store.OutboxRecord) error { got = r; return nil }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].EventType != "workforce.action.registered" || got[1].EventType != "workforce.action.transitioned" {
		t.Fatalf("expected registered + transitioned, got %d: %+v", len(got), got)
	}
	if got[0].Key != a.ActionID {
		t.Fatal("events are keyed by action id")
	}
	var again []store.OutboxRecord
	_ = s.ClaimOutbox(context.Background(), 50, func(r []store.OutboxRecord) error { again = r; return nil })
	if len(again) != 0 {
		t.Fatal("published events must not be claimed twice")
	}
}

func TestFailedPublishKeepsEvents(t *testing.T) {
	s, _ := setup(t)
	mustRegister(t, s, "T1", newAction("E1", "LEAVE", "r1", "", nil))
	err := s.ClaimOutbox(context.Background(), 50, func([]store.OutboxRecord) error { return fmt.Errorf("broker down") })
	if err == nil {
		t.Fatal("the failure must surface")
	}
	var again []store.OutboxRecord
	_ = s.ClaimOutbox(context.Background(), 50, func(r []store.OutboxRecord) error { again = r; return nil })
	if len(again) != 1 {
		t.Fatal("an undelivered event must stay for the next drain")
	}
}

func TestAssignIsVersionedAndReceipted(t *testing.T) {
	s, _ := setup(t)
	a := mustRegister(t, s, "T1", newAction("E1", "ONBOARDING", "emp-1", "", nil))
	ctx := tctx("T1")
	res, err := s.Assign(ctx, a.ActionID, domain.AssignRequest{ExpectedVersion: 1, AssignedTo: "ann"}, meta("lead"))
	if err != nil || res.Action.RowVersion != 2 || *res.Action.AssignedTo != "ann" || res.Action.State != domain.StateOpen {
		t.Fatalf("assign: %+v %v", res, err)
	}
	if _, err := s.Assign(ctx, a.ActionID, domain.AssignRequest{ExpectedVersion: 1, AssignedTo: "bob"}, meta("lead")); err != domain.ErrVersionConflict {
		t.Fatalf("a stale assignment conflicts: %v", err)
	}
	if res.Receipt.Kind != domain.ReceiptAssigned {
		t.Fatal("assignment is receipted")
	}
}
