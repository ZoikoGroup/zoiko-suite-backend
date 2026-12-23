//go:build integration

package store_test

// Tracker PC-05a (ZS-FIN-CTO-002 D1/D2, migration 000037): an AP or AR control run can mirror a ZS-CONTROL engine run.
// Only such a run is POPULATION_ASSERTED; it records the engine run and its frozen populations by reference, opens no
// ACC-06 exception, is never certified here, and the database holds those rules against any writer.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/financial-close-svc/internal/domain"
)

func pc05aProjection(entity, subledger, result string) *domain.SubledgerControlRun {
	code, _ := domain.EngineControlCode(subledger)
	er := domain.EngineRun{RunID: "eng-" + uuid.NewString(), LegalEntityID: entity, ControlDefinitionID: "def", RuleVersion: 3, RuleDigest: "rd-3",
		PeriodID: "2026-10", LifecycleState: domain.EngineLifecycleCertified, ResultState: result, CertificationState: domain.EngineCertCertified, Version: 7}
	pops := []domain.EnginePopulation{
		{PopulationID: "pa", Side: "A", RowCount: 2, Totals: []domain.EngineCurrencyTotal{{Currency: "GBP", Count: 2, Total: "100.10"}}, PopulationHash: "ha", Watermark: "wa"},
		{PopulationID: "pb", Side: "B", RowCount: 1, Totals: []domain.EngineCurrencyTotal{{Currency: "GBP", Count: 1, Total: "100.10"}}, PopulationHash: "hb", Watermark: "wb"},
	}
	p, err := domain.ProjectEngineRun(er, pops, code, entity, "2026-10")
	if err != nil {
		panic(err)
	}
	return &domain.SubledgerControlRun{ControlRunID: uuid.NewString(), LegalEntityID: entity, FiscalPeriod: "2026-10", Subledger: subledger,
		ControlAccountCode: "engine " + code, SubledgerTotalAmount: p.SubledgerTotal, GLControlBalanceAmount: p.GLBalance, DifferenceAmount: p.Difference,
		Status: p.Status, RunAt: time.Now().UTC(), RunByPrincipalID: "preparer-1", PopulationAssertion: p.PopulationAssertion, Engine: &p.Projection}
}

func TestPC05a_AProjectionIsRecordedAsTheEngineSaidIt(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	entity := uuid.NewString()
	// A totals-only AR run broke and its exception is open: a projection is not blocked by it (the engine owns the control).
	pc04MustStart(t, ctx, s, pc04Run(entity, "", 25, "preparer-1"))

	run := pc05aProjection(entity, "AR", domain.EngineResultFail)
	if replay, err := s.CreateControlRunClaimed(ctx, run, "corr-1", "preparer-1", "k-"+run.ControlRunID, "h"); err != nil || replay {
		t.Fatalf("record: %v %v", replay, err)
	}
	got, err := s.GetControlRun(ctx, run.ControlRunID)
	if err != nil {
		t.Fatal(err)
	}
	e := got.Engine
	if got.Status != "EXCEPTION" || got.PopulationAssertion != domain.PopulationAsserted || e == nil || e.EngineRunID != run.Engine.EngineRunID ||
		e.ControlCode != domain.EngineControlAR || e.RuleVersion != 3 || e.RuleDigest != "rd-3" || e.RunVersion != 7 || e.ResultState != domain.EngineResultFail ||
		len(e.Populations) != 2 || e.Populations[0].PopulationHash != "ha" || e.Populations[1].Totals[0].Total != "100.10" || got.SubledgerTotalAmount != 100.10 {
		t.Fatalf("stored projection %+v engine %+v", got, e)
	}
	if _, err := s.GetControlExceptionByRun(ctx, run.ControlRunID); !errors.Is(err, domain.ErrControlExceptionNotFound) {
		t.Fatalf("an engine exception opened an ACC-06 exception: %v", err)
	}
	env, data := pc03dOne(t, pool, tenantID, run.ControlRunID, pc04Started)
	eng, _ := data["engine"].(map[string]any)
	if env["schemaversion"] != "1.2.0" || data["population_assertion"] != domain.PopulationAsserted || eng == nil || eng["engine_run_id"] != run.Engine.EngineRunID {
		t.Fatalf("control-run.started: %v %v", env["schemaversion"], data)
	}
	// Not certified or rejected here.
	for _, decision := range []string{domain.ControlCertificationCertified, domain.ControlCertificationFailed} {
		if _, err := s.CertifyControlRun(ctx, run.ControlRunID, decision, "n", "certifier-1", "certifier-1", "c"); !errors.Is(err, domain.ErrControlEngineOwnsLifecycle) {
			t.Fatalf("%s: %v", decision, err)
		}
	}
	// A totals-only run's event carries no engine.
	plain := pc04MustStart(t, ctx, s, pc04Run(uuid.NewString(), "", 0, "preparer-1"))
	if _, data := pc03dOne(t, pool, tenantID, plain.ControlRunID, pc04Started); data["engine"] != nil || strings.Contains(strings.Join(keys(data), ","), "engine") {
		t.Fatalf("a measured run's event carries an engine: %v", data["engine"])
	}
}

