//go:build integration

package store_test

// ID-13: ACC-15 GenerateTrialBalance claims its Idempotency-Key. A retry returns the dataset the key compiled, with no
// second dataset or trial-balance.generated event; the same key for another request is refused.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/general-ledger-svc/internal/domain"
)

const tbGenerated = "com.zoikosuite.accounting.kernel.trial-balance.generated"

// tbCounts is how many datasets and generated events the fixture's tenant has.
func (f *w4Fixture) tbCounts(t *testing.T) (datasets, events int) {
	t.Helper()
	ctx := context.Background()
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM trial_balance_snapshots WHERE tenant_id = $1`, f.tenant).Scan(&datasets); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM eventing_outbox WHERE tenant_id = $1 AND event_type = $2`, f.tenant, tbGenerated).Scan(&events); err != nil {
		t.Fatal(err)
	}
	return datasets, events
}

func TestCompileTrialBalanceIdempotency_ARetryReplaysTheDatasetItCompiled(t *testing.T) {
	f := newW4Fixture(t)
	d := domain.NewDate(2026, 9, 3)
	f.journal(t, "2026-09", "USD", d, dr("1200", 100.10), cr("4000", 100.10))
	key := uuid.NewString()

	first, replayed, err := f.s.CompileTrialBalance(f.ctx, f.tenant, f.entity, "2026-09", "", "preparer-1", key)
	if err != nil || replayed {
		t.Fatalf("first compile: replayed=%v err=%v", replayed, err)
	}
	// The ledger moves on; a retry still answers what the request compiled.
	f.journal(t, "2026-09", "USD", d, dr("1200", 5), cr("4000", 5))
	again, replayed, err := f.s.CompileTrialBalance(f.ctx, f.tenant, f.entity, "2026-09", "", "preparer-1", key)
	if err != nil || !replayed {
		t.Fatalf("retry: replayed=%v err=%v", replayed, err)
	}
	if again.TrialBalanceSnapshotID != first.TrialBalanceSnapshotID || again.LedgerWatermark != first.LedgerWatermark ||
		*again.TotalDebit != "100.10" || len(again.Lines) != 2 {
		t.Fatalf("the retry must return the first dataset as compiled, got %+v", again)
	}
	if ds, ev := f.tbCounts(t); ds != 1 || ev != 1 {
		t.Fatalf("one dataset and one generated event, got %d and %d", ds, ev)
	}

	// A new key is a new compilation, at the ledger as it now stands.
	fresh, replayed, err := f.s.CompileTrialBalance(f.ctx, f.tenant, f.entity, "2026-09", "", "preparer-1", uuid.NewString())
	if err != nil || replayed || fresh.TrialBalanceSnapshotID == first.TrialBalanceSnapshotID || *fresh.TotalDebit != "105.10" {
		t.Fatalf("new key: %+v replayed=%v err=%v", fresh, replayed, err)
	}
}

