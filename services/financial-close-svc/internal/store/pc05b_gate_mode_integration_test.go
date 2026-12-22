//go:build integration

// Tracker PC-05b (CTO directive ZS-FIN-CTO-002 D4; SPEC_DEVIATIONS B47): close gate modes per legal entity, book and gate,
// maker-checker approved and versioned, with a weakening needing a change-control reference. These tests run the real
// store against the real migrations, and also attack the database guards with raw SQL (the store is not the only writer
// a database ever has).
package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/financial-close-svc/internal/domain"
	svcmiddleware "zoiko.io/financial-close-svc/internal/middleware"
	"zoiko.io/financial-close-svc/internal/store"
)

const pc05bApprovedEvent = "com.zoikosuite.accounting.close-gate-mode.approved"

func pc05bMode(entity, book, gate, mode, ccr string, until *time.Time) *domain.GateModeSetting {
	m := &domain.GateModeSetting{ModeID: uuid.NewString(), LegalEntityID: entity, BookID: book, Gate: gate, Mode: mode,
		Reason: "dry run", ProvisionalUntil: until, RequestedByPrincipalID: "controller-1", RequestedAt: time.Now().UTC()}
	if ccr != "" {
		m.ChangeControlRef = &ccr
	}
	return m
}

func pc05bRequest(ctx context.Context, s *store.PgStore, m *domain.GateModeSetting) error {
	_, err := s.RequestCloseGateMode(ctx, m, uuid.NewString(), testRequestHash)
	return err
}

func pc05bApprove(ctx context.Context, s *store.PgStore, id, by string) (*domain.GateModeSetting, error) {
	var m domain.GateModeSetting
	_, err := s.ApproveCloseGateMode(ctx, id, by, "ok", time.Now().UTC(), &m, uuid.NewString(), testRequestHash)
	return &m, err
}

