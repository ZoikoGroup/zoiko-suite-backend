//go:build integration

package store_test

// BR-17c (migration 000029): writers are serialised with certification by two advisory locks per bank account.
// Tested four ways: the keys (Go against SQL, 2,000 random inputs), the database triggers as the runtime role
// (a writer that reaches the database any way is refused while a certification holds the lock), the real
// service operations through deterministic interleavings (gated on pg_locks and pg_stat_activity, never on
// sleeps), and the migration (mutation check, rollback, re-apply). A bounded seeded soak adds a consistency check.

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/store"
)

func requireBusyDB(t *testing.T, err error, msg string) {
	t.Helper()
	var pe *pgconn.PgError
	require.True(t, errors.As(err, &pe), "%s: expected a database error, got %v", msg, err)
	require.Equal(t, "55P03", pe.Code, msg)
	require.Contains(t, pe.Message, "reconciliation_busy", msg)
}

// holder is a transaction that holds account locks the way a certification does. The locks are taken with
// the SQL key functions, so a service operation that waits on them also proves the Go keys equal the SQL keys.
type holder struct {
	tx   pgx.Tx
	done bool
}

func holdLocks(t *testing.T, tenant, acct, date string, exclusive, account, day bool) *holder {
	t.Helper()
	ctx := context.Background()
	tx, err := testPool.Begin(ctx)
	require.NoError(t, err)
	h := &holder{tx: tx}
	t.Cleanup(func() {
		if !h.done {
			_ = tx.Rollback(ctx)
		}
	})
	fn := "pg_advisory_xact_lock_shared"
	if exclusive {
		fn = "pg_advisory_xact_lock"
	}
	if account {
		_, err = tx.Exec(ctx, `SELECT `+fn+`(bankrec_account_key($1::uuid, $2::uuid))`, tenant, acct)
		require.NoError(t, err)
	}
	if day {
		_, err = tx.Exec(ctx, `SELECT `+fn+`(bankrec_account_day_key($1::uuid, $2::uuid, $3::date))`, tenant, acct, date)
		require.NoError(t, err)
	}
	return h
}

func holdExclusive(t *testing.T, tenant, acct, date string) *holder {
	return holdLocks(t, tenant, acct, date, true, true, true)
}

func (h *holder) release(t *testing.T) {
	t.Helper()
	if h.done {
		return
	}
	h.done = true
	require.NoError(t, h.tx.Commit(context.Background()))
}

