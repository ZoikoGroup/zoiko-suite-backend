//go:build integration

package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/general-ledger-svc/internal/domain"
)

// Tracker TR-05d4b (CTO directive ZS-FIN-CTO-003 Q12; SPEC_DEVIATIONS B35; migration 000045) on REAL Postgres, as the
// ordinary role with row-level security in force: the person accountable for a correction is recorded apart from the
// principal that created it, and the workload that did.

// workloadCorrection posts a correction through the store as treasury-svc's workload identity would, naming actor.
func (e *tr05dEnv) workloadCorrection(t *testing.T, src, workloadName, principal, actor, amount string) (string, error) {
	t.Helper()
	reason := "transfer returned"
	h := &domain.JournalHeader{JournalID: uuid.NewString(), TenantID: e.tenant, LegalEntityID: e.entity, FiscalPeriod: "2026-03",
		Status: domain.JournalStatusFinalized, JournalType: domain.JournalTypeAdjustment, CurrencyCode: "GBP",
		TransactionDate: domain.NewDate(2026, 3, 15), PostingDate: domain.NewDate(2026, 3, 15), CreatedByPrincipalID: principal,
		CorrelationID: "posting-correction:" + src, CorrectionOfJournalID: &e.journal, ReversalReason: &reason,
		ApprovalStatus: domain.ApprovalStatusPosted}
	id, _, err := e.pg.PostCorrectionJournal(e.ctx(), e.tenant, h, &domain.JournalCorrection{CorrectsJournalID: e.journal,
		CorrectionType: domain.CorrectionTypeAdjustment, CorrectionReason: reason, EvidenceRef: "ev-" + src, SourceEventID: src,
		CreatedByPrincipalID: principal, AccountableActorID: actor, CreatedByWorkload: workloadName},
		func(orig *domain.JournalHeader, lines []domain.JournalLine, corrected map[string]domain.Amount) ([]domain.JournalLine, []domain.CorrectionAllocation, error) {
			return domain.PlanCorrection(orig, lines, corrected, e.entity, "GBP", domain.NewDate(2026, 3, 15),
				&domain.PostingCorrection{CorrectionType: domain.CorrectionTypeAdjustment},
				[]domain.CorrectionLine{{CorrectsLineID: e.cshLine, DebitAmount: domain.MustAmount(amount)}, {CorrectsLineID: e.recLine, CreditAmount: domain.MustAmount(amount)}})
		})
	return id, err
}

func TestTR05d4bTheAccountablePersonIsRecordedApart(t *testing.T) {
	e := tr05dSetup(t)

	// A person (here the interim forwarded identity) posting a correction is its accountable actor.
	st, b := e.correct(e.body("person-1", e.journal, domain.CorrectionTypeAdjustment, tr05dDr(e.cshLine, "10.00"), tr05dCr(e.recLine, "10.00")))
	if st != 201 {
		t.Fatalf("person: %d %v", st, b)
	}
	byPerson := b["journal_id"].(string)
	// treasury-svc under its own identity, on behalf of the person who pressed "correct".
	byWorkload, err := e.workloadCorrection(t, "treasury-return:r-1", "treasury-svc", "sa-treasury", "person-who-pressed", "20.00")
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{byPerson: "treasury-svc|treasury-svc|-", byWorkload: "sa-treasury|person-who-pressed|treasury-svc"} {
		if got := e.scalar(t, `SELECT concat_ws('|', created_by_principal_id, accountable_actor_id, COALESCE(created_by_workload, '-')) FROM journal_corrections WHERE correction_journal_id = $1`, id); got != want {
			t.Fatalf("%s: %s, want %s", id, got, want)
		}
	}

	// The read and the event say the same.
	_, out := e.call("GET", "/v1/journals/"+e.journal+"/corrections", e.tenant, "auditor", nil)
	got := map[string]string{}
	for _, c := range out["corrections"].([]any) {
		m := c.(map[string]any)
		w, _ := m["created_by_workload"].(string)
		got[m["correction_journal_id"].(string)] = m["accountable_actor_id"].(string) + "|" + w
	}
	if got[byPerson] != "treasury-svc|" || got[byWorkload] != "person-who-pressed|treasury-svc" {
		t.Fatalf("read: %v", got)
	}
	for id, want := range map[string][2]string{byPerson: {"treasury-svc", ""}, byWorkload: {"person-who-pressed", "treasury-svc"}} {
		var payload []byte
		if err := e.admin.QueryRow(context.Background(), `SELECT payload FROM eventing_outbox WHERE event_type = 'com.zoikosuite.accounting.journal.adjusted' AND convert_from(payload, 'UTF8')::jsonb->'data'->>'correction_journal_id' = $1`, id).Scan(&payload); err != nil {
			t.Fatalf("journal.adjusted: %v", err)
		}
		var ev struct {
			Data map[string]any `json:"data"`
		}
		_ = json.Unmarshal(payload, &ev)
		w, hasWorkload := ev.Data["created_by_workload"]
		if ev.Data["accountable_actor_id"] != want[0] || (want[1] == "") == hasWorkload || (hasWorkload && w != want[1]) {
			t.Fatalf("journal.adjusted of %s: %s", id, payload)
		}
	}
	assertEventsMatchSchemas(t, e.admin, "com.zoikosuite.accounting.journal.adjusted")

	// A workload's correction naming nobody accountable is refused by the database.
	if _, err := e.workloadCorrection(t, "treasury-return:r-2", "treasury-svc", "sa-treasury", "", "1.00"); err == nil {
		t.Fatal("a workload's correction naming nobody accountable was recorded")
	}
	if n := e.count(t, `SELECT count(*) FROM journal_corrections WHERE source_event_id = 'treasury-return:r-2'`); n != 0 {
		t.Fatalf("refused correction left %d rows", n)
	}
	// Code deployed before 000045 names nobody: the person who created the correction is its accountable actor.
	old, err := e.workloadCorrection(t, "pre-000045-code", "", "a-person", "", "1.00")
	if err != nil {
		t.Fatalf("a correction from code that predates 000045: %v", err)
	}
	if got := e.scalar(t, `SELECT accountable_actor_id || '|' || COALESCE(created_by_workload, '-') FROM journal_corrections WHERE correction_journal_id = $1`, old); got != "a-person|-" {
		t.Fatalf("a correction from code that predates 000045: %s", got)
	}
}