// pc05bSet requests and approves a mode, failing the test on any error.
func pc05bSet(t *testing.T, ctx context.Context, s *store.PgStore, m *domain.GateModeSetting) *domain.GateModeSetting {
	t.Helper()
	if err := pc05bRequest(ctx, s, m); err != nil {
		t.Fatal(err)
	}
	got, err := pc05bApprove(ctx, s, m.ModeID, "finance-controls-1")
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func pc05bEvents(t *testing.T, pool *pgxpool.Pool, tenantID, modeID string) []map[string]any {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT convert_from(payload, 'UTF8') FROM eventing_outbox
		WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type = $3`, tenantID, modeID, pc05bApprovedEvent)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw string
		var env map[string]any
		if err := rows.Scan(&raw); err != nil || json.Unmarshal([]byte(raw), &env) != nil {
			t.Fatalf("event: %v %s", err, raw)
		}
		out = append(out, env)
	}
	return out
}

func TestPC05b_RequestApproveVersionsAndPublishes(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	entity := "le-" + uuid.NewString()
	until := time.Now().Add(72 * time.Hour).UTC().Truncate(time.Microsecond)

	// v1: a weakening from the default ENFORCE, so it needs change control.
	m := pc05bMode(entity, "", domain.GateFinancialControl, domain.GateModeObserve, "", &until)
	if err := pc05bRequest(ctx, s, m); !errors.Is(err, domain.ErrGateModeNeedsChangeControl) {
		t.Fatalf("weakening without change control: %v", err)
	}
	m = pc05bMode(entity, "", domain.GateFinancialControl, domain.GateModeObserve, "  CHG-1  ", &until)
	key := uuid.NewString()
	if _, err := s.RequestCloseGateMode(ctx, m, key, testRequestHash); err != nil {
		t.Fatal(err)
	}
	if m.Version != 1 || m.Status != domain.AmendmentStatusPendingApproval || m.ChangeControlRef == nil || *m.ChangeControlRef != "CHG-1" || m.TenantID != tenantID {
		t.Fatalf("requested: %+v", m)
	}
	// A retry with the key replays the same request; a second request of the scope is refused while one is pending.
	again := pc05bMode(entity, "", domain.GateFinancialControl, domain.GateModeObserve, "CHG-1", &until)
	if replay, err := s.RequestCloseGateMode(ctx, again, key, testRequestHash); err != nil || !replay || again.ModeID != m.ModeID {
		t.Fatalf("replay: %v %v %s", replay, err, again.ModeID)
	}
	if err := pc05bRequest(ctx, s, pc05bMode(entity, "", domain.GateFinancialControl, domain.GateModeEnforce, "", nil)); !errors.Is(err, domain.ErrGateModePending) {
		t.Fatalf("second pending: %v", err)
	}
	// Another gate or book of the entity is another scope.
	if err := pc05bRequest(ctx, s, pc05bMode(entity, "STATUTORY", domain.GateFinancialControl, domain.GateModeEnforce, "", nil)); err != nil {
		t.Fatalf("other book: %v", err)
	}
	if _, err := pc05bApprove(ctx, s, m.ModeID, "controller-1"); !errors.Is(err, domain.ErrSelfApproval) {
		t.Fatalf("self approval: %v", err)
	}
	if len(pc05bEvents(t, pool, tenantID, m.ModeID)) != 0 {
		t.Fatal("nothing is published before approval")
	}
	got, err := pc05bApprove(ctx, s, m.ModeID, "finance-controls-1")
	if err != nil || got.Status != domain.AmendmentStatusApproved || got.DecidedByPrincipalID == nil || *got.DecidedByPrincipalID != "finance-controls-1" {
		t.Fatalf("approve: %+v %v", got, err)
	}
	if _, err := pc05bApprove(ctx, s, m.ModeID, "finance-controls-2"); !errors.Is(err, domain.ErrGateModeNotPending) {
		t.Fatalf("approve twice: %v", err)
	}
	evs := pc05bEvents(t, pool, tenantID, m.ModeID)
	if len(evs) != 1 {
		t.Fatalf("%d approved events", len(evs))
	}
	data := evs[0]["data"].(map[string]any)
	if data["mode"] != domain.GateModeObserve || data["previous_mode"] != "ENFORCE (no mode recorded)" || data["version"] != float64(1) ||
		data["change_control_ref"] != "CHG-1" || data["approved_by_principal_id"] != "finance-controls-1" || data["book_id"] != "" ||
		data["provisional_until"] == nil || evs[0]["legal_entity_id"] != entity || evs[0]["schema_version"] != "1.0.0" {
		t.Fatalf("approved event: %v", evs[0])
	}

	// v2 back to ENFORCE is a strengthening: no change control.
	v2 := pc05bSet(t, ctx, s, pc05bMode(entity, "", domain.GateFinancialControl, domain.GateModeEnforce, "", nil))
	if v2.Version != 2 {
		t.Fatalf("v2: %+v", v2)
	}
	if d := pc05bEvents(t, pool, tenantID, v2.ModeID)[0]["data"].(map[string]any); d["previous_mode"] != domain.GateModeObserve {
		t.Fatalf("v2 event: %v", d)
	}
	// A rejected request leaves the version sequence alone.
	r := pc05bMode(entity, "", domain.GateFinancialControl, domain.GateModeOff, "CHG-2", &until)
	if err := pc05bRequest(ctx, s, r); err != nil || r.Version != 3 {
		t.Fatalf("v3 request: %v %d", err, r.Version)
	}
	var rej domain.GateModeSetting
	if _, err := s.RejectCloseGateMode(ctx, r.ModeID, "controller-1", "withdrawn", time.Now().UTC(), &rej, uuid.NewString(), testRequestHash); err != nil || rej.Status != domain.AmendmentStatusRejected {
		t.Fatalf("reject: %v %+v", err, rej)
	}
	next := pc05bMode(entity, "", domain.GateFinancialControl, domain.GateModeEnforce, "", nil)
	if err := pc05bRequest(ctx, s, next); err != nil || next.Version != 3 {
		t.Fatalf("after reject: %v %d", err, next.Version)
	}

	list, err := s.ListCloseGateModes(ctx, entity)
	if err != nil || len(list) != 5 {
		t.Fatalf("history: %d %v", len(list), err)
	}
	approved, err := s.ApprovedCloseGateModes(ctx, entity, domain.GateFinancialControl)
	if err != nil || len(approved) != 1 || approved[0].ModeID != v2.ModeID {
		t.Fatalf("approved: %+v %v", approved, err)
	}
	if other, err := s.ApprovedCloseGateModes(ctx, entity, domain.GateSubledgerControl); err != nil || len(other) != 0 {
		t.Fatalf("other gate: %+v %v", other, err)
	}
}

// The latest approved row of each book is returned, so the handler can apply the strictest.
func TestPC05b_ApprovedModesPerBook(t *testing.T) {
	_, s, ctx, _ := pc03aStore(t)
	entity := "le-" + uuid.NewString()
	until := time.Now().Add(time.Hour)
	pc05bSet(t, ctx, s, pc05bMode(entity, "", domain.GateSubledgerControl, domain.GateModeOff, "CHG", &until))
	pc05bSet(t, ctx, s, pc05bMode(entity, "", domain.GateSubledgerControl, domain.GateModeObserve, "", &until))
	book := pc05bSet(t, ctx, s, pc05bMode(entity, "STATUTORY", domain.GateSubledgerControl, domain.GateModeEnforce, "", nil))
	rows, err := s.ApprovedCloseGateModes(ctx, entity, domain.GateSubledgerControl)
	if err != nil || len(rows) != 2 {
		t.Fatalf("%+v %v", rows, err)
	}
	for _, r := range rows {
		if (r.BookID == "" && (r.Mode != domain.GateModeObserve || r.Version != 2)) || (r.BookID == "STATUTORY" && r.ModeID != book.ModeID) {
			t.Fatalf("row: %+v", r)
		}
	}
}

func TestPC05b_TenantIsolation(t *testing.T) {
	_, s, ctx, _ := pc03aStore(t)
	entity := "le-" + uuid.NewString()
	m := pc05bSet(t, ctx, s, pc05bMode(entity, "", domain.GateFinancialControl, domain.GateModeEnforce, "", nil))
	other := svcmiddleware.WithTenant(context.Background(), uuid.NewString())
	if _, err := s.GetCloseGateMode(other, m.ModeID); !errors.Is(err, domain.ErrGateModeNotFound) {
		t.Fatalf("other tenant read: %v", err)
	}
	if rows, err := s.ApprovedCloseGateModes(other, entity, domain.GateFinancialControl); err != nil || len(rows) != 0 {
		t.Fatalf("other tenant approved: %d %v", len(rows), err)
	}
	if rows, err := s.ListCloseGateModes(other, entity); err != nil || len(rows) != 0 {
		t.Fatalf("other tenant list: %d %v", len(rows), err)
	}
	if _, err := pc05bApprove(other, s, m.ModeID, "x"); !errors.Is(err, domain.ErrGateModeNotFound) {
		t.Fatalf("other tenant approve: %v", err)
	}
	// The other tenant's own sequence for the same entity name starts at 1.
	mine := pc05bMode(entity, "", domain.GateFinancialControl, domain.GateModeEnforce, "", nil)
	if err := pc05bRequest(other, s, mine); err != nil || mine.Version != 1 {
		t.Fatalf("other tenant request: %v %d", err, mine.Version)
	}
	if _, err := s.GetCloseGateMode(context.Background(), m.ModeID); err == nil {
		t.Fatal("no tenant in context must not read")
	}
}

// Two approvers race on one request; two requesters race on one scope: exactly one wins each time.
func TestPC05b_ConcurrentDecisions(t *testing.T) {
	_, s, ctx, _ := pc03aStore(t)
	entity := "le-" + uuid.NewString()
	m := pc05bMode(entity, "", domain.GateFinancialControl, domain.GateModeEnforce, "", nil)
	if err := pc05bRequest(ctx, s, m); err != nil {
		t.Fatal(err)
	}
	race := func(n int, f func(i int) error) (ok int, errs []error) {
		var mu sync.Mutex
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				err := f(i)
				mu.Lock()
				defer mu.Unlock()
				if err == nil {
					ok++
				} else {
					errs = append(errs, err)
				}
			}(i)
		}
		wg.Wait()
		return ok, errs
	}
	ok, errs := race(6, func(i int) error {
		_, err := pc05bApprove(ctx, s, m.ModeID, "approver-"+string(rune('a'+i)))
		return err
	})
	for _, err := range errs {
		if !errors.Is(err, domain.ErrGateModeNotPending) {
			t.Fatalf("approve race: %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("approve race: %d winners", ok)
	}
	ok, errs = race(6, func(int) error {
		return pc05bRequest(ctx, s, pc05bMode(entity, "", domain.GateFinancialControl, domain.GateModeEnforce, "", nil))
	})
	for _, err := range errs {
		if !errors.Is(err, domain.ErrGateModePending) {
			t.Fatalf("request race: %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("request race: %d winners", ok)
	}
}

// The database refuses what the store refuses, for a writer that is not the store.
func TestPC05b_DatabaseGuards(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	entity := "le-" + uuid.NewString()
	bg := context.Background()
	insert := func(mode, status string, version int, ccr, until any, decider any) error {
		var decidedAt *time.Time
		if decider != nil {
			now := time.Now()
			decidedAt = &now
		}
		_, err := pool.Exec(bg, `INSERT INTO close_gate_modes (mode_id, tenant_id, legal_entity_id, book_id, gate, mode, version,
			status, reason, provisional_until, change_control_ref, requested_by_principal_id, requested_at,
			decided_by_principal_id, decided_at)
			VALUES ($1, $2, $3, '', 'FINANCIAL_CONTROL', $4, $5, $6, 'raw', $7, $8, 'controller-1', now(), $9, $10)`,
			uuid.NewString(), tenantID, entity, mode, version, status, until, ccr, decider, decidedAt)
		return err
	}
	future := time.Now().Add(time.Hour)
	for _, c := range []struct {
		name string
		err  error
		code string
	}{
		{"weakening approved without change control", insert("OFF", "APPROVED", 1, nil, future, "approver-2"), "P0001"},
		{"blank change control", insert("OFF", "APPROVED", 1, "  ", future, "approver-2"), "P0001"},
		{"version gap", insert("ENFORCE", "APPROVED", 2, nil, nil, "approver-2"), "P0001"},
		{"self approval", insert("ENFORCE", "APPROVED", 1, nil, nil, "controller-1"), "23514"},
		{"approved without a decider", insert("ENFORCE", "APPROVED", 1, nil, nil, nil), "23514"},
		{"pending with a decider", insert("ENFORCE", "PENDING_APPROVAL", 1, nil, nil, "approver-2"), "23514"},
		{"provisional enforce", insert("ENFORCE", "PENDING_APPROVAL", 1, nil, future, nil), "23514"},
		{"provisional in the past", insert("OFF", "PENDING_APPROVAL", 1, "CHG", time.Now().Add(-time.Hour), nil), "23514"},
		{"unknown mode", insert("AUDIT", "PENDING_APPROVAL", 1, nil, nil, nil), "23514"},
	} {
		if pc04Code(c.err) != c.code {
			t.Errorf("%s: want %s, got %v", c.name, c.code, c.err)
		}
	}
	if err := insert("OFF", "PENDING_APPROVAL", 1, "CHG", future, nil); err != nil {
		t.Fatal(err)
	}
	if err := insert("OFF", "PENDING_APPROVAL", 1, "CHG", future, nil); !strings.Contains(errString(err), "idx_close_gate_modes_one_pending") {
		t.Fatalf("second pending: %v", err)
	}

	m := pc05bSet(t, ctx, s, pc05bMode("le-"+uuid.NewString(), "", domain.GateFinancialControl, domain.GateModeEnforce, "", nil))
	for name, q := range map[string]string{
		"redecide":         `UPDATE close_gate_modes SET status = 'REJECTED', decision_reason = 'x' WHERE mode_id = $1`,
		"rewrite the mode": `UPDATE close_gate_modes SET mode = 'OFF' WHERE mode_id = $1`,
	} {
		if _, err := pool.Exec(bg, q, m.ModeID); err == nil || !strings.Contains(err.Error(), "is already APPROVED") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A row no idempotency claim points at (so no foreign key stands in for the trigger) is still never deleted.
	var raw string
	if err := pool.QueryRow(bg, `SELECT mode_id::text FROM close_gate_modes WHERE tenant_id = $1 AND legal_entity_id = $2`,
		tenantID, entity).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(bg, `DELETE FROM close_gate_modes WHERE mode_id = $1`, raw); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Errorf("delete: %v", err)
	}
	// Approving by UPDATE is held to the same rules as approving by INSERT: a weakening without change control is refused.
	weak := pc05bMode("le-"+uuid.NewString(), "", domain.GateFinancialControl, domain.GateModeOff, "", nil)
	if _, err := pool.Exec(bg, `INSERT INTO close_gate_modes (mode_id, tenant_id, legal_entity_id, book_id, gate, mode, version,
		status, reason, requested_by_principal_id, requested_at) VALUES ($1, $2, $3, '', 'FINANCIAL_CONTROL', 'OFF', 1,
		'PENDING_APPROVAL', 'raw', 'controller-1', now())`, weak.ModeID, tenantID, weak.LegalEntityID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(bg, `UPDATE close_gate_modes SET status = 'APPROVED', decided_by_principal_id = 'approver-2',
		decided_at = now() WHERE mode_id = $1`, weak.ModeID); pc04Code(err) != "P0001" || !strings.Contains(err.Error(), "change-control") {
		t.Errorf("approve a weakening by UPDATE: %v", err)
	}
	p := pc05bMode("le-"+uuid.NewString(), "", domain.GateFinancialControl, domain.GateModeEnforce, "", nil)
	if err := pc05bRequest(ctx, s, p); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(bg, `UPDATE close_gate_modes SET reason = 'edited' WHERE mode_id = $1`, p.ModeID); err == nil {
		t.Error("a pending request's reason must not change")
	}
}

// An approved version appearing outside the store between request and approval makes the request stale.
func TestPC05b_StaleRequest(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	entity := "le-" + uuid.NewString()
	m := pc05bMode(entity, "", domain.GateFinancialControl, domain.GateModeEnforce, "", nil)
	if err := pc05bRequest(ctx, s, m); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), `INSERT INTO close_gate_modes (mode_id, tenant_id, legal_entity_id, book_id,
		gate, mode, version, status, reason, requested_by_principal_id, requested_at, decided_by_principal_id, decided_at)
		VALUES ($1, $2, $3, '', 'FINANCIAL_CONTROL', 'ENFORCE', 1, 'APPROVED', 'raw', 'a', now(), 'b', now())`,
		uuid.NewString(), tenantID, entity); err != nil {
		t.Fatal(err)
	}
	if _, err := pc05bApprove(ctx, s, m.ModeID, "finance-controls-1"); !errors.Is(err, domain.ErrGateModeStale) {
		t.Fatalf("stale: %v", err)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestPC05b_MigrationDownAndUp(t *testing.T) {
	pool, s, ctx, _ := pc03aStore(t)
	read := func(n string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", "deployments", "migrations", n))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	down, up := read("000039_close_gate_modes.down.sql"), read("000039_close_gate_modes.up.sql")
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
	pc05bSet(t, ctx, s, pc05bMode("le-"+uuid.NewString(), "", domain.GateFinancialControl, domain.GateModeEnforce, "", nil))
	if err := run(down); err == nil || !strings.Contains(err.Error(), "cannot roll back 000039") {
		t.Fatalf("down with a recorded mode: %v", err)
	}
	if err := run(`SET LOCAL session_replication_role = replica`, `DELETE FROM close_gate_modes`,
		`DELETE FROM command_idempotency WHERE close_gate_mode_id IS NOT NULL`, down, up, down, up); err != nil {
		t.Fatalf("down/up with no mode: %v", err)
	}
}
