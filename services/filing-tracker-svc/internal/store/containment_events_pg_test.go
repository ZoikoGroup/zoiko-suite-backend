package store_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"zoiko.io/filing-tracker-svc/internal/containment"
)

type ctOutboxRow struct {
	eventType, aggregateType, aggregateID, legalEntity string
	payload                                            map[string]any
}

func TestPgContainment_EveryChangeWritesItsEventToTheOutboxInTheSameTransaction(t *testing.T) {
	s, pool := containmentStore(t)
	ctx := ctxTenant("tenant-a")
	read := func() []ctOutboxRow {
		rows, err := pool.Query(context.Background(), `SELECT event_type, aggregate_type, aggregate_id, legal_entity_id, payload
			FROM outbox_events WHERE tenant_id='tenant-a' ORDER BY created_at, outbox_event_id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []ctOutboxRow
		for rows.Next() {
			var r ctOutboxRow
			var raw []byte
			if err := rows.Scan(&r.eventType, &r.aggregateType, &r.aggregateID, &r.legalEntity, &raw); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &r.payload); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		return out
	}

	sw := ctPropose(t, s, ctx, "le-1", containment.ClassPermitEvidenceVerification)
	if _, err := s.Propose(ctx, containment.ProposeRequest{LegalEntityID: "le-1", CommandClass: containment.ClassPermitEvidenceVerification,
		Purpose: "a duplicate proposal", ExpiresAt: sw.ExpiresAt}, ctActor("req-2")); err == nil {
		t.Fatal("duplicate open proposal accepted")
	}
	if n := len(read()); n != 1 {
		t.Fatalf("a refused (rolled back) command left %d outbox rows, want exactly the one proposal event", n)
	}
	eng, err := s.Approve(ctx, sw.SwitchID, sw.RowVersion, ctActor("appr-1"))
	if err != nil {
		t.Fatal(err)
	}
	rv, err := s.Review(ctx, sw.SwitchID, eng.RowVersion, "ev-1", "rev-1", ctActor("reviewer-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Restore(ctx, sw.SwitchID, rv.RowVersion, "recon-1", ctActor("restorer-1")); err != nil {
		t.Fatal(err)
	}
	other := ctPropose(t, s, ctx, "le-2", containment.ClassPermitConflictResolution)
	if _, err := s.Cancel(ctx, other.SwitchID, other.RowVersion, ctActor("req-1")); err != nil {
		t.Fatal(err)
	}

	want := []struct{ legacy, canonical string }{
		{"containment.switch.requested", "com.zoikosuite.legal.filing-containment.requested"},
		{"containment.switch.engaged", "com.zoikosuite.legal.filing-containment.engaged"},
		{"containment.switch.reviewed", "com.zoikosuite.legal.filing-containment.reviewed"},
		{"containment.switch.restored", "com.zoikosuite.legal.filing-containment.restored"},
		{"containment.switch.requested", "com.zoikosuite.legal.filing-containment.requested"},
		{"containment.switch.cancelled", "com.zoikosuite.legal.filing-containment.cancelled"},
	}
	got := read()
	if len(got) != len(want) {
		t.Fatalf("outbox has %d rows, want %d", len(got), len(want))
	}
	for i, w := range want {
		r := got[i]
		if r.eventType != w.legacy || r.aggregateType != "filing_containment_switch" || r.legalEntity == "" || r.payload["event_type"] != w.legacy {
			t.Errorf("row %d: %+v", i, r)
		}
		if !strings.Contains(string(mustJSON(r.payload)), w.canonical) {
			t.Errorf("row %d: canonical type %s missing from the sealed envelope", i, w.canonical)
		}
		if id, _ := r.payload["event_id"].(string); !strings.HasPrefix(id, "evt-") {
			t.Errorf("row %d: event_id %q is not derived from the outbox row id", i, id)
		}
		if r.payload["switch_id"] == nil || r.payload["tenant_switch_id"] != nil {
			t.Errorf("row %d: a per-entity event carries switch_id only: %v", i, r.payload)
		}
	}
	if got[0].aggregateID != sw.SwitchID || got[4].aggregateID != other.SwitchID {
		t.Errorf("aggregate ids: %s %s", got[0].aggregateID, got[4].aggregateID)
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

// 000018 up / down / up: the down is refused while a switch is open (a rollback can never silently release a containment),
// works once everything is restored, and the up can be applied again.
func TestPgContainment_Migration000018_UpDownUp(t *testing.T) {
	s, pool := containmentStore(t)
	ctx := ctxTenant("tenant-a")
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "../../deployments/migrations")
	read := func(n string) string {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	up, down := read("000018_containment_switches.up.sql"), read("000018_containment_switches.down.sql")

	sw := ctEngage(t, s, ctx, "le-1", containment.ClassPermitEvidenceVerification)
	if _, err := pool.Exec(context.Background(), down); err == nil || !strings.Contains(err.Error(), "000018 down refused") {
		t.Fatalf("down must be refused while a switch is engaged: %v", err)
	}
	if err := s.Check(ctx, "le-1", containment.ClassPermitEvidenceVerification); !ctIsContained(err) {
		t.Fatalf("a refused down released the containment: %v", err)
	}
	rv, err := s.Review(ctx, sw.SwitchID, sw.RowVersion, "ev-1", "rev-1", ctActor("reviewer-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Restore(ctx, sw.SwitchID, rv.RowVersion, "recon-1", ctActor("restorer-1")); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), down); err != nil {
		t.Fatalf("down after restore: %v", err)
	}
	var exists bool
	_ = pool.QueryRow(context.Background(), `SELECT to_regclass('legal_containment_switches') IS NOT NULL`).Scan(&exists)
	if exists {
		t.Fatal("down left the switch table behind")
	}
	// with the table gone every gated command fails closed
	wantErr := s.Check(ctx, "le-1", containment.ClassPermitEvidenceVerification)
	ctWantCoded(t, wantErr, containment.ErrUnavailable)
	if _, err := pool.Exec(context.Background(), up); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if err := s.Check(ctx, "le-1", containment.ClassPermitEvidenceVerification); err != nil {
		t.Fatalf("after up the class is not contained: %v", err)
	}
	ctPropose(t, s, ctx, "le-1", containment.ClassPermitEvidenceVerification)
}