func TestTR05d4bDatabaseGuards(t *testing.T) {
	e := tr05dSetup(t)
	h, _ := newTestJournal(e.tenant, e.entity, domain.ApprovalStatusPosted)
	h.FiscalPeriod, h.CurrencyCode = "2026-03", "GBP"
	if _, _, err := e.pg.CreateJournal(e.ctx(), h, []domain.JournalLine{{AccountCode: "1000", DebitAmount: domain.MustAmount("5")}, {AccountCode: "1100", CreditAmount: domain.MustAmount("5")}}); err != nil {
		t.Fatal(err)
	}
	link := `INSERT INTO journal_corrections (correction_journal_id, tenant_id, legal_entity_id, corrects_journal_id, correction_type, correction_reason, evidence_ref, source_event_id, created_by_principal_id, created_at, accountable_actor_id, created_by_workload)
		VALUES ($1, $2, $3, $4, 'ADJUSTMENT', 'r', 'ev', 'db-actor', $5, now(), $6, $7)`
	insert := func(creator string, actor, wl any) error {
		return e.asApp(e.tenant, link, h.JournalID, e.tenant, e.entity, e.journal, creator, actor, wl)
	}
	refused := func(what, contains string, err error) {
		t.Helper()
		var pg *pgconn.PgError
		if err == nil || !errors.As(err, &pg) || !strings.Contains(err.Error(), contains) {
			t.Fatalf("%s: want refusal containing %q, got %v", what, contains, err)
		}
	}
	refused("a blank accountable person", "journal_correction_accountable_actor", insert("p", "  ", nil))
	refused("a padded accountable person", "journal_correction_accountable_actor", insert("p", " p", nil))
	refused("an accountable person over 255 characters", "", insert("p", strings.Repeat("p", 256), nil))
	refused("a workload accountable for itself", "journal_correction_workload", insert("sa-treasury", "sa-treasury", "treasury-svc"))
	refused("a blank workload", "journal_correction_workload", insert("sa-treasury", "person", " "))
	refused("a workload naming nobody", "journal_correction_", insert("sa-treasury", nil, "treasury-svc"))
	if err := insert("sa-treasury", "person", "treasury-svc"); err != nil {
		t.Fatalf("a workload naming a person: %v", err)
	}
	// Recorded is final: who was accountable is not rewritten.
	refused("rewriting the accountable person", "append-only",
		e.asApp(e.tenant, `UPDATE journal_corrections SET accountable_actor_id = 'someone-else' WHERE correction_journal_id = '`+h.JournalID+`'`))
	// The rule for new rows does not re-judge the rows recorded before it; the default cannot be used to skip it.
	if err := e.asApp(e.tenant, `ALTER TABLE journal_corrections DISABLE TRIGGER trg_default_journal_correction_actor`); err == nil {
		t.Fatal("the application role switched the default off")
	}
	// The rule stands without the default: with the trigger off (by the owner), a row naming nobody is refused.
	ctx := context.Background()
	if _, err := e.admin.Exec(ctx, `ALTER TABLE journal_corrections DISABLE TRIGGER trg_default_journal_correction_actor`); err != nil {
		t.Fatal(err)
	}
	h2, _ := newTestJournal(e.tenant, e.entity, domain.ApprovalStatusPosted)
	h2.FiscalPeriod, h2.CurrencyCode = "2026-03", "GBP"
	if _, _, err := e.pg.CreateJournal(e.ctx(), h2, []domain.JournalLine{{AccountCode: "1000", DebitAmount: domain.MustAmount("5")}, {AccountCode: "1100", CreditAmount: domain.MustAmount("5")}}); err != nil {
		t.Fatal(err)
	}
	refused("nobody accountable, default off", "journal_correction_accountable_recorded",
		e.asApp(e.tenant, link, h2.JournalID, e.tenant, e.entity, e.journal, "p", nil, nil))
	if _, err := e.admin.Exec(ctx, `ALTER TABLE journal_corrections ENABLE TRIGGER trg_default_journal_correction_actor`); err != nil {
		t.Fatal(err)
	}
	if got := e.scalar(t, `SELECT convalidated::text FROM pg_constraint WHERE conname = 'journal_correction_accountable_recorded'`); got != "false" {
		t.Fatalf("journal_correction_accountable_recorded validated: %s", got)
	}
}