func waitingOnAdvisory() int {
	var n int
	_ = testPool.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND wait_event = 'advisory'`).Scan(&n)
	return n
}

func busyStore(wait time.Duration) *store.PgStore {
	return store.New(testPool, zap.NewNop(), store.WithEventRegion("uk"), store.WithAccountLockWait(wait))
}

// ── 1. the keys ──────────────────────────────────────────────────────────────

func TestAccountLock_GoKeysEqualSQLKeys(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(17))
	t.Logf("seed 17")
	dates := []string{"0001-01-01", "1999-12-31", "2000-02-29", "2024-02-29", "2026-11-30", "2026-12-31", "9999-12-31"}
	for i := 0; i < 2000; i++ {
		tenant, acct := uuid.NewString(), uuid.NewString()
		date := dates[rng.Intn(len(dates))]
		if i%3 == 0 { // upper-case ids and a timestamp suffix must hash like the canonical form
			tenant, acct = strings.ToUpper(tenant), strings.ToUpper(acct)
			date += "T00:00:00Z"
		}
		var sqlAcct, sqlDay int64
		require.NoError(t, testPool.QueryRow(ctx, `SELECT bankrec_account_key($1::uuid, $2::uuid), bankrec_account_day_key($1::uuid, $2::uuid, $3::date)`,
			tenant, acct, date[:10]).Scan(&sqlAcct, &sqlDay))
		goAcct, goDay, err := store.AccountLockKeysForTest(tenant, acct, date)
		require.NoError(t, err)
		require.Equal(t, sqlAcct, goAcct, "account key %s %s", tenant, acct)
		require.Equal(t, sqlDay, goDay, "account-day key %s %s %s", tenant, acct, date)
	}
	for _, bad := range [][3]string{{"not-a-uuid", uuid.NewString(), "2026-11-30"}, {uuid.NewString(), "", "2026-11-30"}, {uuid.NewString(), uuid.NewString(), "2026-13-45"}, {uuid.NewString(), uuid.NewString(), "x"}} {
		_, _, err := store.AccountLockKeysForTest(bad[0], bad[1], bad[2])
		require.ErrorIs(t, err, domain.ErrInvalidIdentifier, "%v", bad)
	}
}

// pg_locks as the runtime role: a session sees its own advisory locks, in the right mode, and nobody else's.
func TestAccountLock_HoldsLockAsTheRuntimeRole(t *testing.T) {
	ctx := context.Background()
	tenant, acct, date := uuid.NewString(), uuid.NewString(), "2026-11-30"
	other := holdExclusive(t, tenant, uuid.NewString(), date) // someone else's lock must never count
	_ = other

	require.NoError(t, asApp(t, tenant, func(tx pgx.Tx) error {
		var acctKeyV, dayKeyV int64
		require.NoError(t, tx.QueryRow(ctx, `SELECT bankrec_account_key($1::uuid, $2::uuid), bankrec_account_day_key($1::uuid, $2::uuid, $3::date)`,
			tenant, acct, date).Scan(&acctKeyV, &dayKeyV))
		holds := func(key int64, exclusive bool) bool {
			var ok bool
			require.NoError(t, tx.QueryRow(ctx, `SELECT bankrec_holds_lock($1, $2)`, key, exclusive).Scan(&ok))
			return ok
		}
		acctKey, dayKey := acctKeyV, dayKeyV
		require.False(t, holds(acctKey, false), "nothing held yet")
		_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1), pg_advisory_xact_lock_shared($2)`, acctKey, dayKey)
		require.NoError(t, err)
		require.True(t, holds(acctKey, true), "exclusive account lock, asked exclusive")
		require.True(t, holds(acctKey, false))
		require.True(t, holds(dayKey, false), "shared day lock, asked shared")
		require.False(t, holds(dayKey, true), "a shared lock is not an exclusive one")
		return nil
	}))
	// Released at the end of the transaction.
	require.NoError(t, asApp(t, tenant, func(tx pgx.Tx) error {
		var ok bool
		require.NoError(t, tx.QueryRow(ctx, `SELECT bankrec_holds_lock(bankrec_account_key($1::uuid, $2::uuid), false)`, tenant, acct).Scan(&ok))
		require.False(t, ok)
		return nil
	}))
}

// ── 2. the database triggers, as the runtime role ────────────────────────────

func insertLine(tx pgx.Tx, d *certifiedDay) error {
	id := uuid.NewString()
	_, err := tx.Exec(context.Background(), `INSERT INTO statement_lines (statement_line_id, tenant_id, legal_entity_id, bank_account_id, statement_date, amount, currency_code,
		bank_reference, status, correlation_id, gl_cash_account_code) VALUES ($1,$2,$3,$4,$5::date,10,'EUR',$6,'UNMATCHED',$7,'1000')`,
		id, d.tenant, d.entity, d.acct, d.date, "ref-"+id[:8], "corr-"+id[:8])
	return err
}