// Raw SQL cannot claim an asserted population without the engine, mix a projection's shape, certify a projection or
// change what it recorded.
func TestPC05a_TheDatabaseHoldsTheRules(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	entity := uuid.NewString()
	proj := pc05aProjection(entity, "AP", domain.EngineResultPass)
	if _, err := s.CreateControlRunClaimed(ctx, proj, "c", "preparer-1", "k-"+proj.ControlRunID, "h"); err != nil {
		t.Fatal(err)
	}
	plain := pc04MustStart(t, ctx, s, pc04Run(uuid.NewString(), "", 0, "preparer-1"))
	bg := context.Background()
	id, pid := "'"+proj.ControlRunID+"'", "'"+plain.ControlRunID+"'"
	for name, tc := range map[string]struct{ q, want string }{
		"asserted without the engine":    {`UPDATE subledger_control_runs SET population_assertion = 'POPULATION_ASSERTED' WHERE control_run_id = ` + pid, "append-only"},
		"certify a projection":           {`UPDATE subledger_control_runs SET certification_status = 'CERTIFIED', certified_at = now(), certified_by_principal_id = 'c' WHERE control_run_id = ` + id, "subledger_control_runs_engine_not_certified_here"},
		"change the engine run":          {`UPDATE subledger_control_runs SET engine_run_id = 'other' WHERE control_run_id = ` + id, "append-only"},
		"change the populations":         {`UPDATE subledger_control_runs SET engine_populations = '[]' WHERE control_run_id = ` + id, "append-only"},
		"change the recorded state":      {`UPDATE subledger_control_runs SET engine_certification_state = 'REVOKED' WHERE control_run_id = ` + id, "append-only"},
		"delete a projection":            {`DELETE FROM subledger_control_runs WHERE control_run_id = ` + id, "append-only"},
		"insert asserted, no engine":     {pc05aInsert(tenantID, entity, "AR", "'POPULATION_ASSERTED'", "NULL", "NULL", "NULL"), "subledger_control_runs_asserted_from_engine"},
		"insert AP as FIN-CTRL-001":      {pc05aInsert(tenantID, entity, "AP", "'POPULATION_ASSERTED'", "'e1'", "'FIN-CTRL-001'", "'[]'"), "subledger_control_runs_engine_projection_shape"},
		"insert half a projection":       {pc05aInsert(tenantID, entity, "AP", "'POPULATION_NOT_ASSERTED'", "'e1'", "'FIN-CTRL-002'", "NULL"), "subledger_control_runs_engine_projection_shape"},
		"insert stock count from engine": {pc05aInsert(tenantID, entity, "STOCK_COUNT", "'POPULATION_NOT_ASSERTED'", "'e1'", "'FIN-CTRL-002'", "'[]'"), "subledger_control_runs_engine_projection_shape"},
		"insert an unknown assertion":    {pc05aInsert(tenantID, entity, "AR", "'MAYBE'", "NULL", "NULL", "NULL"), "subledger_control_runs_population_assertion_known"},
	} {
		_, err := pool.Exec(bg, tc.q)
		if err == nil || !strings.Contains(err.Error()+" "+pc05Code(err), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	// The valid raw writes are accepted: the refusals above are the rules.
	for name, q := range map[string]string{
		"a whole projection": pc05aInsert(tenantID, entity, "AP", "'POPULATION_ASSERTED'", "'e2'", "'FIN-CTRL-002'", "'[]'"),
		"a measured run":     pc05aInsert(tenantID, entity, "AR", "'POPULATION_NOT_ASSERTED'", "NULL", "NULL", "NULL"),
	} {
		if _, err := pool.Exec(bg, q); err != nil {
			t.Errorf("%s (control): %v", name, err)
		}
	}
}

func pc05aInsert(tenantID, entity, subledger, assertion, engineRunID, code, pops string) string {
	eng := "NULL, NULL, NULL, NULL, NULL, NULL, NULL"
	if engineRunID != "NULL" {
		eng = "3, 'rd', 'CERTIFIED', 'PASS', 'CERTIFIED', 7, NULL"
	}
	return `INSERT INTO subledger_control_runs (control_run_id, tenant_id, legal_entity_id, fiscal_period, subledger, control_account_code,
		subledger_total_amount, gl_control_balance_amount, difference_amount, status, run_at, run_by_principal_id, population_assertion,
		engine_run_id, engine_control_code, engine_rule_version, engine_rule_digest, engine_lifecycle_state, engine_result_state,
		engine_certification_state, engine_run_version, engine_prior_run_id, engine_populations)
		VALUES ('` + uuid.NewString() + `', '` + tenantID + `', '` + entity + `', '2026-10', '` + subledger + `', 'x', 0, 0, 0, 'MATCHED', now(), 'p', ` +
		assertion + `, ` + engineRunID + `, ` + code + `, ` + eng + `, ` + pops + `)`
}

// Down is refused once a projection is recorded; without one, down and up apply.
func TestPC05a_MigrationDownAndUp(t *testing.T) {
	pool, s, ctx, _ := pc03aStore(t)
	proj := pc05aProjection(uuid.NewString(), "AR", domain.EngineResultPass)
	if _, err := s.CreateControlRunClaimed(ctx, proj, "c", "preparer-1", "k-"+proj.ControlRunID, "h"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join("..", "..", "deployments", "migrations")
	read := func(n string) string {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	down, up := read("000037_control_run_engine_projection.down.sql"), read("000037_control_run_engine_projection.up.sql")
	bg := context.Background()
	run := func(stmts ...string) error {
		tx, err := pool.Begin(bg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(bg) }()
		for _, q := range stmts {
			if _, err := tx.Exec(bg, q); err != nil {
				return err
			}
		}
		return nil
	}
	if err := run(down); err == nil || !strings.Contains(err.Error(), "000037 down refused") {
		t.Fatalf("down with a projection: %v", err)
	}
	if err := run(`SET LOCAL session_replication_role = replica`, `DELETE FROM subledger_control_runs WHERE engine_run_id IS NOT NULL`, down, up); err != nil {
		t.Fatalf("down/up: %v", err)
	}
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
