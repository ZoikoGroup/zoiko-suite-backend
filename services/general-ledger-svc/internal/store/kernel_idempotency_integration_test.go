package store_test

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// Tracker ID-09: RunReconciliation and CreateBalanceSnapshot claim the caller's Idempotency-Key, so a retry after a lost response
// returns the run or snapshot already made instead of creating a second one (and, for a break, raising the case again).

func (w *w2) snapshotKey(key, purpose string) (int, map[string]any) {
	return w.callKey("POST", "/v1/balance-snapshots", w.tenant, "close-svc", key, map[string]any{"book_id": w.book, "fiscal_period": "2026-03", "purpose": purpose})
}

func (w *w2) reconKey(key, total string) (int, map[string]any) {
	return w.callKey("POST", "/v1/reconciliation-runs", w.tenant, "recon-runner", key, map[string]any{"reconciliation_type": "AR_GL", "book_id": w.book,
		"fiscal_period": "2026-03", "as_of": "2026-03-31", "population_a": map[string]any{"source": "subledger", "reference": "aging-1", "total": total, "count": 3}})
}

const (
	evSnapshotSigned = "com.zoikosuite.accounting.kernel.balance-snapshot.signed"
	evBreakRaised    = "com.zoikosuite.accounting.kernel.reconciliation.break-raised"
)

func TestBalanceSnapshot_IdempotencyKeyReplaysTheSnapshot(t *testing.T) {
	w := w2Setup(t)
	w.post(t, "AR.INVOICE_ISSUED", "CUST-1", inv("120.00", "100.00", "20.00"))

	st, first := w.snapshotKey("snap-key-1", "AD_HOC")
	if st != http.StatusCreated {
		t.Fatalf("first: %d %v", st, first)
	}
	// a posting between the two calls: a replay must return the first snapshot, not take a new one of the moved ledger
	w.post(t, "AR.INVOICE_ISSUED", "CUST-2", inv("60.00", "50.00", "10.00"))
	st, again := w.snapshotKey("snap-key-1", "AD_HOC")
	if st != http.StatusOK || again["snapshot_id"] != first["snapshot_id"] || again["content_hash"] != first["content_hash"] || again["ledger_watermark"] != first["ledger_watermark"] {
		t.Fatalf("retry: expected 200 with the first snapshot, got %d %v", st, again)
	}
	if n := w.count(t, `SELECT count(*) FROM balance_snapshots`); n != 1 {
		t.Fatalf("expected 1 snapshot, found %d", n)
	}
	if n := w.count(t, `SELECT count(*) FROM eventing_outbox WHERE event_type=$1`, evSnapshotSigned); n != 1 {
		t.Fatalf("expected 1 signed event, found %d", n)
	}

	// the same key with another request is refused, not replayed and not executed
	if st, b := w.snapshotKey("snap-key-1", "CLOSE"); st != http.StatusConflict {
		t.Fatalf("same key, other request: expected 409, got %d %v", st, b)
	}
	// a new key is a new snapshot
	if st, b := w.snapshotKey("snap-key-2", "AD_HOC"); st != http.StatusCreated || b["snapshot_id"] == first["snapshot_id"] {
		t.Fatalf("new key: %d %v", st, b)
	}
	// no key, or one the claim column cannot hold, is refused before anything is read
	if st, _ := w.snapshotKey("", "AD_HOC"); st != http.StatusBadRequest {
		t.Fatalf("no key: expected 400, got %d", st)
	}
	long := make([]byte, 256)
	for i := range long {
		long[i] = 'k'
	}
	if st, _ := w.snapshotKey(string(long), "AD_HOC"); st != http.StatusBadRequest {
		t.Fatalf("over-long key: expected 400, got %d", st)
	}
	if n := w.count(t, `SELECT count(*) FROM balance_snapshots`); n != 2 {
		t.Fatalf("expected 2 snapshots (key-1, key-2), found %d", n)
	}
}