func TestAccountLock_TriggersRefuseWritersWhileTheLocksAreHeld(t *testing.T) {
	ctx := context.Background()
	d := &certifiedDay{tenant: uuid.NewString(), entity: uuid.NewString(), acct: uuid.NewString(), date: "2026-11-30"}
	line, bare := d.line(t, "UNMATCHED"), d.line(t, "UNMATCHED")
	otherDay := &certifiedDay{tenant: d.tenant, entity: d.entity, acct: d.acct, date: "2026-12-01"}
	otherDayLine := otherDay.line(t, "UNMATCHED")
	otherAcct := &certifiedDay{tenant: d.tenant, entity: d.entity, acct: uuid.NewString(), date: "2026-11-30"}
	otherAcctLine := otherAcct.line(t, "UNMATCHED")

	update := func(id string) func(tx pgx.Tx) error {
		return func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE statement_lines SET status = 'EXCEPTION', exception_reason = 'x' WHERE statement_line_id = $1`, id)
			return err
		}
	}
	del := func(id string) func(tx pgx.Tx) error {
		return func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM statement_lines WHERE statement_line_id = $1`, id)
			return err
		}
	}
	h := holdExclusive(t, d.tenant, d.acct, d.date)

	t.Run("refused while the account and day locks are held exclusive", func(t *testing.T) {
		requireBusyDB(t, asApp(t, d.tenant, update(line)), "line UPDATE")
		requireBusyDB(t, asApp(t, d.tenant, func(tx pgx.Tx) error { return insertLine(tx, d) }), "line INSERT")
		requireBusyDB(t, asApp(t, d.tenant, del(bare)), "line DELETE")
	})
	t.Run("another day and another account are not held", func(t *testing.T) {
		require.NoError(t, asApp(t, d.tenant, update(otherDayLine)))
		require.NoError(t, asApp(t, d.tenant, func(tx pgx.Tx) error { return insertLine(tx, otherDay) }))
		require.NoError(t, asApp(t, d.tenant, update(otherAcctLine)))
	})
	h.release(t)
	t.Run("released: the same writes succeed", func(t *testing.T) {
		require.NoError(t, asApp(t, d.tenant, update(line)))
		require.NoError(t, asApp(t, d.tenant, func(tx pgx.Tx) error { return insertLine(tx, d) }))
		require.NoError(t, asApp(t, d.tenant, del(bare)))
	})

	t.Run("a transaction that holds the locks is never refused its own writes (a certification writes too)", func(t *testing.T) {
		own := &certifiedDay{tenant: uuid.NewString(), entity: uuid.NewString(), acct: uuid.NewString(), date: "2026-11-30"}
		l := own.line(t, "UNMATCHED")
		require.NoError(t, asApp(t, own.tenant, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(bankrec_account_key($1::uuid, $2::uuid)),
				pg_advisory_xact_lock(bankrec_account_day_key($1::uuid, $2::uuid, $3::date))`, own.tenant, own.acct, own.date); err != nil {
				return err
			}
			if err := update(l)(tx); err != nil {
				return err
			}
			return insertLine(tx, own)
		}))
	})
	t.Run("the day lock alone refuses lines, the account lock alone refuses items", func(t *testing.T) {
		e := &certifiedDay{tenant: uuid.NewString(), entity: uuid.NewString(), acct: uuid.NewString(), date: "2026-11-30"}
		l := e.line(t, "UNMATCHED")
		dayOnly := holdLocks(t, e.tenant, e.acct, e.date, true, false, true)
		requireBusyDB(t, asApp(t, e.tenant, update(l)), "line under the day lock")
		dayOnly.release(t)
		acctOnly := holdLocks(t, e.tenant, e.acct, e.date, true, true, false)
		require.NoError(t, asApp(t, e.tenant, update(l)), "a line is not guarded by the account lock")
		acctOnly.release(t)
	})
	t.Run("shared holders never refuse a writer", func(t *testing.T) {
		e := &certifiedDay{tenant: uuid.NewString(), entity: uuid.NewString(), acct: uuid.NewString(), date: "2026-11-30"}
		l := e.line(t, "UNMATCHED")
		s1 := holdLocks(t, e.tenant, e.acct, e.date, false, true, true)
		require.NoError(t, asApp(t, e.tenant, update(l)))
		s1.release(t)
	})
}

// The lock must be won BEFORE any other statement-level AFTER trigger on the same event reads certification state
// (BR-17a's guards): otherwise a writer can pass that check just before a certification commits and win the lock
// just after (the soak caught this once in 40 trials). Triggers fire in name order; this pins it.
func TestAccountLock_TheLockTriggerFiresFirst(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		table string
		event int // pg_trigger.tgtype bit: INSERT 4, DELETE 8, UPDATE 16
		want  string
	}{
		{"statement_lines", 4, "trg_acct_lock_statement_lines_insert"},
		{"statement_lines", 16, "trg_acct_lock_statement_lines_update"},
		{"statement_lines", 8, "trg_acct_lock_statement_lines_delete"},
		{"reconciling_items", 4, "trg_acct_lock_reconciling_items_insert"},
		{"reconciling_items", 16, "trg_acct_lock_reconciling_items_update"},
	} {
		var first string
		require.NoError(t, testPool.QueryRow(ctx, `SELECT tgname FROM pg_trigger WHERE tgrelid = $1::regclass AND NOT tgisinternal
			AND (tgtype & 1) = 0 AND (tgtype & 2) = 0 AND (tgtype & $2) <> 0 ORDER BY tgname LIMIT 1`, tc.table, tc.event).Scan(&first))
		require.Equal(t, tc.want, first, "%s, event %d", tc.table, tc.event)
	}
}

// A raw reconciling-item write is refused while the account lock is held exclusive: the item is read by every
// day's balance proof, so only the account lock matters.
func TestAccountLock_ItemTriggersAsTheRuntimeRole(t *testing.T) {
	ctx := context.Background()
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)
	item, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)

	touch := func(tx pgx.Tx) error { // a legitimate decision, written raw (asApp rolls it back)
		_, err := tx.Exec(ctx, `UPDATE reconciling_items SET status = 'REJECTED', decided_by_principal_id = 'controller-1', decided_at = now(),
			decision_reason = 'raw', version = version + 1 WHERE reconciling_item_id = $1`, item.ReconcilingItemID)
		return err
	}
	copyItem := func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO reconciling_items SELECT (jsonb_populate_record(NULL::reconciling_items,
			to_jsonb(i) || jsonb_build_object('reconciling_item_id', gen_random_uuid(), 'book_record_id', 'raw-copy'))).*
			FROM reconciling_items i WHERE i.reconciling_item_id = $1`, item.ReconcilingItemID)
		return err
	}
	require.NoError(t, asApp(t, sc.tenantID, touch), "no lock held")

	h := holdExclusive(t, sc.tenantID, sc.acctID, sc.date)
	requireBusyDB(t, asApp(t, sc.tenantID, touch), "item UPDATE")
	requireBusyDB(t, asApp(t, sc.tenantID, copyItem), "item INSERT")
	h.release(t)
	require.NoError(t, asApp(t, sc.tenantID, copyItem), "the same INSERT is valid once the lock is free")

	other := holdLocks(t, sc.tenantID, sc.acctID, sc.date, true, false, true) // day lock only
	require.NoError(t, asApp(t, sc.tenantID, touch), "an item is not guarded by the day lock")
	other.release(t)
}

// Mutation check: drop each trigger and the write it refuses goes through while the lock is held.
func TestAccountLock_MutationCheck(t *testing.T) {
	ctx := context.Background()
	d := &certifiedDay{tenant: uuid.NewString(), entity: uuid.NewString(), acct: uuid.NewString(), date: "2026-11-30"}
	line, bare := d.line(t, "UNMATCHED"), d.line(t, "UNMATCHED")
	h := holdExclusive(t, d.tenant, d.acct, d.date)
	defer h.release(t)
	for _, tc := range []struct {
		trigger, table string
		write          func(tx pgx.Tx) error
	}{
		{"trg_acct_lock_statement_lines_update", "statement_lines", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE statement_lines SET status = 'EXCEPTION', exception_reason = 'x' WHERE statement_line_id = $1`, line)
			return err
		}},
		{"trg_acct_lock_statement_lines_insert", "statement_lines", func(tx pgx.Tx) error { return insertLine(tx, d) }},
		{"trg_acct_lock_statement_lines_delete", "statement_lines", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM statement_lines WHERE statement_line_id = $1`, bare)
			return err
		}},
	} {
		t.Run(tc.trigger, func(t *testing.T) {
			requireBusyDB(t, asApp(t, d.tenant, tc.write), "with the trigger")
			tx, err := testPool.Begin(ctx)
			require.NoError(t, err)
			defer tx.Rollback(ctx)
			_, err = tx.Exec(ctx, `DROP TRIGGER `+tc.trigger+` ON `+tc.table)
			require.NoError(t, err)
			require.NoError(t, tc.write(tx), "without %s the write is not refused: that trigger is what refuses it", tc.trigger)
		})
	}
}