// 000045 down is refused while a correction records an accountable person apart from its creator; with only a
// person's own corrections it runs, and up again keeps the corrections recorded in between (no accountable actor
// column: read as their creator).
func TestTR05d4bMigrationRollback(t *testing.T) {
	_, filename, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(filename), "..", "..", "deployments", "migrations")
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	down, up := read("000045_journal_correction_actor.down.sql"), read("000045_journal_correction_actor.up.sql")
	ctx := context.Background()

	e := tr05dSetup(t)
	if st, b := e.correct(e.body("mig-person", e.journal, domain.CorrectionTypeAdjustment, tr05dDr(e.cshLine, "1.00"), tr05dCr(e.recLine, "1.00"))); st != 201 {
		t.Fatalf("%d %v", st, b)
	}
	if _, err := e.workloadCorrection(t, "treasury-return:mig", "treasury-svc", "sa-treasury", "person", "2.00"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.admin.Exec(ctx, down); err == nil || !strings.Contains(err.Error(), "000045 down refused") {
		t.Fatalf("down with a workload's correction recorded: %v", err)
	}
	// As the table's owner, which is not exempt from FORCE row security, the check still sees every row.
	conn, err := e.admin.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	for _, q := range []string{
		`DO $$ BEGIN IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'tr05d4_owner') THEN CREATE ROLE tr05d4_owner NOSUPERUSER NOBYPASSRLS; END IF; END $$`,
		`ALTER TABLE journal_corrections OWNER TO tr05d4_owner`, `SET ROLE tr05d4_owner`,
	} {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := conn.Exec(ctx, down); err == nil || !strings.Contains(err.Error(), "000045 down refused: 1 correction") {
		t.Fatalf("down as the table owner: %v", err)
	}
	// The script's own transaction is left aborted by the refusal; end it, then leave the role.
	for _, q := range []string{`ROLLBACK`, `RESET ROLE`} {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	f := tr05dSetup(t)
	if st, b := f.correct(f.body("mig-person-2", f.journal, domain.CorrectionTypeAdjustment, tr05dDr(f.cshLine, "1.00"), tr05dCr(f.recLine, "1.00"))); st != 201 {
		t.Fatalf("%d %v", st, b)
	}
	if _, err := f.admin.Exec(ctx, down); err != nil {
		t.Fatalf("down with a person's own corrections only: %v", err)
	}
	if n := f.count(t, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'journal_corrections' AND column_name IN ('accountable_actor_id','created_by_workload')`); n != 0 {
		t.Fatalf("down left %d columns", n)
	}
	// A correction recorded while 000045 is down has no accountable actor column.
	h, _ := newTestJournal(f.tenant, f.entity, domain.ApprovalStatusPosted)
	h.FiscalPeriod, h.CurrencyCode = "2026-03", "GBP"
	if _, _, err := f.pg.CreateJournal(f.ctx(), h, []domain.JournalLine{{AccountCode: "1000", DebitAmount: domain.MustAmount("1")}, {AccountCode: "1100", CreditAmount: domain.MustAmount("1")}}); err != nil {
		t.Fatal(err)
	}
	if err := f.asApp(f.tenant, `INSERT INTO journal_corrections (correction_journal_id, tenant_id, legal_entity_id, corrects_journal_id, correction_type, correction_reason, evidence_ref, source_event_id, created_by_principal_id, created_at)
		VALUES ($1, $2, $3, $4, 'ADJUSTMENT', 'r', 'ev', 'legacy-1', 'legacy-person', now())`, h.JournalID, f.tenant, f.entity, f.journal); err != nil {
		t.Fatalf("legacy correction: %v", err)
	}
	if _, err := f.admin.Exec(ctx, up); err != nil {
		t.Fatalf("up again over a correction with no accountable actor: %v", err)
	}
	_, out := f.call("GET", "/v1/journals/"+f.journal+"/corrections", f.tenant, "auditor", nil)
	actors := map[string]string{}
	for _, c := range out["corrections"].([]any) {
		m := c.(map[string]any)
		actors[m["source_event_id"].(string)] = m["accountable_actor_id"].(string)
	}
	if actors["legacy-1"] != "legacy-person" || actors["mig-person-2"] != "treasury-svc" {
		t.Fatalf("after down and up: %v", actors)
	}
}
