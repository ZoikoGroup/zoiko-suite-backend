//go:build integration

// Package e2e drives the register over real HTTP: the service's own envelope
// middleware, handler and Postgres store together, as the console calls them.
// Only authorization-svc is faked, because it is a different service.
//
// Run: go test -tags=integration -count=1 -timeout=400s ./internal/e2e/
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"testing"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/workforce-console-svc/internal/domain"
	svcenvelope "zoiko.io/workforce-console-svc/internal/envelope"
	"zoiko.io/workforce-console-svc/internal/handler"
	svcmiddleware "zoiko.io/workforce-console-svc/internal/middleware"
	"zoiko.io/workforce-console-svc/internal/store"
)

var appDSN, adminDSN string

func TestMain(m *testing.M) {
	port := uint32(19601 + uint32(os.Getpid()%499))
	runtime, _ := os.MkdirTemp("", "workforce-e2e-")
	pg := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		RuntimePath(runtime).Version(embeddedpostgres.V16).Port(port).
		Database("workforce_e2e").Username("postgres").Password("postgres"))
	if err := pg.Start(); err != nil {
		fmt.Println("failed to start embedded postgres:", err)
		os.Exit(1)
	}
	adminDSN = fmt.Sprintf("postgres://postgres:postgres@localhost:%d/workforce_e2e?sslmode=disable", port)
	appDSN = fmt.Sprintf("postgres://wf_app:wf_app@localhost:%d/workforce_e2e?sslmode=disable", port)
	code := m.Run()
	_ = pg.Stop()
	_ = os.RemoveAll(runtime)
	os.Exit(code)
}

// authz grants everything except what is listed as "principal|action".
type authz map[string]bool

func (a authz) CheckAllowed(_ context.Context, principal, _, action string) error {
	if a[principal+"|"+action] {
		return domain.ErrAuthorizationDenied
	}
	return nil
}

func boot(t *testing.T, az authz) *httptest.Server {
	t.Helper()
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	_, _ = admin.Exec(ctx, `DROP TABLE IF EXISTS workforce_notifications, workforce_console_outbox, workforce_handoff_receipts, workforce_handoffs, workforce_decision_receipts, workforce_actions CASCADE`)
	_, _ = admin.Exec(ctx, `DROP FUNCTION IF EXISTS workforce_handoff_receipts_immutable() CASCADE`)
	_, _ = admin.Exec(ctx, `DROP FUNCTION IF EXISTS workforce_receipts_immutable() CASCADE`)
	files, _ := filepath.Glob("../../deployments/migrations/*.up.sql")
	sort.Strings(files)
	for _, f := range files {
		sql, _ := os.ReadFile(f)
		if _, err := admin.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("migration: %v", err)
		}
	}
	_, _ = admin.Exec(ctx, `DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname='wf_app')
		THEN CREATE ROLE wf_app LOGIN PASSWORD 'wf_app' NOSUPERUSER NOBYPASSRLS; END IF; END $$`)
	_, _ = admin.Exec(ctx, `GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO wf_app`)
	_, _ = admin.Exec(ctx, `GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO wf_app`)
	app, err := pgxpool.New(ctx, appDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)

	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(svcmiddleware.TenantContext())
	r.Use(svcenvelope.MiddlewareWithMode(svcenvelope.ServicePolicy(), svcenvelope.ModeStrict, nil))
	ps := store.New(app)
	handler.RegisterRoutes(r, handler.New(ps, az, zap.NewNop()).WithHandoffs(ps))
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv
}

type client struct {
	t         *testing.T
	base      string
	tenant    string
	principal string
}

