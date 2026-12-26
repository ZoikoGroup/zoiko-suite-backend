//go:build integration

package store_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"zoiko.io/general-ledger-svc/internal/handler"
	svcmiddleware "zoiko.io/general-ledger-svc/internal/middleware"
	"zoiko.io/general-ledger-svc/internal/workload"
)

// Tracker TR-05b1 (CTO directive ZS-FIN-CTO-003 Q12; SPEC_DEVIATIONS B36; migration 000046) on REAL Postgres, as the
// ordinary role with row-level security in force: treasury-svc's workload posts a settled transfer's journal, and the
// execution records the workload and the lineage, written once.

type tr05b1Env struct {
	*tr05dEnv
	wl chi.Router // the same handlers as the workload port reaches them (the port's outcome put in the context)
}

func tr05b1Setup(t *testing.T) *tr05b1Env {
	t.Helper()
	e := tr05dSetup(t)
	for k, c := range map[string]string{"TREASURY_TRANSFER_SOURCE": "1000", "TREASURY_TRANSFER_TARGET": "1100"} {
		if err := e.exec(`INSERT INTO account_mappings (account_mapping_id, tenant_id, mapping_key, account_code, effective_from, created_by_principal_id) VALUES ($1,$2,$3,$4,'2026-01-01','seed')`,
			uuid.NewString(), e.tenant, k, c); err != nil {
			t.Fatal(err)
		}
	}
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	handler.RegisterRoutes(r, handler.New(e.pg, nopPublisher{}, fakeAuthz{e.kenv}, e.periods, kenvLogger()))
	return &tr05b1Env{tr05dEnv: e, wl: r}
}

func (e *tr05b1Env) transferBody(transfer, amount string) map[string]any {
	return map[string]any{
		"legal_entity_id": e.entity, "fiscal_period": "2026-03", "description": "Treasury transfer " + transfer,
		"source_event_id": transfer, "correlation_id": "c-" + transfer, "transaction_currency": "GBP",
		"document_date": "2026-03-12", "posting_date": "2026-03-12",
		"lines": []any{map[string]any{"mapping_key": "TREASURY_TRANSFER_SOURCE", "credit_amount": amount},
			map[string]any{"mapping_key": "TREASURY_TRANSFER_TARGET", "debit_amount": amount}},
		"lineage": map[string]any{
			"authorizations": []any{map[string]any{"role": "MAKER", "principal_id": "maker-1"}, map[string]any{"role": "EXECUTOR", "principal_id": "executor-1"}},
			"evidence":       []any{map[string]any{"kind": "DEBIT_LEG", "ref": "settlement-1"}, map[string]any{"kind": "CREDIT_LEG", "ref": "credit-1"}},
		},
	}
}

