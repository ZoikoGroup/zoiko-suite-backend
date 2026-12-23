//go:build integration

// Tracker PC-03d, ACC-09 (SPEC_DEVIATIONS A12/B35, "Events produced: AllocationRuleActivated; AllocationRunCalculated;
// AllocationRunPosted; AllocationRunFailed"): each fact is written to the outbox in the transaction that makes it true,
// once per real change, with exact NUMERIC amounts, the acting principal and the request's correlation id.
package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/financial-close-svc/internal/domain"
	"zoiko.io/financial-close-svc/internal/store"
)

func pc03dEvents(t *testing.T, pool *pgxpool.Pool, tenantID, aggregateID, eventType string) []map[string]any {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT convert_from(payload, 'UTF8') FROM eventing_outbox
		 WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type = $3 ORDER BY created_at`, tenantID, aggregateID, eventType)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		out = append(out, decodeEnvelope(t, raw))
	}
	return out
}

func decodeEnvelope(t *testing.T, raw string) map[string]any {
	t.Helper()
	env := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		t.Fatal(err)
	}
	return env
}

func pc03dOne(t *testing.T, pool *pgxpool.Pool, tenantID, aggregateID, eventType string) (env, data map[string]any) {
	t.Helper()
	evs := pc03dEvents(t, pool, tenantID, aggregateID, eventType)
	if len(evs) != 1 {
		t.Fatalf("%s: %d events, want exactly 1", eventType, len(evs))
	}
	return evs[0], evs[0]["data"].(map[string]any)
}

const (
	pc03dActivated  = "com.zoikosuite.accounting.allocation-rule.activated"
	pc03dCalculated = "com.zoikosuite.accounting.allocation-run.calculated"
	pc03dPosted     = "com.zoikosuite.accounting.allocation-run.posted"
	pc03dFailed     = "com.zoikosuite.accounting.allocation-run.failed"
)

// pc03dRule creates a DRAFT rule (60/40 drivers) and has someone else approve it.
func pc03dRule(t *testing.T, s *store.PgStore, ctx context.Context) *domain.AllocationRule {
	t.Helper()
	id := uuid.NewString()
	rule := &domain.AllocationRule{
		RuleVersionID: id, RuleID: id, Version: 1, LegalEntityID: "le-1", Name: "IT shared cost",
		SourceAccountCode: "5000-ITSharedCost", Status: domain.AllocationRuleStatusDraft, CreatedAt: time.Now().UTC(),
		CreatedByPrincipalID: "preparer-1", CurrencyCode: storeTestCurrency,
		Drivers: []domain.AllocationDriver{{RecipientAccountCode: "6100-Sales", WeightPercentage: 60}, {RecipientAccountCode: "6200-Ops", WeightPercentage: 40}},
	}
	if _, err := s.CreateAllocationRule(ctx, rule, uuid.NewString(), testRequestHash); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApproveAllocationRule(ctx, rule, "approver-1", uuid.NewString(), testRequestHash, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	return rule
}

// pc03dPlannedRun records a PLANNED run of 1000.10 with its two result lines.
func pc03dPlannedRun(t *testing.T, s *store.PgStore, ctx context.Context, rule *domain.AllocationRule, period string) *domain.AllocationRun {
	t.Helper()
	run := &domain.AllocationRun{
		RunID: uuid.NewString(), LegalEntityID: "le-1", RuleID: rule.RuleID, RuleVersionID: rule.RuleVersionID, FiscalPeriod: period,
		SourceAccountCode: rule.SourceAccountCode, SourceAmount: 1000.10, Status: domain.AllocationRunStatusPlanned,
		CreatedAt: time.Now().UTC(), CreatedByPrincipalID: "executor-1",
	}
	if err := s.CreateAllocationRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateAllocationResultLines(ctx, run.RunID, []domain.AllocationResultLine{
		{ResultLineID: uuid.NewString(), RunID: run.RunID, RecipientAccountCode: "6100-Sales", AllocatedAmount: 600.06},
		{ResultLineID: uuid.NewString(), RunID: run.RunID, RecipientAccountCode: "6200-Ops", AllocatedAmount: 400.04},
	}); err != nil {
		t.Fatal(err)
	}
	return run
}

func TestPC03d_AllocationLifecycleEmitsEachFactOnce(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	rule := pc03dRule(t, s, ctx)
	run := pc03dPlannedRun(t, s, ctx, rule, "2026-01")
	now := time.Now().UTC()

	if err := s.MarkAllocationRunCalculated(ctx, run.RunID, 1000.10, now, "corr-exec", "executor-1"); err != nil {
		t.Fatal(err)
	}
	// Calculating again is refused (the run is past PLANNED) and publishes nothing more.
	if err := s.MarkAllocationRunCalculated(ctx, run.RunID, 1000.10, now, "corr-exec", "executor-1"); !errors.Is(err, domain.ErrInvalidAllocationRunTransition) {
		t.Fatalf("second calculate: %v", err)
	}
	env, data := pc03dOne(t, pool, tenantID, run.RunID, pc03dCalculated)
	if env["correlation_id"] != "corr-exec" || env["actor_id"] != "executor-1" || env["legal_entity_id"] != "le-1" {
		t.Fatalf("calculated envelope: %v", env)
	}
	lines, _ := data["result_lines"].([]any)
	if data["source_amount"] != "1000.10" || data["allocated_total"] != "1000.10" || data["currency_code"] != storeTestCurrency ||
		len(lines) != 2 || lines[0].(map[string]any)["allocated_amount"] != "600.06" || data["rule_version_id"] != rule.RuleVersionID {
		t.Fatalf("calculated data: %v", data)
	}

	// A failed posting attempt, then a reprocess that fails again: two facts, the second from FAILED.
	if err := s.MarkAllocationRunFailed(ctx, run.RunID, "general ledger unavailable", "corr-exec", "executor-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkAllocationRunFailed(ctx, run.RunID, "general ledger unavailable again", "corr-reprocess", "executor-2"); err != nil {
		t.Fatal(err)
	}
	failed := pc03dEvents(t, pool, tenantID, run.RunID, pc03dFailed)
	if len(failed) != 2 {
		t.Fatalf("failed: %d events, want 2 (one per failed attempt)", len(failed))
	}
	first, second := failed[0]["data"].(map[string]any), failed[1]["data"].(map[string]any)
	if first["previous_status"] != domain.AllocationRunStatusCalculated || second["previous_status"] != domain.AllocationRunStatusFailed ||
		second["failure_reason"] != "general ledger unavailable again" || failed[1]["actor_id"] != "executor-2" || first["source_amount"] != "1000.10" {
		t.Fatalf("failed events: %v / %v", failed[0], failed[1])
	}

	// The reprocess that succeeds posts once; a racing second one finds it POSTED and publishes nothing.
	if err := s.MarkAllocationRunPosted(ctx, run, "journal-1", now, "corr-reprocess", "executor-2"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkAllocationRunPosted(ctx, run, "journal-1", now, "corr-reprocess", "executor-2"); err != nil {
		t.Fatalf("a second post of a POSTED run must be a quiet no-op: %v", err)
	}
	pc03dOne(t, pool, tenantID, run.RunID, pc03dPosted)
	// A POSTED run is never marked failed afterwards.
	if err := s.MarkAllocationRunFailed(ctx, run.RunID, "late failure", "c", "executor-3"); !errors.Is(err, domain.ErrInvalidAllocationRunTransition) {
		t.Fatalf("failing a POSTED run: %v", err)
	}
	if n := len(pc03dEvents(t, pool, tenantID, run.RunID, pc03dFailed)); n != 2 {
		t.Fatalf("failed events after the refused late failure: %d, want 2", n)
	}
	if got, err := s.GetAllocationRun(ctx, run.RunID); err != nil || got.Status != domain.AllocationRunStatusPosted {
		t.Fatalf("run after refused late failure: %v %v", got, err)
	}

	// The first posted execution activates the rule; activating again moves nothing and publishes nothing.
	if err := s.ActivateAllocationRule(ctx, rule.RuleVersionID, "corr-exec", "executor-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.ActivateAllocationRule(ctx, rule.RuleVersionID, "corr-exec", "executor-1"); err != nil {
		t.Fatal(err)
	}
	env, data = pc03dOne(t, pool, tenantID, rule.RuleID, pc03dActivated)
	drivers, _ := data["drivers"].([]any)
	if env["actor_id"] != "executor-1" || data["approved_by_principal_id"] != "approver-1" || data["activated_by_principal_id"] != "executor-1" ||
		data["version"] != float64(1) || len(drivers) != 2 || drivers[0].(map[string]any)["weight_percentage"] != "60.0000" {
		t.Fatalf("activated: %v %v", env, data)
	}

	var leaked int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM eventing_outbox WHERE aggregate_id IN ($1, $2) AND tenant_id <> $3`,
		run.RunID, rule.RuleID, tenantID).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("events under another tenant: %d %v", leaked, err)
	}
}

