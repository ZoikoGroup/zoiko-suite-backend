package store_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/google/uuid"

	"zoiko.io/intercompany-accounting-svc/internal/domain"
)

// TR-05d4b (SPEC_DEVIATIONS B18): the person accountable for a correction and for each leg is recorded apart from the
// principal that wrote it, and the workload that did, against a real Postgres, migration 000013.

// openAs opens a correction of entry as writer, naming actor, from workloadName ("" for a person).
func (e *tr05d2Env) openAs(t *testing.T, entry *domain.IntercompanyEntry, ref, principal, writer, actor, workloadName string) (*domain.IntercompanyCorrection, error) {
	t.Helper()
	c, err := domain.ValidateOpenCorrection(entry, domain.OpenCorrectionRequest{CorrectionRef: ref, Principal: domain.Decimal(principal), Reason: "returned", EvidenceRef: "bnk07:" + ref})
	if err != nil {
		t.Fatal(err)
	}
	c.AccountableActorID, c.CreatedByWorkload = actor, workloadName
	out, _, err := e.s.OpenCorrection(e.ctx, c, writer, "corr-"+ref)
	return out, err
}

func (e *tr05d2Env) legAs(t *testing.T, entry *domain.IntercompanyEntry, c *domain.IntercompanyCorrection, leg, writer, actor, workloadName string) (*domain.IntercompanyCorrection, error) {
	t.Helper()
	exp, err := c.ExpectedLeg(entry, leg)
	if err != nil {
		t.Fatal(err)
	}
	exp.CorrectionJournalID, exp.EvidenceRef = uuid.NewString(), "bnk07:"+leg
	exp.AccountableActorID, exp.RecordedByWorkload = actor, workloadName
	out, _, err := e.s.RecordCorrectionLeg(e.ctx, c.CorrectionID, exp, writer, "corr-leg")
	return out, err
}

func (e *tr05d2Env) eventData(t *testing.T, correctionID, fact string) map[string]any {
	t.Helper()
	var payload []byte
	if err := e.pool.QueryRow(context.Background(), `SELECT payload FROM eventing_outbox WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type = $3`,
		e.tenant, correctionID, "com.zoikosuite.accounting.intercompany-correction."+fact).Scan(&payload); err != nil {
		t.Fatalf("%s: %v", fact, err)
	}
	var ev struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(payload, &ev); err != nil {
		t.Fatal(err)
	}
	return ev.Data
}

