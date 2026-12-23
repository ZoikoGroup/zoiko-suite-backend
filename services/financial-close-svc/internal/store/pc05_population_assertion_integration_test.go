//go:build integration

package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/financial-close-svc/internal/domain"
)

// Tracker PC-05 D3 (ZS-FIN-CTO-002 D3, SPEC_DEVIATIONS B42, migration 000036): every run ACC-06 measures compares live
// totals with no asserted population. It is stored and published as POPULATION_NOT_ASSERTED, it can be rejected but never
// certified, and the database holds both rules against a write that skips the service.

func pc05Code(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code + " " + pg.ConstraintName
	}
	return ""
}

// pc05InTx runs fn in a transaction that is always rolled back.
func pc05InTx(t *testing.T, pool *pgxpool.Pool, fn func(tx pgx.Tx) error) error {
	t.Helper()
	bg := context.Background()
	tx, err := pool.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(bg) }()
	return fn(tx)
}

func TestPC05_ARunIsADiagnosticUntilItsPopulationIsAsserted(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	entity := uuid.NewString()
	run := pc04MustStart(t, ctx, s, pc04Run(entity, "", 0, "preparer-1"))

	stored, err := s.GetControlRun(ctx, run.ControlRunID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != "MATCHED" || stored.PopulationAssertion != domain.PopulationNotAsserted {
		t.Fatalf("stored run: status %q population_assertion %q", stored.Status, stored.PopulationAssertion)
	}
	env, data := pc03dOne(t, pool, tenantID, run.ControlRunID, pc04Started)
	if data["population_assertion"] != domain.PopulationNotAsserted || env["schemaversion"] != "1.2.0" { // 1.2.0 since PC-05a
		t.Fatalf("control-run.started: schemaversion %v population_assertion %v", env["schemaversion"], data["population_assertion"])
	}

	// The maker-checker refusal still comes first; an independent certifier is refused on the population; nothing is
	// recorded and nothing is published.
	if _, err := s.CertifyControlRun(ctx, run.ControlRunID, domain.ControlCertificationCertified, "", "preparer-1", "preparer-1", "c"); !errors.Is(err, domain.ErrControlSelfCertification) {
		t.Fatalf("the preparer certifies: %v", err)
	}
	if _, err := s.CertifyControlRun(ctx, run.ControlRunID, domain.ControlCertificationCertified, "", "certifier-1", "certifier-1", "c"); !errors.Is(err, domain.ErrControlPopulationNotAsserted) {
		t.Fatalf("certify: %v, want ErrControlPopulationNotAsserted", err)
	}
	if again, err := s.GetControlRun(ctx, run.ControlRunID); err != nil || again.CertificationStatus != nil {
		t.Fatalf("a refused certification recorded a decision: %+v %v", again, err)
	}
	var decided int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM eventing_outbox WHERE tenant_id = $1 AND aggregate_id = $2
		AND event_type LIKE '%.control-run.%' AND event_type <> $3`, tenantID, run.ControlRunID, pc04Started).Scan(&decided); err != nil || decided != 0 {
		t.Fatalf("a refused certification published %d events (%v)", decided, err)
	}

	// Rejection is still possible and records the decision; the label does not change.
	rejected, err := s.CertifyControlRun(ctx, run.ControlRunID, domain.ControlCertificationFailed, "totals only", "certifier-1", "certifier-1", "c")
	if err != nil {
		t.Fatalf("reject: %v", err)
	}
	if rejected.CertificationStatus == nil || *rejected.CertificationStatus != domain.ControlCertificationFailed || rejected.PopulationAssertion != domain.PopulationNotAsserted {
		t.Fatalf("rejected run: %+v", rejected)
	}
}

// The database holds the rules against a write that skips the service: no other label, no certification of a
// not-asserted run (even with the append-only trigger off), and the label is part of the immutable finding.
func TestPC05_TheDatabaseHoldsTheRules(t *testing.T) {
	pool, s, ctx, _ := pc03aStore(t)
	run := pc04MustStart(t, ctx, s, pc04Run(uuid.NewString(), "", 0, "preparer-1"))
	bg := context.Background()
	id := run.ControlRunID

	cases := []struct {
		name, sql, want string
		replica         bool
	}{
		// Since PC-05a (000037) only an engine projection may be asserted.
		{"claim an assertion", `UPDATE subledger_control_runs SET population_assertion = 'POPULATION_ASSERTED' WHERE control_run_id = $1`,
			"23514 subledger_control_runs_asserted_from_engine", true},
		{"an unknown label", `UPDATE subledger_control_runs SET population_assertion = 'ANYTHING' WHERE control_run_id = $1`,
			"23514 subledger_control_runs_population_assertion_known", true},
		{"certify a not-asserted run", `UPDATE subledger_control_runs SET certification_status = 'CERTIFIED', certified_at = now(),
			certified_by_principal_id = 'certifier-1' WHERE control_run_id = $1`,
			"23514 subledger_control_runs_certified_population_asserted", true},
	}
	for _, c := range cases {
		err := pc05InTx(t, pool, func(tx pgx.Tx) error {
			if c.replica {
				if _, err := tx.Exec(bg, `SET LOCAL session_replication_role = replica`); err != nil {
					t.Fatal(err)
				}
			}
			_, err := tx.Exec(bg, c.sql, id)
			return err
		})
		if got := pc05Code(err); got != c.want {
			t.Fatalf("%s: %v (%q), want %s", c.name, err, got, c.want)
		}
	}
	// With the trigger on, changing the label is refused as a change to the finding.
	err := pc05InTx(t, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(bg, `UPDATE subledger_control_runs SET population_assertion = 'POPULATION_NOT_ASSERTED ' WHERE control_run_id = $1`, id)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "finding is append-only") {
		t.Fatalf("relabel with the trigger on: %v", err)
	}
	// Valid controls: the same raw writes that the rules allow succeed, so the refusals above are the rules, not the SQL.
	if err := pc05InTx(t, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(bg, `UPDATE subledger_control_runs SET certification_status = 'FAILED', certified_at = now(),
			certified_by_principal_id = 'certifier-1' WHERE control_run_id = $1`, id)
		return err
	}); err != nil {
		t.Fatalf("a raw rejection: %v", err)
	}
	if err := pc05InTx(t, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(bg, `UPDATE subledger_control_runs SET population_assertion = 'POPULATION_NOT_ASSERTED' WHERE control_run_id = $1`, id)
		return err
	}); err != nil {
		t.Fatalf("a no-op label write: %v", err)
	}
}

// Down and up: the down drops the label and restores 000034's rule; the up labels every run, keeps a run certified before
// it (NOT VALID), and binds every new certification.
func TestPC05_MigrationDownAndUp(t *testing.T) {
	pool, s, ctx, _ := pc03aStore(t)
	legacy := pc04MustStart(t, ctx, s, pc04Run(uuid.NewString(), "", 0, "preparer-1"))
	fresh := pc04MustStart(t, ctx, s, pc04Run(uuid.NewString(), "", 0, "preparer-1"))
	dir := filepath.Join("..", "..", "deployments", "migrations")
	down, err := os.ReadFile(filepath.Join(dir, "000036_control_run_population_assertion.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	up, err := os.ReadFile(filepath.Join(dir, "000036_control_run_population_assertion.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	bg := context.Background()
	tx, err := pool.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(bg) }()
	cols := func() int {
		var n int
		if err := tx.QueryRow(bg, `SELECT count(*) FROM information_schema.columns
			WHERE table_name = 'subledger_control_runs' AND column_name = 'population_assertion'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if _, err := tx.Exec(bg, string(down)); err != nil {
		t.Fatalf("down: %v", err)
	}
	if n := cols(); n != 0 {
		t.Fatalf("down left the column (%d)", n)
	}
	// Before 000036 a totals-only run could be certified: the legacy row.
	if _, err := tx.Exec(bg, `UPDATE subledger_control_runs SET certification_status = 'CERTIFIED', certified_at = now(),
		certified_by_principal_id = 'certifier-1' WHERE control_run_id = $1`, legacy.ControlRunID); err != nil {
		t.Fatalf("certify under 000035: %v", err)
	}
	if _, err := tx.Exec(bg, string(up)); err != nil {
		t.Fatalf("up again over a legacy certification: %v", err)
	}
	if n := cols(); n != 1 {
		t.Fatalf("up did not restore the column (%d)", n)
	}
	var label, status string
	if err := tx.QueryRow(bg, `SELECT population_assertion, certification_status FROM subledger_control_runs WHERE control_run_id = $1`,
		legacy.ControlRunID).Scan(&label, &status); err != nil || label != domain.PopulationNotAsserted || status != "CERTIFIED" {
		t.Fatalf("legacy row after up: %q %q %v", label, status, err)
	}
	if _, err := tx.Exec(bg, `SAVEPOINT fresh`); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(bg, `UPDATE subledger_control_runs SET certification_status = 'CERTIFIED', certified_at = now(),
		certified_by_principal_id = 'certifier-1' WHERE control_run_id = $1`, fresh.ControlRunID)
	if got := pc05Code(err); got != "23514 subledger_control_runs_certified_population_asserted" {
		t.Fatalf("a new certification after up: %v (%q)", err, got)
	}
	if _, err := tx.Exec(bg, `ROLLBACK TO SAVEPOINT fresh`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(bg, `UPDATE subledger_control_runs SET population_assertion = 'X' WHERE control_run_id = $1`, fresh.ControlRunID); err == nil ||
		!strings.Contains(err.Error(), "finding is append-only") {
		t.Fatalf("the restored trigger lets the label change: %v", err)
	}
}

// Every event this tenant published is stamped with the schema version its contract declares ("schema X.Y.Z" in the
// description). PC-06 shipped a 1.1.0 contract with a 1.0.0 stamp; this catches that drift for every fact exercised here.
func TestPC05_EnvelopesCarryTheirContractsVersion(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	pc04MustStart(t, ctx, s, pc04Run(uuid.NewString(), "", 0, "preparer-1"))
	for _, kind := range pc06Kinds() {
		id, v := pc06Approved(t, s, ctx, kind)
		a := pc06Request(t, s, ctx, kind, id, v, 2400, 24, "preparer-2")
		if _, err := pc06Approve(ctx, s, kind, id, a.AmendmentID, "approver-2"); err != nil {
			t.Fatal(err)
		}
	}

	rows, err := pool.Query(context.Background(), `SELECT event_type, convert_from(payload, 'UTF8') FROM eventing_outbox WHERE tenant_id = $1`, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	declared := regexp.MustCompile(`schema (\d+\.\d+\.\d+)`)
	seen := map[string]bool{}
	for rows.Next() {
		var typ, raw string
		if err := rows.Scan(&typ, &raw); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(typ, "com.zoikosuite.") {
			continue
		}
		contract, err := os.ReadFile(filepath.Join("..", "..", "contracts", "events", strings.TrimPrefix(typ, "com.zoikosuite.")+".schema.json"))
		if err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		m := declared.FindSubmatch(contract)
		if m == nil {
			continue // a contract that does not declare its version in the description is not checked here
		}
		if got := decodeEnvelope(t, raw)["schemaversion"]; got != string(m[1]) {
			t.Errorf("%s: envelope schemaversion %v, contract declares %s", typ, got, m[1])
		}
		seen[typ] = true
	}
	for _, typ := range []string{pc04Started, "com.zoikosuite.accounting.prepayment-schedule.future-periods-amended",
		"com.zoikosuite.accounting.accrual-schedule.future-periods-amended"} {
		if !seen[typ] {
			t.Errorf("%s was not checked", typ)
		}
	}
}
