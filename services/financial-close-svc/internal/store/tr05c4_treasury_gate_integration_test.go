//go:build integration

// Tracker TR-05c4 (CTO directive ZS-FIN-CTO-002 T8; SPEC_DEVIATIONS B48): TREASURY_TRANSFER is a close gate in PC-05b's
// register (migration 000040). The store is unchanged; these tests check the database admits the gate, the approval event
// matches its 1.1.0 contract, and 000040's down.
package store_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"zoiko.io/financial-close-svc/internal/domain"
)

func TestTR05c4_TheTreasuryGateIsRecordedAndPublished(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	entity := "le-" + uuid.NewString()
	got := pc05bSet(t, ctx, s, pc05bMode(entity, "", domain.GateTreasuryTransfer, domain.GateModeEnforce, "", nil))
	if got.Gate != domain.GateTreasuryTransfer || got.Version != 1 || got.Status != domain.AmendmentStatusApproved {
		t.Fatalf("approved: %+v", got)
	}
	rows, err := s.ApprovedCloseGateModes(ctx, entity, domain.GateTreasuryTransfer)
	if err != nil || len(rows) != 1 || rows[0].ModeID != got.ModeID {
		t.Fatalf("approved modes: %+v %v", rows, err)
	}
	// Each gate is its own scope: the treasury mode is not the financial-control gate's.
	if rows, err := s.ApprovedCloseGateModes(ctx, entity, domain.GateFinancialControl); err != nil || len(rows) != 0 {
		t.Fatalf("financial-control modes: %+v %v", rows, err)
	}
	events := pc05bEvents(t, pool, tenantID, got.ModeID)
	if len(events) != 1 || events[0]["schema_version"] != "1.1.0" {
		t.Fatalf("event: %+v", events)
	}
	if data, _ := events[0]["data"].(map[string]any); data == nil || data["gate"] != domain.GateTreasuryTransfer {
		t.Fatalf("event data: %+v", events[0])
	}
	// The published contract names exactly the gates the domain accepts (the shared contract check does not read enums).
	raw, err := os.ReadFile(filepath.Join("..", "..", "contracts", "events", "accounting.close-gate-mode.approved.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var contract struct {
		Properties struct {
			Gate struct {
				Enum []string `json:"enum"`
			} `json:"gate"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &contract); err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, g := range contract.Properties.Gate.Enum {
		if !domain.ValidGate(g) {
			t.Errorf("contract lists gate %q the domain refuses", g)
		}
		listed[g] = true
	}
	for _, g := range []string{domain.GateFinancialControl, domain.GateSubledgerControl, domain.GateTreasuryTransfer} {
		if !listed[g] {
			t.Errorf("contract does not list gate %q", g)
		}
	}
	// Any other gate name is refused by the database, whoever writes.
	_, err = pool.Exec(context.Background(), `INSERT INTO close_gate_modes (mode_id, tenant_id, legal_entity_id, book_id, gate, mode,
		version, status, reason, requested_by_principal_id, requested_at)
		VALUES ($1, $2, $3, '', 'TREASURY', 'ENFORCE', 1, 'PENDING_APPROVAL', 'raw', 'controller-1', now())`, uuid.NewString(), tenantID, entity)
	if pc04Code(err) != "23514" {
		t.Fatalf("unknown gate: %v", err)
	}
}

func TestTR05c4_MigrationDownAndUp(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	read := func(n string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", "deployments", "migrations", n))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	down, up := read("000040_close_gate_treasury_transfer.down.sql"), read("000040_close_gate_treasury_transfer.up.sql")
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
	entity := "le-" + uuid.NewString()
	pc05bSet(t, ctx, s, pc05bMode(entity, "", domain.GateTreasuryTransfer, domain.GateModeEnforce, "", nil))
	if err := run(down); err == nil || !strings.Contains(err.Error(), "cannot roll back 000040: 1 TREASURY_TRANSFER") {
		t.Fatalf("down with a treasury mode: %v", err)
	}
	// Run by the table's owner without an RLS bypass and no tenant: row security is lifted for the count, so it still sees
	// the mode and refuses.
	if _, err := pool.Exec(bg, `DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tr05c4_owner') THEN
		CREATE ROLE tr05c4_owner NOSUPERUSER NOBYPASSRLS; END IF; END $$`); err != nil {
		t.Fatal(err)
	}
	if err := run(`ALTER TABLE close_gate_modes OWNER TO tr05c4_owner`, `SET LOCAL ROLE tr05c4_owner`, down); err == nil ||
		!strings.Contains(err.Error(), "cannot roll back 000040") {
		t.Fatalf("down as the owner: %v", err)
	}
	// The other gates' modes do not hold it back; after down the old rule refuses the treasury gate, and up admits it again.
	pc05bSet(t, ctx, s, pc05bMode(entity, "", domain.GateFinancialControl, domain.GateModeEnforce, "", nil))
	clear := []string{`SET LOCAL session_replication_role = replica`,
		`DELETE FROM command_idempotency WHERE close_gate_mode_id IN (SELECT mode_id FROM close_gate_modes WHERE gate = 'TREASURY_TRANSFER')`,
		`DELETE FROM close_gate_modes WHERE gate = 'TREASURY_TRANSFER'`, `SET LOCAL session_replication_role = origin`}
	insert := `INSERT INTO close_gate_modes (mode_id, tenant_id, legal_entity_id, book_id, gate, mode, version, status, reason,
		requested_by_principal_id, requested_at) VALUES ('` + uuid.NewString() + `', '` + tenantID + `', 'le-x', '', 'TREASURY_TRANSFER',
		'ENFORCE', 1, 'PENDING_APPROVAL', 'raw', 'controller-1', now())`
	if err := run(append(clear, down, insert)...); pc04Code(err) != "23514" {
		t.Fatalf("treasury gate after down: %v", err)
	}
	if err := run(append(clear, down, up, insert)...); err != nil {
		t.Fatalf("down/up: %v", err)
	}
}