// A replay returns the dataset as it now stands: validated, or superseded by a later one. It is never recompiled.
func TestCompileTrialBalanceIdempotency_AReplayReturnsTheDatasetAsItNowStands(t *testing.T) {
	f := newW4Fixture(t)
	d := domain.NewDate(2026, 9, 3)
	f.journal(t, "2026-09", "USD", d, dr("1200", 100.10), cr("4000", 100.10))
	key := uuid.NewString()
	first, _, err := f.s.CompileTrialBalance(f.ctx, f.tenant, f.entity, "2026-09", "", "preparer-1", key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ValidateTrialBalance(f.ctx, f.tenant, first.TrialBalanceSnapshotID, "controller-1"); err != nil {
		t.Fatal(err)
	}
	again, replayed, err := f.s.CompileTrialBalance(f.ctx, f.tenant, f.entity, "2026-09", "", "preparer-1", key)
	if err != nil || !replayed || again.Status != domain.TrialBalanceValidated {
		t.Fatalf("a replay after validation: %+v replayed=%v err=%v", again, replayed, err)
	}

	f.journal(t, "2026-09", "USD", d, dr("1200", 5), cr("4000", 5))
	later, _, err := f.s.CompileTrialBalance(f.ctx, f.tenant, f.entity, "2026-09", "", "preparer-1", uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ValidateTrialBalance(f.ctx, f.tenant, later.TrialBalanceSnapshotID, "controller-1"); err != nil {
		t.Fatal(err)
	}
	stale, replayed, err := f.s.CompileTrialBalance(f.ctx, f.tenant, f.entity, "2026-09", "", "preparer-1", key)
	if err != nil || !replayed || stale.TrialBalanceSnapshotID != first.TrialBalanceSnapshotID ||
		stale.Status != domain.TrialBalanceSuperseded || *stale.TotalDebit != "100.10" {
		t.Fatalf("a replay after supersession returns the superseded dataset unchanged: %+v replayed=%v err=%v", stale, replayed, err)
	}
	if ds, ev := f.tbCounts(t); ds != 2 || ev != 2 {
		t.Fatalf("replays write nothing: %d datasets, %d events", ds, ev)
	}
}

func TestCompileTrialBalanceIdempotency_TheSameKeyForAnotherRequestIsRefused(t *testing.T) {
	f := newW4Fixture(t)
	key := uuid.NewString()
	if _, _, err := f.s.CompileTrialBalance(f.ctx, f.tenant, f.entity, "2026-09", "", "preparer-1", key); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ entity, period, book string }{
		"another period": {f.entity, "2026-10", ""},
		"another book":   {f.entity, "2026-09", "X"},
		"another entity": {uuid.NewString(), "2026-09", ""},
	} {
		if _, _, err := f.s.CompileTrialBalance(f.ctx, f.tenant, c.entity, c.period, c.book, "preparer-1", key); !errors.Is(err, domain.ErrIdempotencyKeyConflict) {
			t.Errorf("%s: expected ErrIdempotencyKeyConflict, got %v", name, err)
		}
	}
	// A key another command claimed is not a trial-balance key, even with the same request hash: the command decides.
	var hash string
	if err := f.pool.QueryRow(context.Background(), `SELECT request_hash FROM command_idempotency WHERE tenant_id = $1 AND idempotency_key = $2`,
		f.tenant, key).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	other := uuid.NewString()
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO command_idempotency (tenant_id, idempotency_key, command, account_code, request_hash)
		VALUES ($1, $2, 'CREATE_BALANCE_SNAPSHOT', $3, $4)`, f.tenant, other, uuid.NewString(), hash); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.s.CompileTrialBalance(f.ctx, f.tenant, f.entity, "2026-09", "", "preparer-1", other); !errors.Is(err, domain.ErrIdempotencyKeyConflict) {
		t.Errorf("another command's key: expected ErrIdempotencyKeyConflict, got %v", err)
	}
	if ds, ev := f.tbCounts(t); ds != 1 || ev != 1 {
		t.Fatalf("refusals write nothing: %d datasets, %d events", ds, ev)
	}
}

func TestCompileTrialBalanceIdempotency_ConcurrentRetriesCompileOnce(t *testing.T) {
	f := newW4Fixture(t)
	f.journal(t, "2026-09", "USD", domain.NewDate(2026, 9, 3), dr("1200", 100.10), cr("4000", 100.10))
	key := uuid.NewString()
	const n = 8
	ids, created, errs := make([]string, n), make([]bool, n), make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			snap, replayed, err := f.s.CompileTrialBalance(f.ctx, f.tenant, f.entity, "2026-09", "", "preparer-1", key)
			errs[i] = err
			if err == nil {
				ids[i], created[i] = snap.TrialBalanceSnapshotID, !replayed
			}
		}()
	}
	wg.Wait()
	compiled := 0
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("request %d: %v", i, errs[i])
		}
		if ids[i] != ids[0] {
			t.Fatalf("request %d got dataset %s, request 0 got %s", i, ids[i], ids[0])
		}
		if created[i] {
			compiled++
		}
	}
	if compiled != 1 {
		t.Fatalf("exactly one request compiles, %d did", compiled)
	}
	if ds, ev := f.tbCounts(t); ds != 1 || ev != 1 {
		t.Fatalf("one dataset and one generated event, got %d and %d", ds, ev)
	}
}

// waitBlockedOnClaim returns once a session is waiting for a lock on a command_idempotency insert.
func waitBlockedOnClaim(t *testing.T, f *w4Fixture) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var n int
		if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query LIKE '%INSERT INTO command_idempotency%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
	}
	t.Fatal("the compile never waited on the held claim")
}

// A compile whose key is held by an uncommitted claim waits for it. It replays when the holder commits, and compiles
// itself when the holder rolls back. Deterministic: no timing luck, unlike the race above.
func TestCompileTrialBalanceIdempotency_ACompileWaitingOnAHeldClaim(t *testing.T) {
	for _, commit := range []bool{true, false} {
		name := map[bool]string{true: "the holder commits", false: "the holder rolls back"}[commit]
		t.Run(name, func(t *testing.T) {
			f := newW4Fixture(t)
			f.journal(t, "2026-09", "USD", domain.NewDate(2026, 9, 3), dr("1200", 100.10), cr("4000", 100.10))
			ctx := context.Background()
			// d stands in for the winner's dataset; the held claim names it, with the same request hash.
			d, _, err := f.s.CompileTrialBalance(f.ctx, f.tenant, f.entity, "2026-09", "", "preparer-1", uuid.NewString())
			if err != nil {
				t.Fatal(err)
			}
			var hash string
			if err := f.pool.QueryRow(ctx, `SELECT request_hash FROM command_idempotency WHERE tenant_id = $1 AND account_code = $2`,
				f.tenant, d.TrialBalanceSnapshotID).Scan(&hash); err != nil {
				t.Fatal(err)
			}

			key := uuid.NewString()
			holder, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Rollback(ctx) //nolint:errcheck // already ended on the normal path
			if _, err := holder.Exec(ctx, `INSERT INTO command_idempotency (tenant_id, idempotency_key, command, account_code, request_hash)
				VALUES ($1, $2, 'COMPILE_TRIAL_BALANCE', $3, $4)`, f.tenant, key, d.TrialBalanceSnapshotID, hash); err != nil {
				t.Fatal(err)
			}

			type result struct {
				snap     *domain.TrialBalanceSnapshot
				replayed bool
				err      error
			}
			done := make(chan result, 1)
			go func() {
				snap, replayed, err := f.s.CompileTrialBalance(f.ctx, f.tenant, f.entity, "2026-09", "", "preparer-1", key)
				done <- result{snap, replayed, err}
			}()
			waitBlockedOnClaim(t, f)
			if commit {
				err = holder.Commit(ctx)
			} else {
				err = holder.Rollback(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			got := <-done
			if got.err != nil {
				t.Fatal(got.err)
			}
			wantDatasets := 2
			if commit {
				wantDatasets = 1
				if !got.replayed || got.snap.TrialBalanceSnapshotID != d.TrialBalanceSnapshotID {
					t.Fatalf("expected a replay of %s, got replayed=%v %s", d.TrialBalanceSnapshotID, got.replayed, got.snap.TrialBalanceSnapshotID)
				}
			} else if got.replayed || got.snap.TrialBalanceSnapshotID == d.TrialBalanceSnapshotID {
				t.Fatalf("expected its own dataset, got replayed=%v %s", got.replayed, got.snap.TrialBalanceSnapshotID)
			}
			if ds, ev := f.tbCounts(t); ds != wantDatasets || ev != wantDatasets {
				t.Fatalf("expected %d datasets and events, got %d and %d", wantDatasets, ds, ev)
			}
		})
	}
}

// The test pool connects as a superuser, so RLS does not apply: only the explicit tenant filter keeps the claims apart.
func TestCompileTrialBalanceIdempotency_AnotherTenantsKeyIsItsOwn(t *testing.T) {
	a, b := newW4Fixture(t), newW4Fixture(t)
	b.entity = a.entity // the same request in both tenants, so only the tenant tells the claims apart
	key := uuid.NewString()
	ta, _, err := a.s.CompileTrialBalance(a.ctx, a.tenant, a.entity, "2026-09", "", "preparer-1", key)
	if err != nil {
		t.Fatal(err)
	}
	tb, replayed, err := b.s.CompileTrialBalance(b.ctx, b.tenant, b.entity, "2026-09", "", "preparer-1", key)
	if err != nil || replayed || tb.TrialBalanceSnapshotID == ta.TrialBalanceSnapshotID || tb.TenantID != b.tenant {
		t.Fatalf("tenant B compiles its own: %+v replayed=%v err=%v", tb, replayed, err)
	}
}