// ── 3. the service operations ────────────────────────────────────────────────

// A certification must not read while a writer is mid-flight: it waits for the writer to commit, then sees the
// writer's result. (Without the lock it would certify the old state while the write committed under it.)
func TestAccountLock_CertifyWaitsForAWriterInFlightAndSeesItsResult(t *testing.T) {
	ctx := context.Background()
	sc := newScenario(t, 0, "0", "0")
	sc.freezeAndMatch(t, book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200")))
	var line string
	require.NoError(t, testPool.QueryRow(ctx, `SELECT statement_line_id::text FROM statement_lines WHERE tenant_id = $1 ORDER BY amount DESC LIMIT 1`, sc.tenantID).Scan(&line))

	w, err := appRole(t).Begin(ctx)
	require.NoError(t, err)
	defer w.Rollback(ctx)
	_, err = w.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, sc.tenantID)
	require.NoError(t, err)
	_, err = w.Exec(ctx, `UPDATE statement_lines SET status = 'EXCEPTION', exception_reason = 'late correction' WHERE statement_line_id = $1`, line)
	require.NoError(t, err, "the writer holds the shared day lock from here on")

	done := make(chan error, 1)
	go func() { done <- sc.certify() }()
	require.Eventually(t, func() bool { return waitingOnAdvisory() == 1 }, 10*time.Second, 20*time.Millisecond, "the certification must wait for the writer")
	select {
	case err := <-done:
		t.Fatalf("certification finished while a writer was uncommitted: %v", err)
	default:
	}
	require.NoError(t, w.Commit(ctx))
	select {
	case err := <-done:
		require.ErrorIs(t, err, domain.ErrMaterialResidualBlocked, "it must see the committed correction")
	case <-time.After(10 * time.Second):
		t.Fatal("certification never finished")
	}
	run, err := testStore.GetRun(ctx, sc.tenantID, sc.run.RunID)
	require.NoError(t, err)
	require.NotEqual(t, domain.RunStatusCertified, run.Status)
}