// Tenant isolation: another tenant can neither move this tenant's run or rule nor publish facts about them.
func TestPC03d_AnotherTenantPublishesNothingAboutThisTenantsAllocation(t *testing.T) {
	pool, s, ctxA, tenantA := pc03aStore(t)
	rule := pc03dRule(t, s, ctxA)
	run := pc03dPlannedRun(t, s, ctxA, rule, "2026-02")
	ctxB, _, _ := tenantPair(t) // a fresh tenant, not the one that owns the rule and run

	if err := s.MarkAllocationRunCalculated(ctxB, run.RunID, 1, time.Now().UTC(), "c", "intruder"); !errors.Is(err, domain.ErrAllocationRunNotFound) {
		t.Fatalf("B calculating A's run: %v", err)
	}
	if err := s.MarkAllocationRunFailed(ctxB, run.RunID, "x", "c", "intruder"); !errors.Is(err, domain.ErrAllocationRunNotFound) {
		t.Fatalf("B failing A's run: %v", err)
	}
	if err := s.ActivateAllocationRule(ctxB, rule.RuleVersionID, "c", "intruder"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM eventing_outbox WHERE aggregate_id IN ($1, $2) AND event_type IN ($3, $4, $5)`,
		run.RunID, rule.RuleID, pc03dCalculated, pc03dFailed, pc03dActivated).Scan(&n); err != nil || n != 0 {
		t.Fatalf("events after another tenant's attempts: %d %v", n, err)
	}
	if got, err := s.GetAllocationRun(ctxA, run.RunID); err != nil || got.Status != domain.AllocationRunStatusPlanned {
		t.Fatalf("A's run changed under B: %v %v", got, err)
	}
	_ = tenantA
}

// Concurrency: eight reprocesses racing to mark one FAILED run posted publish one posted event; eight first
// executions racing to activate the rule publish one activated event.
func TestPC03d_RacingWritesPublishOnce(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	rule := pc03dRule(t, s, ctx)
	run := pc03dPlannedRun(t, s, ctx, rule, "2026-03")
	if err := s.MarkAllocationRunFailed(ctx, run.RunID, "first attempt failed", "c", "executor-1"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := s.MarkAllocationRunPosted(ctx, run, "journal-r", time.Now().UTC(), "c", "executor-2"); err != nil {
				t.Errorf("post: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			if err := s.ActivateAllocationRule(ctx, rule.RuleVersionID, "c", "executor-2"); err != nil {
				t.Errorf("activate: %v", err)
			}
		}()
	}
	wg.Wait()
	pc03dOne(t, pool, tenantID, run.RunID, pc03dPosted)
	pc03dOne(t, pool, tenantID, rule.RuleID, pc03dActivated)
}

// Failure and recovery: when the event cannot be written the run does not move; once the outbox is back the same
// call succeeds and publishes once.
func TestPC03d_AFailedEventWriteLeavesTheRunUnmoved(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	rule := pc03dRule(t, s, ctx)
	run := pc03dPlannedRun(t, s, ctx, rule, "2026-04")
	bg := context.Background()
	if _, err := pool.Exec(bg, `
		CREATE OR REPLACE FUNCTION pc03d_fail_outbox() RETURNS trigger AS $$
		BEGIN
			IF NEW.aggregate_id = '`+run.RunID+`' AND NEW.event_type = '`+pc03dCalculated+`' THEN
				RAISE EXCEPTION 'pc03d: outbox unavailable';
			END IF;
			RETURN NEW;
		END $$ LANGUAGE plpgsql;
		CREATE TRIGGER pc03d_fail_outbox BEFORE INSERT ON eventing_outbox FOR EACH ROW EXECUTE FUNCTION pc03d_fail_outbox();`); err != nil {
		t.Fatal(err)
	}
	dropped := false
	drop := func() {
		if !dropped {
			if _, err := pool.Exec(bg, `DROP TRIGGER IF EXISTS pc03d_fail_outbox ON eventing_outbox; DROP FUNCTION IF EXISTS pc03d_fail_outbox();`); err != nil {
				t.Fatal(err)
			}
			dropped = true
		}
	}
	t.Cleanup(drop)

	if err := s.MarkAllocationRunCalculated(ctx, run.RunID, 1000.10, time.Now().UTC(), "c", "executor-1"); err == nil {
		t.Fatal("want an error when the event cannot be written")
	}
	if got, err := s.GetAllocationRun(ctx, run.RunID); err != nil || got.Status != domain.AllocationRunStatusPlanned {
		t.Fatalf("the run must stay PLANNED without its event: %v %v", got, err)
	}
	drop()
	if err := s.MarkAllocationRunCalculated(ctx, run.RunID, 1000.10, time.Now().UTC(), "c", "executor-1"); err != nil {
		t.Fatal(err)
	}
	pc03dOne(t, pool, tenantID, run.RunID, pc03dCalculated)
}

// The spec blocks posting when "allocated total not reconciling to source"; the calculated event lets a reviewer see
// it: allocated_total is the sum of the recorded result lines, not a copy of the source amount.
func TestPC03d_CalculatedCarriesTheLinesTotalNotTheSource(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	rule := pc03dRule(t, s, ctx)
	run := &domain.AllocationRun{
		RunID: uuid.NewString(), LegalEntityID: "le-1", RuleID: rule.RuleID, RuleVersionID: rule.RuleVersionID, FiscalPeriod: "2026-05",
		SourceAccountCode: rule.SourceAccountCode, SourceAmount: 1000.10, Status: domain.AllocationRunStatusPlanned,
		CreatedAt: time.Now().UTC(), CreatedByPrincipalID: "executor-1",
	}
	if err := s.CreateAllocationRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateAllocationResultLines(ctx, run.RunID, []domain.AllocationResultLine{
		{ResultLineID: uuid.NewString(), RunID: run.RunID, RecipientAccountCode: "6100-Sales", AllocatedAmount: 600},
		{ResultLineID: uuid.NewString(), RunID: run.RunID, RecipientAccountCode: "6200-Ops", AllocatedAmount: 400},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkAllocationRunCalculated(ctx, run.RunID, 1000.10, time.Now().UTC(), "c", "executor-1"); err != nil {
		t.Fatal(err)
	}
	_, data := pc03dOne(t, pool, tenantID, run.RunID, pc03dCalculated)
	if data["source_amount"] != "1000.10" || data["allocated_total"] != "1000.00" {
		t.Fatalf("an unreconciled run must show both totals as they are: %v", data)
	}
}