func TestTR05d4bTheAccountablePersonIsRecordedApart(t *testing.T) {
	e := newTR05d2Env(t)
	entry := e.pair(t, true)
	c, err := e.openAs(t, entry, "treasury-return:r1", "400", "sa-treasury", "person-who-pressed", "treasury-svc")
	if err != nil {
		t.Fatal(err)
	}
	if c.AccountableActorID != "person-who-pressed" || c.CreatedByWorkload != "treasury-svc" || c.CreatedByPrincipalID != "sa-treasury" {
		t.Fatalf("opened: %+v", c)
	}
	if _, err := e.legAs(t, entry, c, domain.LegSource, "sa-treasury", "person-who-pressed", "treasury-svc"); err != nil {
		t.Fatal(err)
	}
	// The receiver's leg recorded by a person: the person is accountable, no workload.
	done, err := e.legAs(t, entry, c, domain.LegTarget, "receiver-clerk", "", "")
	if err != nil {
		t.Fatal(err)
	}
	src, tgt := done.Leg(domain.LegSource), done.Leg(domain.LegTarget)
	if src.AccountableActorID != "person-who-pressed" || src.RecordedByWorkload != "treasury-svc" || src.RecordedByPrincipalID != "sa-treasury" ||
		tgt.AccountableActorID != "receiver-clerk" || tgt.RecordedByWorkload != "" {
		t.Fatalf("legs: %+v / %+v", src, tgt)
	}

	// The events say the same (and verifyEventContracts checks them against their schemas).
	opened := e.eventData(t, c.CorrectionID, "opened")
	if opened["accountable_actor_id"] != "person-who-pressed" || opened["created_by_workload"] != "treasury-svc" {
		t.Fatalf("opened event: %v", opened)
	}
	completed := e.eventData(t, c.CorrectionID, "completed")
	legs := map[string]map[string]any{}
	for _, l := range completed["legs"].([]any) {
		m := l.(map[string]any)
		legs[m["leg"].(string)] = m
	}
	if legs["source"]["recorded_by_workload"] != "treasury-svc" || legs["source"]["accountable_actor_id"] != "person-who-pressed" ||
		legs["target"]["accountable_actor_id"] != "receiver-clerk" {
		t.Fatalf("completed event legs: %v", legs)
	}
	if _, has := legs["target"]["recorded_by_workload"]; has {
		t.Fatalf("a person's leg names no workload: %v", legs["target"])
	}

	// A person's correction: the person is accountable; the event names no workload.
	other := e.pair(t, true)
	p, err := e.openAs(t, other, "manual-1", "1", "controller", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if p.AccountableActorID != "controller" || p.CreatedByWorkload != "" {
		t.Fatalf("a person's correction: %+v", p)
	}
	if data := e.eventData(t, p.CorrectionID, "opened"); data["accountable_actor_id"] != "controller" || data["created_by_workload"] != nil {
		t.Fatalf("a person's opened event: %v", data)
	}
	// A workload's correction naming nobody is refused by the database, and writes nothing.
	if _, err := e.openAs(t, other, "treasury-return:r2", "1", "sa-treasury", "", "treasury-svc"); err == nil {
		t.Fatal("a workload's correction naming nobody was recorded")
	}
	if n := e.count(t, `SELECT count(*) FROM intercompany_corrections WHERE correction_ref = 'treasury-return:r2'`); n != 0 {
		t.Fatalf("refused correction left %d rows", n)
	}
}

func (e *tr05d2Env) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestTR05d4bDatabaseGuards(t *testing.T) {
	e := newTR05d2Env(t)
	entry := e.pair(t, true)
	ctx := context.Background()
	insCorr := `INSERT INTO intercompany_corrections
		(correction_id, tenant_id, intercompany_entry_id, correction_ref, principal, currency_code, counterparty_principal, counterparty_currency_code, reason, evidence_ref, created_by_principal_id, accountable_actor_id, created_by_workload)
		VALUES ($1, $2, $3, $4, 1, 'USD', 1, 'USD', 'r', 'e', $5, $6, $7)`
	corr := func(ref, writer string, actor, wl any) error {
		_, err := e.pool.Exec(ctx, insCorr, uuid.NewString(), e.tenant, entry.IntercompanyEntryID, ref, writer, actor, wl)
		return err
	}
	refused := func(what, contains string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), contains) {
			t.Fatalf("%s: want refusal containing %q, got %v", what, contains, err)
		}
	}
	refused("a blank accountable person", "chk_intercompany_correction_accountable_actor", corr("g1", "p", "  ", nil))
	refused("a padded accountable person", "chk_intercompany_correction_accountable_actor", corr("g2", "p", " p", nil))
	refused("an accountable person over 255 characters", "", corr("g3", "p", strings.Repeat("p", 256), nil))
	refused("a workload accountable for itself", "chk_intercompany_correction_workload", corr("g4", "sa", "sa", "treasury-svc"))
	refused("a blank workload", "chk_intercompany_correction_workload", corr("g5", "sa", "person", " "))
	refused("a workload naming nobody", "chk_intercompany_correction_", corr("g6", "sa", nil, "treasury-svc"))
	if err := corr("g7", "sa", "person", "treasury-svc"); err != nil {
		t.Fatalf("a workload naming a person: %v", err)
	}
	// Code deployed before 000013 names nobody: the writer is the accountable actor.
	if err := corr("g8", "old-code-person", nil, nil); err != nil {
		t.Fatalf("a correction from code that predates 000013: %v", err)
	}
	if got := e.count(t, `SELECT count(*) FROM intercompany_corrections WHERE correction_ref = 'g8' AND accountable_actor_id = 'old-code-person' AND created_by_workload IS NULL`); got != 1 {
		t.Fatal("the writer was not recorded as the accountable actor")
	}
	refused("rewriting the accountable person", "immutable",
		func() error {
			_, err := e.pool.Exec(ctx, `UPDATE intercompany_corrections SET accountable_actor_id = 'someone-else' WHERE correction_ref = 'g7' AND tenant_id = $1`, e.tenant)
			return err
		}())

	// Legs: the same rules.
	c, err := e.openAs(t, entry, "treasury-return:legs", "400", "sa", "person", "treasury-svc")
	if err != nil {
		t.Fatal(err)
	}
	insLeg := `INSERT INTO intercompany_correction_legs
		(correction_id, leg, tenant_id, intercompany_entry_id, legal_entity_id, original_journal_id, correction_journal_id, amount, currency_code, evidence_ref, recorded_by_principal_id, accountable_actor_id, recorded_by_workload)
		VALUES ($1, 'source', $2, $3, 'le-us', $4, $5, 400, 'USD', 'ev', $6, $7, $8)`
	leg := func(writer string, actor, wl any) error {
		_, err := e.pool.Exec(ctx, insLeg, c.CorrectionID, e.tenant, entry.IntercompanyEntryID, entry.SourceJournalID, uuid.NewString(), writer, actor, wl)
		return err
	}
	refused("a leg: blank accountable person", "chk_intercompany_correction_leg_accountable_actor", leg("p", " ", nil))
	refused("a leg: workload accountable for itself", "chk_intercompany_correction_leg_workload", leg("sa", "sa", "treasury-svc"))
	refused("a leg: workload naming nobody", "chk_intercompany_correction_leg_", leg("sa", nil, "treasury-svc"))
	if err := leg("old-code-person", nil, nil); err != nil {
		t.Fatalf("a leg from code that predates 000013: %v", err)
	}
	if got := e.count(t, `SELECT count(*) FROM intercompany_correction_legs WHERE correction_id = $1 AND accountable_actor_id = 'old-code-person'`, c.CorrectionID); got != 1 {
		t.Fatal("the leg's writer was not recorded as its accountable actor")
	}

	// The rule stands without the default: with the trigger off (by the owner), a row naming nobody is refused.
	if _, err := e.pool.Exec(ctx, `ALTER TABLE intercompany_corrections DISABLE TRIGGER trigger_a_intercompany_correction_default_actor`); err != nil {
		t.Fatal(err)
	}
	refused("nobody accountable, default off", "chk_intercompany_correction_accountable_recorded", corr("g9", "p", nil, nil))
	if _, err := e.pool.Exec(ctx, `ALTER TABLE intercompany_corrections ENABLE TRIGGER trigger_a_intercompany_correction_default_actor`); err != nil {
		t.Fatal(err)
	}

	// The rule for new rows does not re-judge the rows recorded before it.
	for _, name := range []string{"chk_intercompany_correction_accountable_recorded", "chk_intercompany_correction_leg_accountable_recorded"} {
		var validated bool
		if err := e.pool.QueryRow(ctx, `SELECT convalidated FROM pg_constraint WHERE conname = $1`, name).Scan(&validated); err != nil || validated {
			t.Fatalf("%s validated: %v %v", name, validated, err)
		}
	}
}