// And the other order: while a certification holds the locks, a service writer is refused at once (never
// queued behind it), nothing is written, and the error is the retryable one.
func TestAccountLock_WritersAreRefusedWhileACertificationHoldsTheLocks(t *testing.T) {
	ctx := context.Background()
	sc := newScenario(t, 0, "0", "0")
	sc.freezeAndMatch(t, book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200")))
	var line string
	require.NoError(t, testPool.QueryRow(ctx, `SELECT statement_line_id::text FROM statement_lines WHERE tenant_id = $1 ORDER BY amount DESC LIMIT 1`, sc.tenantID).Scan(&line))

	h := holdExclusive(t, sc.tenantID, sc.acctID, sc.date)
	start := time.Now()
	err := testStore.UnmatchWithReason(ctx, sc.tenantID, line, "wrong journal", "unmatcher-1")
	require.ErrorIs(t, err, domain.ErrReconciliationBusy)
	require.Less(t, time.Since(start), 2*time.Second, "a trigger never queues")
	h.release(t)

	var status string
	require.NoError(t, testPool.QueryRow(ctx, `SELECT status FROM statement_lines WHERE statement_line_id = $1`, line).Scan(&status))
	require.Equal(t, "MATCHED", status, "the refused write left nothing behind")
	require.NoError(t, testStore.UnmatchWithReason(ctx, sc.tenantID, line, "wrong journal", "unmatcher-1"), "and it succeeds once the locks are free")
}

// Run-level operations and item decisions wait for the lock, then give up with the retryable error; a free
// account (another one) is never delayed.
func TestAccountLock_RunOperationsWaitThenGiveUp(t *testing.T) {
	ctx := context.Background()
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)
	item, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)

	st := busyStore(300 * time.Millisecond)
	h := holdExclusive(t, sc.tenantID, sc.acctID, sc.date)
	ops := map[string]func() error{
		"StartRun": func() error {
			_, _, err := st.StartRun(ctx, sc.tenantID, startReq(sc.tenantID, sc.leID, sc.acctID, sc.date, newCorr()), "preparer-1")
			return err
		},
		"FreezePopulation": func() error {
			_, _, err := st.FreezePopulation(ctx, sc.tenantID, sc.run.RunID, "freezer-1", newCorr(), nil, nil)
			return err
		},
		"CertifyRun": func() error {
			_, _, err := st.CertifyRun(ctx, sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
			return err
		},
		"SupersedeRun": func() error {
			_, err := st.SupersedeRun(ctx, sc.tenantID, sc.run.RunID, "reperformer-1", newCorr())
			return err
		},
		"DeclareReconcilingItem": func() error {
			_, _, err := st.DeclareReconcilingItem(ctx, sc.tenantID, sc.run.RunID, "preparer-1", domain.DeclareReconcilingItemRequest{BookRecordID: "x"})
			return err
		},
		"DecideReconcilingItem": func() error {
			_, err := st.DecideReconcilingItem(ctx, sc.tenantID, item.ReconcilingItemID, "controller-1", true, "")
			return err
		},
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			err := op()
			require.ErrorIs(t, err, domain.ErrReconciliationBusy)
			elapsed := time.Since(start)
			require.GreaterOrEqual(t, elapsed, 250*time.Millisecond, "it waits for the lock")
			require.Less(t, elapsed, 5*time.Second, "and gives up")
		})
	}
	t.Run("another account is never delayed", func(t *testing.T) {
		start := time.Now()
		_, _, err := st.StartRun(ctx, sc.tenantID, startReq(sc.tenantID, sc.leID, newAcct(), sc.date, newCorr()), "preparer-1")
		require.NoError(t, err)
		require.Less(t, time.Since(start), 250*time.Millisecond)
	})
	h.release(t)
	t.Run("the item decision succeeds once the lock is free", func(t *testing.T) {
		_, err := sc.decide(t, item.ReconcilingItemID, "controller-1", true)
		require.NoError(t, err)
	})
}