func TestReconciliationRun_IdempotencyKeyReplaysTheRunAndRaisesTheBreakOnce(t *testing.T) {
	w := w2Setup(t)
	w.post(t, "AR.INVOICE_ISSUED", "CUST-1", inv("120.00", "100.00", "20.00"))

	st, first := w.reconKey("recon-key-1", "130.00")
	if st != http.StatusCreated || first["status"] != "BREAK" {
		t.Fatalf("first: %d %v", st, first)
	}
	st, again := w.reconKey("recon-key-1", "130.00")
	if st != http.StatusOK || again["reconciliation_run_id"] != first["reconciliation_run_id"] || again["status"] != "BREAK" {
		t.Fatalf("retry: expected 200 with the first run, got %d %v", st, again)
	}
	if n := w.count(t, `SELECT count(*) FROM reconciliation_runs`); n != 1 {
		t.Fatalf("expected 1 run, found %d", n)
	}
	if n := w.count(t, `SELECT count(*) FROM reconciliation_case_events`); n != 1 {
		t.Fatalf("expected the case raised once, found %d case events", n)
	}
	if n := w.count(t, `SELECT count(*) FROM eventing_outbox WHERE event_type=$1`, evBreakRaised); n != 1 {
		t.Fatalf("expected 1 break-raised event, found %d", n)
	}

	// another request under the same key, or the key of another command, is refused
	if st, b := w.reconKey("recon-key-1", "140.00"); st != http.StatusConflict {
		t.Fatalf("same key, other request: expected 409, got %d %v", st, b)
	}
	if st, _ := w.snapshotKey("snap-key-x", "AD_HOC"); st != http.StatusCreated {
		t.Fatalf("snapshot: %d", st)
	}
	if st, b := w.reconKey("snap-key-x", "130.00"); st != http.StatusConflict {
		t.Fatalf("a snapshot's key on a reconciliation: expected 409, got %d %v", st, b)
	}
	if st, _ := w.reconKey("", "130.00"); st != http.StatusBadRequest {
		t.Fatalf("no key: expected 400, got %d", st)
	}
	if n := w.count(t, `SELECT count(*) FROM reconciliation_runs`); n != 1 {
		t.Fatalf("refused requests must create nothing: %d runs", n)
	}
	// the claim is tenant-scoped: another tenant's lookup of the same key finds nothing
	if c, err := w.repo.CommandClaim(context.Background(), uuid.NewString(), "recon-key-1"); err != nil || c != nil {
		t.Fatalf("another tenant sees the claim: %v %v", c, err)
	}
}

// Concurrent retries with one key: exactly one run is created and every request gets it.
func TestReconciliationRun_ConcurrentRetriesCreateOneRun(t *testing.T) {
	w := w2Setup(t)
	w.post(t, "AR.INVOICE_ISSUED", "CUST-1", inv("120.00", "100.00", "20.00"))

	const n = 8
	var wg sync.WaitGroup
	codes, ids := make([]int, n), make([]any, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			st, b := w.reconKey("race-key", "130.00")
			codes[i], ids[i] = st, b["reconciliation_run_id"]
		}(i)
	}
	wg.Wait()
	created := 0
	for i := 0; i < n; i++ {
		switch codes[i] {
		case http.StatusCreated:
			created++
		case http.StatusOK:
		default:
			t.Fatalf("request %d: %d", i, codes[i])
		}
		if ids[i] != ids[0] {
			t.Fatalf("request %d got run %v, request 0 got %v", i, ids[i], ids[0])
		}
	}
	if created != 1 {
		t.Fatalf("expected exactly one 201, got %d", created)
	}
	if c := w.count(t, `SELECT count(*) FROM reconciliation_runs`); c != 1 {
		t.Fatalf("expected 1 run, found %d", c)
	}
	if c := w.count(t, `SELECT count(*) FROM reconciliation_case_events`); c != 1 {
		t.Fatalf("expected the case raised once, found %d", c)
	}
}