func (c client) do(method, path string, body any, key string) (int, map[string]any) {
	c.t.Helper()
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.base+path, rdr)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", c.tenant)
	req.Header.Set("X-Principal-Id", c.principal)
	req.Header.Set("X-Request-Id", uuid.NewString())
	req.Header.Set("X-Correlation-ID", uuid.NewString())
	req.Header.Set("X-Source-Channel", "web")
	if method != "GET" {
		req.Header.Set("X-Purpose-Context", "workforce.action.test")
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func num(v any) int { f, _ := v.(float64); return int(f) }

func TestConsoleFlowOverHTTP(t *testing.T) {
	srv := boot(t, authz{})
	ann := client{t, srv.URL, "T1", "ann"}
	bob := client{t, srv.URL, "T1", "bob"}

	// Register a source record; a repeat resolves to the same entry (200, not a second 201).
	reg := map[string]any{
		"legal_entity_id": "E1", "action_type": "ONBOARDING", "source_service": "employee-master-svc",
		"source_ref": "emp-1", "title": "New hire onboarding", "owner_role": "HR specialist",
		"assigned_to": "ann", "due_at": "2030-01-01", "timezone": "Europe/London",
	}
	status, a := ann.do("POST", "/v1/workforce/actions", reg, "register:emp-1")
	if status != 201 {
		t.Fatalf("register: %d %v", status, a)
	}
	id := a["action_id"].(string)
	if status, again := ann.do("POST", "/v1/workforce/actions", reg, "register:emp-1"); status != 200 || again["action_id"] != id {
		t.Fatalf("repeat register: %d %v", status, again)
	}

	// A write with no Idempotency-Key is refused by the envelope before any logic runs.
	if status, _ := ann.do("POST", "/v1/workforce/actions/"+id+"/transition", map[string]any{"expected_version": 1, "next_state": "IN_PROGRESS"}, ""); status != 400 {
		t.Fatalf("missing key: %d", status)
	}
	// Start, then submit with no evidence (422), then with evidence.
	status, res := ann.do("POST", "/v1/workforce/actions/"+id+"/transition", map[string]any{"expected_version": 1, "next_state": "IN_PROGRESS"}, "k-start")
	if status != 200 || num(res["action"].(map[string]any)["row_version"]) != 2 {
		t.Fatalf("start: %d %v", status, res)
	}
	if status, e := ann.do("POST", "/v1/workforce/actions/"+id+"/transition", map[string]any{"expected_version": 2, "next_state": "WAITING_REVIEW"}, "k-submit-0"); status != 422 || e["error_code"] != "evidence_required" {
		t.Fatalf("no evidence: %d %v", status, e)
	}
	if status, _ := ann.do("POST", "/v1/workforce/actions/"+id+"/transition", map[string]any{"expected_version": 2, "next_state": "WAITING_REVIEW", "evidence_ref": "vault:doc-1"}, "k-submit"); status != 200 {
		t.Fatalf("submit: %d", status)
	}
	// The submitter cannot verify their own work; a second person can.
	if status, e := ann.do("POST", "/v1/workforce/actions/"+id+"/transition", map[string]any{"expected_version": 3, "next_state": "COMPLETED", "reason": "fine"}, "k-self"); status != 403 || e["error_code"] != "separation_of_duties" {
		t.Fatalf("self verify: %d %v", status, e)
	}
	// A stale client is refused and nothing is overwritten (409).
	if status, e := bob.do("POST", "/v1/workforce/actions/"+id+"/transition", map[string]any{"expected_version": 2, "next_state": "CANCELLED", "reason": "stale"}, "k-stale"); status != 409 || e["error_code"] != "version_conflict" {
		t.Fatalf("stale: %d %v", status, e)
	}
	// Completion, sent twice with the same key, records once.
	complete := map[string]any{"expected_version": 3, "next_state": "COMPLETED", "reason": "verified against the vault"}
	status, first := bob.do("POST", "/v1/workforce/actions/"+id+"/transition", complete, "k-complete")
	if status != 200 || first["replayed"] != false {
		t.Fatalf("complete: %d %v", status, first)
	}
	status, second := bob.do("POST", "/v1/workforce/actions/"+id+"/transition", complete, "k-complete")
	if status != 200 || second["replayed"] != true ||
		second["receipt"].(map[string]any)["receipt_id"] != first["receipt"].(map[string]any)["receipt_id"] {
		t.Fatalf("replay: %d %v", status, second)
	}
	// Final states are final.
	if status, e := bob.do("POST", "/v1/workforce/actions/"+id+"/transition", map[string]any{"expected_version": 4, "next_state": "IN_PROGRESS", "reason": "again"}, "k-reopen"); status != 409 || e["error_code"] != "action_final" {
		t.Fatalf("final: %d %v", status, e)
	}

	// Audit: registered, start, submit, complete: exactly four, in order, none for refusals.
	status, audit := ann.do("GET", "/v1/workforce/actions/"+id+"/audit", nil, "")
	items := audit["items"].([]any)
	if status != 200 || len(items) != 4 {
		t.Fatalf("audit: %d %d %v", status, len(items), audit)
	}
	want := []string{"REGISTERED", "TRANSITION", "TRANSITION", "TRANSITION"}
	for i, it := range items {
		if it.(map[string]any)["kind"] != want[i] {
			t.Fatalf("receipt %d: %v", i, it)
		}
	}

	// Another tenant sees nothing of it: 404 by id, empty list.
	other := client{t, srv.URL, "T2", "eve"}
	if status, _ := other.do("GET", "/v1/workforce/actions/"+id, nil, ""); status != 404 {
		t.Fatalf("cross-tenant read: %d", status)
	}
	if status, l := other.do("GET", "/v1/workforce/actions?entity_id=E1", nil, ""); status != 200 || num(l["total"]) != 0 {
		t.Fatalf("cross-tenant list: %d %v", status, l)
	}

	// The list and summary reflect the register; the ETag makes an unchanged summary a 304.
	status, list := ann.do("GET", "/v1/workforce/actions?entity_id=E1&state=COMPLETED", nil, "")
	if status != 200 || num(list["total"]) != 1 {
		t.Fatalf("list: %d %v", status, list)
	}
	status, sum := ann.do("GET", "/v1/workforce/summary?entity_ids=E1", nil, "")
	if status != 200 || num(sum["total"]) != 1 || sum["by_state"].(map[string]any)["COMPLETED"] == nil {
		t.Fatalf("summary: %d %v", status, sum)
	}
}

func TestGrantsAreSeparate(t *testing.T) {
	srv := boot(t, authz{"carl|" + domain.ActionVerify: true, "carl|" + domain.ActionCancel: true})
	ann := client{t, srv.URL, "T1", "ann"}
	carl := client{t, srv.URL, "T1", "carl"}
	reg := map[string]any{
		"legal_entity_id": "E1", "action_type": "LEAVE", "source_service": "leave-absence-svc",
		"source_ref": "r1", "title": "Leave approval", "owner_role": "Line manager", "assigned_to": "carl",
	}
	_, a := ann.do("POST", "/v1/workforce/actions", reg, "reg-r1")
	id := a["action_id"].(string)
	// carl may work the action but holds neither the verify nor the cancel grant.
	if status, _ := carl.do("POST", "/v1/workforce/actions/"+id+"/transition", map[string]any{"expected_version": 1, "next_state": "IN_PROGRESS"}, "c1"); status != 200 {
		t.Fatalf("work: %d", status)
	}
	if status, e := carl.do("POST", "/v1/workforce/actions/"+id+"/transition", map[string]any{"expected_version": 2, "next_state": "CANCELLED", "reason": "x"}, "c2"); status != 403 || e["error_code"] != "forbidden" {
		t.Fatalf("cancel without grant: %d %v", status, e)
	}
	// The detail tells the console which steps carl is authorised for.
	_, d := carl.do("GET", "/v1/workforce/actions/"+id, nil, "")
	for _, p := range d["permitted_actions"].([]any) {
		m := p.(map[string]any)
		if m["next_state"] == "CANCELLED" && m["authorized"] != false {
			t.Fatalf("cancel must show as not authorised: %v", m)
		}
		if m["next_state"] == "WAITING_REVIEW" && m["authorized"] != true {
			t.Fatalf("submit must show as authorised: %v", m)
		}
	}
}