// Item writers share the lock: two of them (and a holder of the shared lock) never wait for each other.
func TestAccountLock_ItemWritersShareTheLock(t *testing.T) {
	ctx := context.Background()
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)
	item, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)
	st := busyStore(300 * time.Millisecond)

	shared := holdLocks(t, sc.tenantID, sc.acctID, sc.date, false, true, true)
	defer shared.release(t)
	start := time.Now()
	_, err = st.DecideReconcilingItem(ctx, sc.tenantID, item.ReconcilingItemID, "controller-1", true, "")
	require.NoError(t, err, "a shared holder does not delay a decision")
	require.Less(t, time.Since(start), 250*time.Millisecond)
}

// ── 4. a bounded, seeded soak ────────────────────────────────────────────────

// A certification racing a writer of one of its lines: either the writer committed first (and the certification
// sees it and refuses), or the certification won (and the writer is refused). Never both succeeding, and a
// certificate always agrees with the live matched count.
func TestAccountLock_CertificationAgreesWithItsLinesUnderConcurrentWriters(t *testing.T) {
	ctx := context.Background()
	appRole(t) // the pool asAppNoRequire uses
	const seed, trials = 20261208, 40
	rng := rand.New(rand.NewSource(seed))
	t.Logf("seed %d, %d trials", seed, trials)
	outcomes := map[string]int{}
	for i := 0; i < trials; i++ {
		sc := newScenario(t, 0, "0", "0")
		sc.freezeAndMatch(t, book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200")))
		var line string
		require.NoError(t, testPool.QueryRow(ctx, `SELECT statement_line_id::text FROM statement_lines WHERE tenant_id = $1 ORDER BY amount DESC LIMIT 1`, sc.tenantID).Scan(&line))
		// A certification takes its lock on its first statement, so a writer can only win by starting first:
		// delay one side or the other, at random, to cover both orders.
		jitter := time.Duration(rng.Intn(15000)) * time.Microsecond
		certDelay, writeDelay := jitter, time.Duration(0)
		if rng.Intn(2) == 0 {
			certDelay, writeDelay = 0, jitter
		}

		var wg sync.WaitGroup
		var certErr, writeErr error
		wg.Add(2)
		go func() { defer wg.Done(); time.Sleep(certDelay); certErr = sc.certify() }()
		go func() {
			defer wg.Done()
			time.Sleep(writeDelay)
			writeErr = asAppNoRequire(sc.tenantID, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `UPDATE statement_lines SET status = 'EXCEPTION', exception_reason = 'late' WHERE statement_line_id = $1`, line)
				return err
			})
		}()
		wg.Wait()

		certified := certErr == nil
		wrote := writeErr == nil
		require.False(t, certified && wrote, "trial %d: the certification and a write to its own line both succeeded", i)
		if certErr != nil {
			require.True(t, errors.Is(certErr, domain.ErrMaterialResidualBlocked) || errors.Is(certErr, domain.ErrReconciliationBusy), "trial %d: certify: %v", i, certErr)
		}
		if writeErr != nil {
			var pe *pgconn.PgError
			require.True(t, errors.As(writeErr, &pe) && (pe.Code == "55P03" || pe.ConstraintName == "certified_evidence_immutable"), "trial %d: write: %v", i, writeErr)
		}
		if certified {
			var matched, live int
			require.NoError(t, testPool.QueryRow(ctx, `SELECT matched_line_count FROM reconciliation_certificates WHERE run_id = $1`, sc.run.RunID).Scan(&matched))
			require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM statement_lines WHERE tenant_id = $1 AND status = 'MATCHED'`, sc.tenantID).Scan(&live))
			require.Equal(t, matched, live, "trial %d: the certificate and the live matched count diverged", i)
		}
		outcomes[fmt.Sprintf("certified=%v wrote=%v", certified, wrote)]++
	}
	t.Logf("outcomes: %v", outcomes)
}

func asAppNoRequire(tenant string, fn func(tx pgx.Tx) error) error {
	ctx := context.Background()
	pool := evidenceAppPool
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Mixed run and item operations on one account never deadlock (40P01) or fail any other way.
func TestAccountLock_MixedOperationsNeverDeadlock(t *testing.T) {
	ctx := context.Background()
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)
	var items []string
	for i := 0; i < 1; i++ {
		item, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
		require.NoError(t, err)
		items = append(items, item.ReconcilingItemID)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := 0; i < 6; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			_, err := testStore.DecideReconcilingItem(ctx, sc.tenantID, items[0], "controller-1", true, "")
			errs <- err
		}()
		go func() {
			defer wg.Done()
			_, _, err := testStore.CertifyRun(ctx, sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
			errs <- err
		}()
		go func() {
			defer wg.Done()
			_, _, err := testStore.StartRun(ctx, sc.tenantID, startReq(sc.tenantID, sc.leID, sc.acctID, sc.date, newCorr()), "preparer-1")
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		var pe *pgconn.PgError
		if errors.As(err, &pe) {
			require.NotEqual(t, "40P01", pe.Code, "deadlock: %v", err)
		}
	}
}

// ── 5. the migration ─────────────────────────────────────────────────────────

func TestAccountLockMigration_RollbackAndReapply(t *testing.T) {
	ctx := context.Background()
	up, down := readMigrationFile(t, "000029_account_locks.up.sql"), readMigrationFile(t, "000029_account_locks.down.sql")
	t.Cleanup(func() { _, _ = testPool.Exec(ctx, up) })
	count := func() (trg, fn int) {
		require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname LIKE 'trg_acct_lock_%'`).Scan(&trg))
		require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM pg_proc WHERE proname IN ('bankrec_account_key', 'bankrec_account_day_key',
			'bankrec_holds_lock', 'bankrec_try_lock_day_shared', 'bankrec_try_lock_account_shared', 'bankrec_lock_lines_new',
			'bankrec_lock_lines_update', 'bankrec_lock_lines_old', 'bankrec_lock_items_new')`).Scan(&fn))
		return
	}
	trg, fn := count()
	require.Equal(t, 5, trg)
	require.Equal(t, 9, fn)

	d := &certifiedDay{tenant: uuid.NewString(), entity: uuid.NewString(), acct: uuid.NewString(), date: "2026-11-30"}
	line := d.line(t, "UNMATCHED")
	write := func() error {
		return asApp(t, d.tenant, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE statement_lines SET status = 'EXCEPTION', exception_reason = 'x' WHERE statement_line_id = $1`, line)
			return err
		})
	}

	_, err := testPool.Exec(ctx, down)
	require.NoError(t, err, "the down migration runs cleanly")
	trg, fn = count()
	require.Zero(t, trg)
	require.Zero(t, fn)
	require.NoError(t, write(), "rolled back: writers are not refused, data untouched")

	_, err = testPool.Exec(ctx, up)
	require.NoError(t, err, "the up migration applies again")
	_, err = testPool.Exec(ctx, up)
	require.NoError(t, err, "and is re-runnable")
	trg, fn = count()
	require.Equal(t, 5, trg)
	require.Equal(t, 9, fn)
	h := holdExclusive(t, d.tenant, d.acct, d.date)
	requireBusyDB(t, write(), "enforced again")
	h.release(t)
}

