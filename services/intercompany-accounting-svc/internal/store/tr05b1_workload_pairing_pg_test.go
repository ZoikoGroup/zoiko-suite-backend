package store_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/google/uuid"

	"zoiko.io/intercompany-accounting-svc/internal/domain"
)

// TR-05b1 (SPEC_DEVIATIONS B19): a pair records the workload that created it, written once, against a real Postgres,
// migration 000014.

func (e *tr05d2Env) workloadPair(t *testing.T, workloadName string) *domain.IntercompanyEntry {
	t.Helper()
	entry := newTestEntry(e.tenant, uuid.NewString())
	entry.CreatedByWorkload = &workloadName
	if _, err := e.s.CreateEntry(e.ctx, entry, "sa-treasury", "c-wl"); err != nil {
		t.Fatal(err)
	}
	got, err := e.s.GetEntry(e.ctx, entry.IntercompanyEntryID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestTR05b1APairRecordsTheWorkloadThatCreatedIt(t *testing.T) {
	e := newTR05d2Env(t)
	wl := e.workloadPair(t, "treasury-svc")
	if wl.CreatedByWorkload == nil || *wl.CreatedByWorkload != "treasury-svc" {
		t.Fatalf("workload pair: %+v", wl.CreatedByWorkload)
	}
	person := e.pair(t, false)
	if person.CreatedByWorkload != nil {
		t.Fatalf("a person's pair names no workload: %v", *person.CreatedByWorkload)
	}
	// The replay of a workload's pair returns it with its writer.
	again := newTestEntry(e.tenant, wl.SourceJournalID)
	created, err := e.s.CreateEntry(e.ctx, again, "sa-treasury", "c-wl-2")
	if err != nil || created || again.CreatedByWorkload == nil || *again.CreatedByWorkload != "treasury-svc" {
		t.Fatalf("replay: %v %v %+v", created, err, again.CreatedByWorkload)
	}
	// The pair's status still moves; its writer does not.
	tj := uuid.NewString()
	wl.TargetJournalID, wl.MatchStatus = &tj, domain.MatchStatusMatched
	if _, err := e.s.UpdateMatch(e.ctx, wl, testAttempt(wl), "match-"+wl.IntercompanyEntryID, "matcher", "c1"); err != nil {
		t.Fatalf("a matched workload pair: %v", err)
	}
	ctx := context.Background()
	for what, q := range map[string]string{
		"dropping the workload":   `UPDATE intercompany_entries SET created_by_workload = NULL WHERE intercompany_entry_id = $1`,
		"another workload":        `UPDATE intercompany_entries SET created_by_workload = 'payments-svc' WHERE intercompany_entry_id = $1`,
		"a person's pair claimed": `UPDATE intercompany_entries SET created_by_workload = 'treasury-svc' WHERE intercompany_entry_id = $1`,
	} {
		id := wl.IntercompanyEntryID
		if what == "a person's pair claimed" {
			id = person.IntercompanyEntryID
		}
		if _, err := e.pool.Exec(ctx, q, id); err == nil || !strings.Contains(err.Error(), "written once") {
			t.Fatalf("%s: %v", what, err)
		}
	}
	for _, bad := range []string{" ", " treasury-svc", ""} {
		entry := newTestEntry(e.tenant, uuid.NewString())
		b := bad
		entry.CreatedByWorkload = &b
		if _, err := e.s.CreateEntry(e.ctx, entry, "sa", "c"); err == nil || !strings.Contains(err.Error(), "chk_intercompany_entry_workload") {
			t.Fatalf("workload %q: %v", bad, err)
		}
	}
}

// 000014 down is refused once a workload created a pair, also as the table's owner; with only people's pairs it runs,
// and up again keeps the pairs created in between.
func TestTR05b1MigrationRollback(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	down, err := os.ReadFile(filepath.Join(filepath.Dir(file), "../../deployments/migrations/000014_entry_created_by_workload.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	e := newTR05d2Env(t)
	e.workloadPair(t, "treasury-svc")
	if _, err := e.pool.Exec(ctx, string(down)); err == nil || !strings.Contains(err.Error(), "cannot roll back 000014: 1 intercompany pair") {
		t.Fatalf("down with a workload's pair: %v", err)
	}
	conn, err := e.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	for _, q := range []string{
		`DO $$ BEGIN CREATE ROLE tr05b1_ic_owner NOSUPERUSER NOBYPASSRLS; EXCEPTION WHEN duplicate_object THEN NULL; END $$`,
		`ALTER TABLE intercompany_entries OWNER TO tr05b1_ic_owner`, `ALTER TABLE intercompany_entries FORCE ROW LEVEL SECURITY`,
		`SET ROLE tr05b1_ic_owner`,
	} {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := conn.Exec(ctx, string(down)); err == nil || !strings.Contains(err.Error(), "cannot roll back 000014: 1 intercompany pair") {
		t.Fatalf("down as the table's owner under FORCE row security: %v", err)
	}
	if _, err := conn.Exec(ctx, `RESET ROLE`); err != nil {
		t.Fatal(err)
	}
	var force bool
	if err := e.pool.QueryRow(ctx, `SELECT relforcerowsecurity FROM pg_class WHERE relname = 'intercompany_entries'`).Scan(&force); err != nil || !force {
		t.Fatalf("the refusal lost FORCE row level security: %v %v", force, err)
	}

	f := newTR05d2Env(t)
	f.pair(t, false)
	if _, err := f.pool.Exec(ctx, `ALTER TABLE intercompany_entries FORCE ROW LEVEL SECURITY`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, string(down)); err != nil {
		t.Fatalf("down with only people's pairs: %v", err)
	}
	if err := f.pool.QueryRow(ctx, `SELECT relforcerowsecurity FROM pg_class WHERE relname = 'intercompany_entries'`).Scan(&force); err != nil || !force {
		t.Fatalf("a successful down lost FORCE row level security: %v %v", force, err)
	}
	if n := f.count(t, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'intercompany_entries' AND column_name = 'created_by_workload'`); n != 0 {
		t.Fatalf("down left the column")
	}
	legacy := uuid.NewString()
	if _, err := f.pool.Exec(ctx, `INSERT INTO intercompany_entries (intercompany_entry_id, tenant_id, source_legal_entity_id, target_legal_entity_id, source_journal_id, amount, currency_code, counterparty_amount, counterparty_currency_code, match_status, created_at, updated_at)
		VALUES ($1, $2, 'le-us', 'le-uk', $3, 1, 'USD', 1, 'USD', 'UNMATCHED', now(), now())`, legacy, f.tenant, uuid.NewString()); err != nil {
		t.Fatalf("a pair created while 000014 is down: %v", err)
	}
	applyMigrations(t, f.pool, "000014_entry_created_by_workload.up.sql")
	got, err := f.s.GetEntry(f.ctx, legacy)
	if err != nil || got.CreatedByWorkload != nil {
		t.Fatalf("the legacy pair after up: %v %+v", err, got)
	}
}