// asTreasury posts as treasury-svc's workload identity in the env's tenant.
func (e *tr05b1Env) asTreasury(t *testing.T, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", e.tenant)
	req.Header.Set("X-Principal-Id", "sa-treasury")
	req = req.WithContext(workload.WithCaller(req.Context(), workload.Caller{Workload: "treasury-svc", PrincipalID: "sa-treasury", TenantID: e.tenant}))
	rec := httptest.NewRecorder()
	e.wl.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestTR05b1TheWorkloadPostsATransferJournalWithItsLineage(t *testing.T) {
	e := tr05b1Setup(t)
	transfer := uuid.NewString()
	st, b := e.asTreasury(t, "POST", "/v1/postings/events", e.transferBody(transfer, "300.25"))
	if st != 201 {
		t.Fatalf("workload: %d %v", st, b)
	}
	journal := b["journal_id"].(string)
	if got := e.scalar(t, `SELECT concat_ws('|', created_by_principal_id, created_by_workload, jsonb_array_length(lineage->'authorizations'), jsonb_array_length(lineage->'evidence'))
		FROM posting_executions WHERE source_event_id = $1`, transfer); got != "sa-treasury|treasury-svc|2|2" {
		t.Fatalf("execution: %s", got)
	}
	if got := e.scalar(t, `SELECT concat_ws('|', status, created_by_principal_id) FROM journal_headers WHERE journal_id = $1`, journal); got != "FINALIZED|sa-treasury" {
		t.Fatalf("journal: %s", got)
	}
	// An answer lost and asked again: the same journal, nothing posted twice.
	st, again := e.asTreasury(t, "POST", "/v1/postings/events", e.transferBody(transfer, "300.25"))
	if st != 200 || again["journal_id"] != journal || e.count(t, `SELECT count(*) FROM journal_headers WHERE source_event_id = $1`, transfer) != 1 {
		t.Fatalf("replay: %d %v", st, again)
	}
	// The read says who wrote it and on what authority; the journal says an accounting event posted it.
	st, read := e.call("GET", "/v1/postings/by-source?source_event_id="+transfer, e.tenant, "auditor", nil)
	lineage, _ := read["lineage"].(map[string]any)
	if st != 200 || read["created_by_workload"] != "treasury-svc" || lineage == nil || len(lineage["evidence"].([]any)) != 2 {
		t.Fatalf("by-source: %d %v", st, read)
	}
	if st, j := e.call("GET", "/v1/journals/"+journal, e.tenant, "auditor", nil); st != 200 || j["source_execution_kind"] != "EVENT" {
		t.Fatalf("journal read: %d %v", st, j["source_execution_kind"])
	}
	// A person's execution of the same kind names no workload and no lineage.
	person := uuid.NewString()
	pb := e.transferBody(person, "1.00")
	delete(pb, "lineage")
	if st, b := e.call("POST", "/v1/postings/events", e.tenant, "treasury-executor", pb); st != 201 {
		t.Fatalf("person: %d %v", st, b)
	}
	if got := e.scalar(t, `SELECT concat_ws('|', created_by_workload IS NULL, lineage IS NULL) FROM posting_executions WHERE source_event_id = $1`, person); got != "t|t" {
		t.Fatalf("person's execution: %s", got)
	}
	// The workload gets the person's journal back for that transfer, not a second one.
	st, wb := e.asTreasury(t, "POST", "/v1/postings/events", e.transferBody(person, "1.00"))
	if st != 200 || e.count(t, `SELECT count(*) FROM journal_headers WHERE source_event_id = $1`, person) != 1 || wb["created_by_workload"] != nil {
		t.Fatalf("the person's posting for the workload: %d %v", st, wb)
	}
	// Another tenant's execution under the same id is not this tenant's answer.
	other := tr05b1Setup(t)
	if st, ob := other.asTreasury(t, "POST", "/v1/postings/events", other.transferBody(transfer, "300.25")); st != 201 || ob["journal_id"] == journal {
		t.Fatalf("another tenant: %d %v", st, ob)
	}
}

func TestTR05b1DatabaseGuards(t *testing.T) {
	e := tr05b1Setup(t)
	ins := `INSERT INTO posting_executions (execution_id, tenant_id, legal_entity_id, kind, source_event_id, status, correlation_id, created_at, created_by_principal_id, created_by_workload, lineage)
		VALUES ($1, $2, $3, 'EVENT', $4, 'SUBMITTED', 'c', now(), 'sa-treasury', $5, $6::jsonb)`
	insert := func(wl, lineage any) error {
		return e.asApp(e.tenant, ins, uuid.NewString(), e.tenant, e.entity, uuid.NewString(), wl, lineage)
	}
	good := `{"authorizations":[{"role":"MAKER","principal_id":"m"}],"evidence":[{"kind":"DEBIT_LEG","ref":"s"}]}`
	wantRefused(t, "lineage without a workload", insert(nil, good), "posting_execution_lineage")
	wantRefused(t, "a blank workload", insert(" ", nil), "posting_execution_workload")
	wantRefused(t, "an empty workload", insert("", nil), "posting_execution_workload")
	wantRefused(t, "a padded workload", insert(" treasury-svc", nil), "posting_execution_workload")
	wantRefused(t, "lineage that is a list", insert("treasury-svc", `[]`), "posting_execution_lineage")
	wantRefused(t, "no authorizations", insert("treasury-svc", `{"authorizations":[],"evidence":[{"kind":"K","ref":"r"}]}`), "posting_execution_lineage")
	wantRefused(t, "no authorizations key", insert("treasury-svc", `{"evidence":[{"kind":"K","ref":"r"}]}`), "posting_execution_lineage")
	wantRefused(t, "no evidence", insert("treasury-svc", `{"authorizations":[{"role":"R","principal_id":"p"}]}`), "posting_execution_lineage")
	wantRefused(t, "empty evidence", insert("treasury-svc", `{"authorizations":[{"role":"R","principal_id":"p"}],"evidence":[]}`), "posting_execution_lineage")
	wantRefused(t, "evidence that is an object", insert("treasury-svc", `{"authorizations":[{"role":"R","principal_id":"p"}],"evidence":{}}`), "posting_execution_lineage")
	if err := insert("treasury-svc", nil); err != nil {
		t.Fatalf("a workload's correction (no lineage): %v", err)
	}
	id := uuid.NewString()
	if err := e.asApp(e.tenant, ins, id, e.tenant, e.entity, uuid.NewString(), "treasury-svc", good); err != nil {
		t.Fatalf("a workload's event: %v", err)
	}
	// Written once: who recorded it and on what authority never change; the status still moves.
	wantRefused(t, "rewriting the lineage", e.asApp(e.tenant, `UPDATE posting_executions SET lineage = '{"authorizations":[{"role":"X","principal_id":"y"}],"evidence":[{"kind":"K","ref":"r"}]}' WHERE execution_id = $1`, id), "written once")
	wantRefused(t, "dropping the workload", e.asApp(e.tenant, `UPDATE posting_executions SET created_by_workload = NULL, lineage = NULL WHERE execution_id = $1`, id), "written once")
	wantRefused(t, "renaming the workload", e.asApp(e.tenant, `UPDATE posting_executions SET created_by_workload = 'other-svc' WHERE execution_id = $1`, id), "written once")
	if err := e.asApp(e.tenant, `UPDATE posting_executions SET status = 'FAILED', failure_reason = 'x' WHERE execution_id = $1`, id); err != nil {
		t.Fatalf("a status change: %v", err)
	}
	// Row security: another tenant does not see it.
	if n := e.countAs(uuid.NewString(), `SELECT count(*) FROM posting_executions WHERE execution_id = '`+id+`'`); n != 0 {
		t.Fatalf("another tenant sees %d", n)
	}
	if err := e.asApp(e.tenant, `ALTER TABLE posting_executions DISABLE TRIGGER trg_posting_execution_provenance_immutable`); err == nil {
		t.Fatal("the application role switched the guard off")
	}
}

// 000046 down is refused once a workload recorded an execution (also as the table's owner); with only people's it runs,
// and up again keeps what was recorded in between.
func TestTR05b1MigrationRollback(t *testing.T) {
	_, filename, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(filename), "..", "..", "deployments", "migrations")
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	down, up := read("000046_posting_execution_workload.down.sql"), read("000046_posting_execution_workload.up.sql")
	ctx := context.Background()

	e := tr05b1Setup(t)
	if st, b := e.asTreasury(t, "POST", "/v1/postings/events", e.transferBody(uuid.NewString(), "5.00")); st != 201 {
		t.Fatalf("%d %v", st, b)
	}
	if _, err := e.admin.Exec(ctx, down); err == nil || !strings.Contains(err.Error(), "000046 down refused") {
		t.Fatalf("down with a workload's execution: %v", err)
	}
	conn, err := e.admin.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	for _, q := range []string{
		`DO $$ BEGIN IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'tr05b1_owner') THEN CREATE ROLE tr05b1_owner NOSUPERUSER NOBYPASSRLS; END IF; END $$`,
		`ALTER TABLE posting_executions OWNER TO tr05b1_owner`, `SET ROLE tr05b1_owner`,
	} {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := conn.Exec(ctx, down); err == nil || !strings.Contains(err.Error(), "000046 down refused: 1 posting execution") {
		t.Fatalf("down as the table owner: %v", err)
	}
	for _, q := range []string{`ROLLBACK`, `RESET ROLE`} {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	f := tr05b1Setup(t) // a fresh schema: only people's executions
	if _, err := f.admin.Exec(ctx, down); err != nil {
		t.Fatalf("down with people's executions only: %v", err)
	}
	if got := f.scalar(t, `SELECT relforcerowsecurity::text FROM pg_class WHERE relname = 'posting_executions'`); got != "true" {
		t.Fatalf("a successful down lost FORCE row level security: %s", got)
	}
	if n := f.count(t, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'posting_executions' AND column_name IN ('created_by_workload','lineage')`); n != 0 {
		t.Fatalf("down left %d columns", n)
	}
	// An execution recorded while 000046 is down (by code deployed before it) has neither column.
	legacy := uuid.NewString()
	if err := f.asApp(f.tenant, `INSERT INTO posting_executions (execution_id, tenant_id, legal_entity_id, kind, source_event_id, status, correlation_id, created_at, created_by_principal_id)
		VALUES ($1, $2, $3, 'EVENT', $4, 'SUBMITTED', 'c', now(), 'legacy-person')`, uuid.NewString(), f.tenant, f.entity, legacy); err != nil {
		t.Fatalf("legacy execution: %v", err)
	}
	if _, err := f.admin.Exec(ctx, up); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if got := f.scalar(t, `SELECT concat_ws('|', created_by_principal_id, created_by_workload IS NULL, lineage IS NULL) FROM posting_executions WHERE source_event_id = $1`, legacy); got != "legacy-person|t|t" {
		t.Fatalf("the legacy execution after up: %s", got)
	}
	if st, b := f.asTreasury(t, "POST", "/v1/postings/events", f.transferBody(uuid.NewString(), "3.00")); st != 201 {
		t.Fatalf("the workload after up: %d %v", st, b)
	}
}