// 000013 down is refused while a row records an accountable person apart from its writer, also as the tables' owner
// (not exempt from FORCE row security); with only people's own rows it runs, and up again keeps the rows recorded in
// between (no accountable actor column: read as their writer).
func TestTR05d4bMigrationRollback(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	down, err := os.ReadFile(filepath.Join(filepath.Dir(file), "../../deployments/migrations/000013_correction_accountable_actor.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	e := newTR05d2Env(t)
	entry := e.pair(t, true)
	c, err := e.openAs(t, entry, "treasury-return:mig", "1", "sa-treasury", "person", "treasury-svc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, string(down)); err == nil || !strings.Contains(err.Error(), "cannot roll back 000013") {
		t.Fatalf("down with a workload's correction: %v", err)
	}
	conn, err := e.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	for _, q := range []string{
		`DO $$ BEGIN CREATE ROLE tr05d4_ic_owner NOSUPERUSER NOBYPASSRLS; EXCEPTION WHEN duplicate_object THEN NULL; END $$`,
		`ALTER TABLE intercompany_corrections OWNER TO tr05d4_ic_owner`, `ALTER TABLE intercompany_correction_legs OWNER TO tr05d4_ic_owner`,
		`SET ROLE tr05d4_ic_owner`,
	} {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := conn.Exec(ctx, string(down)); err == nil || !strings.Contains(err.Error(), "cannot roll back 000013") {
		t.Fatalf("down as the tables' owner: %v", err)
	}
	if _, err := conn.Exec(ctx, `RESET ROLE`); err != nil {
		t.Fatal(err)
	}
	var force bool
	if err := e.pool.QueryRow(ctx, `SELECT relforcerowsecurity FROM pg_class WHERE relname = 'intercompany_corrections'`).Scan(&force); err != nil || !force {
		t.Fatalf("the refusal lost FORCE row level security: %v %v", force, err)
	}
	if _, err := e.legAs(t, entry, c, domain.LegSource, "sa-treasury", "person", "treasury-svc"); err != nil {
		t.Fatalf("still writable after the refusal: %v", err)
	}

	f := newTR05d2Env(t)
	fentry := f.pair(t, true)
	manual, err := f.openAs(t, fentry, "manual-mig", "1", "controller", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, string(down)); err != nil {
		t.Fatalf("down with only people's own corrections: %v", err)
	}
	for _, table := range []string{"intercompany_corrections", "intercompany_correction_legs"} {
		var force bool
		if err := f.pool.QueryRow(ctx, `SELECT relforcerowsecurity FROM pg_class WHERE relname = $1`, table).Scan(&force); err != nil || !force {
			t.Fatalf("down left %s without FORCE row level security: %v %v", table, force, err)
		}
	}
	if n := f.count(t, `SELECT count(*) FROM information_schema.columns WHERE table_name IN ('intercompany_corrections','intercompany_correction_legs') AND column_name IN ('accountable_actor_id','created_by_workload','recorded_by_workload')`); n != 0 {
		t.Fatalf("down left %d columns", n)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO intercompany_corrections
		(correction_id, tenant_id, intercompany_entry_id, correction_ref, principal, currency_code, counterparty_principal, counterparty_currency_code, reason, evidence_ref, created_by_principal_id)
		VALUES ($1, $2, $3, 'legacy-1', 1, 'USD', 1, 'USD', 'r', 'e', 'legacy-person')`, uuid.NewString(), f.tenant, fentry.IntercompanyEntryID); err != nil {
		t.Fatalf("a correction recorded while 000013 is down: %v", err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO intercompany_correction_legs
		(correction_id, leg, tenant_id, intercompany_entry_id, legal_entity_id, original_journal_id, correction_journal_id, amount, currency_code, evidence_ref, recorded_by_principal_id)
		VALUES ($1, 'source', $2, $3, 'le-us', $4, $5, 1, 'USD', 'ev', 'legacy-clerk')`,
		manual.CorrectionID, f.tenant, fentry.IntercompanyEntryID, fentry.SourceJournalID, uuid.NewString()); err != nil {
		t.Fatalf("a leg recorded while 000013 is down: %v", err)
	}
	applyMigrations(t, f.pool, "000013_correction_accountable_actor.up.sql")
	got, err := f.s.ListEntryCorrections(f.ctx, fentry.IntercompanyEntryID)
	if err != nil {
		t.Fatal(err)
	}
	actors := map[string]string{}
	for _, c := range got.Corrections {
		actors[c.CorrectionRef] = c.AccountableActorID
	}
	if actors["legacy-1"] != "legacy-person" || actors["manual-mig"] != "controller" {
		t.Fatalf("after down and up: %v", actors)
	}
	for _, c := range got.Corrections {
		if c.CorrectionRef != "manual-mig" {
			continue
		}
		if l := c.Leg(domain.LegSource); l == nil || l.AccountableActorID != "legacy-clerk" || l.RecordedByWorkload != "" {
			t.Fatalf("a leg recorded while 000013 was down: %+v", l)
		}
	}
}