// Cost: a bulk UPDATE pays one distinct-key query and one try-lock per account-day, not one per row. Logged, with
// the lock triggers removed (in a rolled-back transaction) as the baseline; the bound is loose on purpose.
func TestAccountLock_BulkUpdateCost(t *testing.T) {
	ctx := context.Background()
	tenant, entity, acct := uuid.NewString(), uuid.NewString(), uuid.NewString()
	_, err := testPool.Exec(ctx, `INSERT INTO statement_lines (statement_line_id, tenant_id, legal_entity_id, bank_account_id, statement_date, amount, currency_code,
		bank_reference, status, correlation_id, gl_cash_account_code)
		SELECT gen_random_uuid(), $1::uuid, $2::uuid, $3::uuid, '2026-11-30', 1, 'EUR', 'b' || g, 'UNMATCHED', 'c' || g, '1000' FROM generate_series(1, 5000) g`, tenant, entity, acct)
	require.NoError(t, err)
	run := func(withoutTriggers bool) time.Duration {
		tx, err := testPool.Begin(ctx)
		require.NoError(t, err)
		defer tx.Rollback(ctx)
		if withoutTriggers {
			for _, trg := range []string{"trg_acct_lock_statement_lines_update", "trg_acct_lock_statement_lines_insert", "trg_acct_lock_statement_lines_delete"} {
				_, err = tx.Exec(ctx, `DROP TRIGGER `+trg+` ON statement_lines`)
				require.NoError(t, err)
			}
		}
		start := time.Now()
		_, err = tx.Exec(ctx, `UPDATE statement_lines SET status = 'EXCEPTION', exception_reason = 'bulk' WHERE tenant_id = $1 AND bank_account_id = $2`, tenant, acct)
		require.NoError(t, err)
		return time.Since(start)
	}
	run(false) // warm up
	var with, without time.Duration
	for i := 0; i < 5; i++ {
		with += run(false)
		without += run(true)
	}
	t.Logf("5,000-row UPDATE, mean of 5: %s with the lock trigger, %s without", (with / 5).Round(time.Millisecond), (without / 5).Round(time.Millisecond))
	require.Less(t, float64(with), 2.0*float64(without)+float64(50*time.Millisecond), "the lock trigger must stay a per-statement cost")
}
