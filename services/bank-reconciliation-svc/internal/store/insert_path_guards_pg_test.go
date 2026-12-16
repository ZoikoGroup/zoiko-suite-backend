//go:build integration

package store_test

// BR-17d (migration 000030): a population, its lines and a certificate can be INSERTed only by a transaction that
// holds the exclusive account and account-day locks, and only while the run is in the right state. Everything
// is attacked as the runtime role by raw SQL (so it also proves bankrec_holds_lock works for a non-superuser,
// which was unverified), with a mutation check per trigger and a rollback and re-apply of the migration. The
// real freeze and certification paths are covered by the existing service tests, which now run under the guards.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func requireInsertGuard(t *testing.T, err error, msg string) {
	t.Helper()
	var pe *pgconn.PgError
	require.True(t, errors.As(err, &pe), "%s: expected a database error, got %v", msg, err)
	require.Equal(t, "23514", pe.Code, msg)
	require.Equal(t, "evidence_insert_guard", pe.ConstraintName, msg)
}

// lockVariant takes some locks the way a transaction might, right or wrong.
type lockVariant struct {
	name string
	ok   bool
	take func(ctx context.Context, tx pgx.Tx, tenant, acct, date string) error
}

func lockVariants() []lockVariant {
	ex := func(ctx context.Context, tx pgx.Tx, key string, args ...any) error {
		_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(`+key+`)`, args...)
		return err
	}
	sh := func(ctx context.Context, tx pgx.Tx, key string, args ...any) error {
		_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(`+key+`)`, args...)
		return err
	}
	const acctKey = `bankrec_account_key($1::uuid, $2::uuid)`
	const dayKey = `bankrec_account_day_key($1::uuid, $2::uuid, $3::date)`
	return []lockVariant{
		{"both exclusive", true, func(ctx context.Context, tx pgx.Tx, tenant, acct, date string) error {
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(bankrec_account_key($1::uuid, $2::uuid))`, tenant, acct); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(bankrec_account_day_key($1::uuid, $2::uuid, $3::date))`, tenant, acct, date)
			return err
		}},
		{"no locks", false, func(context.Context, pgx.Tx, string, string, string) error { return nil }},
		{"account lock only", false, func(ctx context.Context, tx pgx.Tx, tenant, acct, date string) error {
			return ex(ctx, tx, acctKey, tenant, acct)
		}},
		{"day lock only", false, func(ctx context.Context, tx pgx.Tx, tenant, acct, date string) error {
			return ex(ctx, tx, dayKey, tenant, acct, date)
		}},
		{"both shared", false, func(ctx context.Context, tx pgx.Tx, tenant, acct, date string) error {
			if err := sh(ctx, tx, acctKey, tenant, acct); err != nil {
				return err
			}
			return sh(ctx, tx, dayKey, tenant, acct, date)
		}},
		{"exclusive locks of another day", false, func(ctx context.Context, tx pgx.Tx, tenant, acct, date string) error {
			if err := ex(ctx, tx, acctKey, tenant, acct); err != nil {
				return err
			}
			return ex(ctx, tx, dayKey, tenant, acct, "2031-01-01")
		}},
		{"exclusive locks of another account", false, func(ctx context.Context, tx pgx.Tx, tenant, acct, date string) error {
			other := uuid.NewString()
			if err := ex(ctx, tx, acctKey, tenant, other); err != nil {
				return err
			}
			return ex(ctx, tx, dayKey, tenant, other, date)
		}},
	}
}

// guardRun is a run with its population, frozen the way FreezePopulation does it: a DRAFT run, a locked
// transaction. status then moves the run on.
type guardRun struct {
	tenant, entity, acct, date, run, pop string
}

func newRunOnly(t *testing.T, status string) *guardRun {
	t.Helper()
	g := &guardRun{tenant: uuid.NewString(), entity: uuid.NewString(), acct: uuid.NewString(), date: "2026-11-30"}
	g.run = seedRun(t, g.tenant, g.entity, g.acct, g.date, status, nil, nil)
	return g
}

func (g *guardRun) lockedTx(t *testing.T) pgx.Tx {
	t.Helper()
	ctx := context.Background()
	tx, err := testPool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(bankrec_account_key($1::uuid, $2::uuid)), pg_advisory_xact_lock(bankrec_account_day_key($1::uuid, $2::uuid, $3::date))`,
		g.tenant, g.acct, g.date)
	require.NoError(t, err)
	return tx
}

const insertPopulationSQL = `INSERT INTO reconciliation_populations (run_id, tenant_id, legal_entity_id, bank_account_id,
	statement_date, frozen_by_principal_id, bank_source, bank_statement_id, bank_source_watermark, bank_source_query, statement_currency,
	statement_opening_balance, statement_closing_balance, book_balances, book_balance_watermark, book_balance_query)
	VALUES ($1,$2,$3,$4,$5::date,'freezer-1','BNK-03','stmt-1','w','q','EUR',0,0,jsonb_build_object('EUR','0'),'w','q') RETURNING population_id::text`

func (g *guardRun) insertPopulation(ctx context.Context, tx pgx.Tx) (string, error) {
	var id string
	err := tx.QueryRow(ctx, insertPopulationSQL, g.run, g.tenant, g.entity, g.acct, g.date).Scan(&id)
	return id, err
}

// newPopulated is a run with a committed population, then moved to status (DRAFT stays DRAFT).
func newPopulated(t *testing.T, status string) *guardRun {
	t.Helper()
	g := newRunOnly(t, "DRAFT")
	tx := g.lockedTx(t)
	var err error
	g.pop, err = g.insertPopulation(context.Background(), tx)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(context.Background()))
	g.moveTo(t, status)
	return g
}

func (g *guardRun) moveTo(t *testing.T, status string) {
	t.Helper()
	ctx := context.Background()
	if status == "DRAFT" {
		return
	}
	_, err := testPool.Exec(ctx, `UPDATE reconciliation_runs SET status = 'RUNNING' WHERE run_id = $1`, g.run)
	require.NoError(t, err)
	switch status {
	case "RUNNING":
	case "CERTIFIED":
		_, err = testPool.Exec(ctx, `UPDATE reconciliation_runs SET status = 'CERTIFIED', certified_by_principal_id = 'certifier-1', certified_at = now(), population_id = $2 WHERE run_id = $1`, g.run, g.pop)
		require.NoError(t, err)
	case "SUPERSEDED", "FAILED", "EXCEPTIONS_OPEN", "READY_FOR_CERTIFICATION", "REPERFORMED":
		_, err = testPool.Exec(ctx, `UPDATE reconciliation_runs SET status = $2 WHERE run_id = $1`, g.run, status)
		require.NoError(t, err)
	default:
		t.Fatalf("unknown status %s", status)
	}
}

func (g *guardRun) bankLine(t *testing.T) string {
	cd := &certifiedDay{tenant: g.tenant, entity: g.entity, acct: g.acct, date: g.date}
	return cd.line(t, "UNMATCHED")
}

func (g *guardRun) insertBankPopLine(ctx context.Context, tx pgx.Tx, line string) error {
	_, err := tx.Exec(ctx, `INSERT INTO reconciliation_population_lines (population_id, tenant_id, statement_line_id, source_record_id, transaction_date, amount_cents,
		amount, currency, bank_reference, line_status, included, row_hash) VALUES ($1,$2,$3::uuid,$3,$4::date,1000,10,'EUR','r','UNMATCHED',true,'h')`,
		g.pop, g.tenant, line, g.date)
	return err
}

func (g *guardRun) insertBookPopLine(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `INSERT INTO reconciliation_book_population_lines (population_id, tenant_id, record_id, journal_id, reference, account_code, amount, currency,
		transaction_date, row_hash) VALUES ($1,$2,$3,$3,'ref','1000',10,'EUR',$4::date,'h')`, g.pop, g.tenant, uuid.NewString(), g.date)
	return err
}

const insertCertificateSQL = `INSERT INTO reconciliation_certificates (certificate_id, tenant_id, legal_entity_id, bank_account_id, statement_date,
	matched_line_count, certified_by_principal_id, certified_at, correlation_id, run_id, population_id, population_version,
	approved_reconciling_item_count, approved_reconciling_item_amount, balance_result, balance_currency, statement_closing_balance, book_balance,
	open_reconciling_item_count, open_reconciling_item_amount, unexplained_difference)
	VALUES (gen_random_uuid(), $1,$2,$3,$4::date,0,'certifier-1',now(),$5,$6,$7,1,0,0,'PASS','EUR',0,0,0,0,0)`

func (g *guardRun) insertCertificate(ctx context.Context, tx pgx.Tx, withRun bool) error {
	var run, pop any
	if withRun {
		run, pop = g.run, g.pop
	}
	_, err := tx.Exec(ctx, insertCertificateSQL, g.tenant, g.entity, g.acct, g.date, "corr-"+uuid.NewString()[:8], run, pop)
	return err
}

// ── the guards ───────────────────────────────────────────────────────────────

func TestInsertGuard_PopulationAsTheRuntimeRole(t *testing.T) {
	ctx := context.Background()
	for _, lv := range lockVariants() {
		t.Run("locks: "+lv.name, func(t *testing.T) {
			g := newRunOnly(t, "DRAFT")
			err := asApp(t, g.tenant, func(tx pgx.Tx) error {
				if err := lv.take(ctx, tx, g.tenant, g.acct, g.date); err != nil {
					return err
				}
				_, err := g.insertPopulation(ctx, tx)
				return err
			})
			if lv.ok {
				require.NoError(t, err)
			} else {
				requireInsertGuard(t, err, lv.name)
			}
		})
	}
	both := lockVariants()[0]
	for _, status := range []string{"RUNNING", "EXCEPTIONS_OPEN", "READY_FOR_CERTIFICATION", "REPERFORMED", "CERTIFIED", "SUPERSEDED", "FAILED"} {
		t.Run("run is "+status, func(t *testing.T) {
			g := newRunOnly(t, status)
			requireInsertGuard(t, asApp(t, g.tenant, func(tx pgx.Tx) error {
				if err := both.take(ctx, tx, g.tenant, g.acct, g.date); err != nil {
					return err
				}
				_, err := g.insertPopulation(ctx, tx)
				return err
			}), status)
		})
	}
	t.Run("a run that does not exist", func(t *testing.T) {
		g := newRunOnly(t, "DRAFT")
		g.run = uuid.NewString()
		requireInsertGuard(t, asApp(t, g.tenant, func(tx pgx.Tx) error {
			if err := both.take(ctx, tx, g.tenant, g.acct, g.date); err != nil {
				return err
			}
			_, err := g.insertPopulation(ctx, tx)
			return err
		}), "missing run")
	})
}

func TestInsertGuard_PopulationLinesAsTheRuntimeRole(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"bank", "book"} {
		insert := func(g *guardRun, tx pgx.Tx, line string) error {
			if kind == "bank" {
				return g.insertBankPopLine(ctx, tx, line)
			}
			return g.insertBookPopLine(ctx, tx)
		}
		for _, lv := range lockVariants() {
			t.Run(kind+" lines, locks: "+lv.name, func(t *testing.T) {
				g := newPopulated(t, "DRAFT")
				line := g.bankLine(t)
				err := asApp(t, g.tenant, func(tx pgx.Tx) error {
					if err := lv.take(ctx, tx, g.tenant, g.acct, g.date); err != nil {
						return err
					}
					return insert(g, tx, line)
				})
				if lv.ok {
					require.NoError(t, err)
				} else {
					requireInsertGuard(t, err, lv.name)
				}
			})
		}
		both := lockVariants()[0]
		for _, status := range []string{"RUNNING", "CERTIFIED", "SUPERSEDED"} {
			t.Run(kind+" lines, run is "+status, func(t *testing.T) {
				g := newPopulated(t, status)
				line := g.bankLine(t)
				requireInsertGuard(t, asApp(t, g.tenant, func(tx pgx.Tx) error {
					if err := both.take(ctx, tx, g.tenant, g.acct, g.date); err != nil {
						return err
					}
					return insert(g, tx, line)
				}), status)
			})
		}
	}
}

func TestInsertGuard_CertificateAsTheRuntimeRole(t *testing.T) {
	ctx := context.Background()
	both := lockVariants()[0]
	for _, status := range []string{"RUNNING", "EXCEPTIONS_OPEN", "READY_FOR_CERTIFICATION", "REPERFORMED"} {
		t.Run("allowed for a "+status+" run with the locks", func(t *testing.T) {
			g := newPopulated(t, status)
			require.NoError(t, asApp(t, g.tenant, func(tx pgx.Tx) error {
				if err := both.take(ctx, tx, g.tenant, g.acct, g.date); err != nil {
					return err
				}
				return g.insertCertificate(ctx, tx, true)
			}))
		})
	}
	for _, status := range []string{"DRAFT", "CERTIFIED", "SUPERSEDED", "FAILED"} {
		t.Run("refused for a "+status+" run", func(t *testing.T) {
			g := newPopulated(t, status)
			requireInsertGuard(t, asApp(t, g.tenant, func(tx pgx.Tx) error {
				if err := both.take(ctx, tx, g.tenant, g.acct, g.date); err != nil {
					return err
				}
				return g.insertCertificate(ctx, tx, true)
			}), status)
		})
	}
	for _, lv := range lockVariants()[1:] {
		t.Run("refused without the locks: "+lv.name, func(t *testing.T) {
			g := newPopulated(t, "RUNNING")
			requireInsertGuard(t, asApp(t, g.tenant, func(tx pgx.Tx) error {
				if err := lv.take(ctx, tx, g.tenant, g.acct, g.date); err != nil {
					return err
				}
				return g.insertCertificate(ctx, tx, true)
			}), lv.name)
		})
	}
	t.Run("a legacy certificate (no run) is exempt", func(t *testing.T) {
		g := newRunOnly(t, "DRAFT")
		require.NoError(t, asApp(t, g.tenant, func(tx pgx.Tx) error { return g.insertCertificate(ctx, tx, false) }))
	})
}

// Mutation check: drop each trigger and the write it refuses goes through, so the refusals above come from it.
func TestInsertGuard_MutationCheck(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		trigger, table string
		prepare        func(t *testing.T) (write func(tx pgx.Tx) error)
	}{
		{"trg_guard_population_insert", "reconciliation_populations", func(t *testing.T) func(pgx.Tx) error {
			g := newRunOnly(t, "RUNNING")
			return func(tx pgx.Tx) error { _, err := g.insertPopulation(ctx, tx); return err }
		}},
		{"trg_guard_population_lines_insert", "reconciliation_population_lines", func(t *testing.T) func(pgx.Tx) error {
			g := newPopulated(t, "RUNNING")
			line := g.bankLine(t)
			return func(tx pgx.Tx) error { return g.insertBankPopLine(ctx, tx, line) }
		}},
		{"trg_guard_book_population_lines_insert", "reconciliation_book_population_lines", func(t *testing.T) func(pgx.Tx) error {
			g := newPopulated(t, "RUNNING")
			return func(tx pgx.Tx) error { return g.insertBookPopLine(ctx, tx) }
		}},
		{"trg_guard_certificate_insert", "reconciliation_certificates", func(t *testing.T) func(pgx.Tx) error {
			g := newPopulated(t, "DRAFT")
			return func(tx pgx.Tx) error { return g.insertCertificate(ctx, tx, true) }
		}},
	} {
		t.Run(tc.trigger, func(t *testing.T) {
			write := tc.prepare(t)
			tx, err := testPool.Begin(ctx)
			require.NoError(t, err)
			defer tx.Rollback(ctx)
			requireInsertGuard(t, write(tx), "with the trigger (no locks, wrong run state)")
			tx2, err := testPool.Begin(ctx)
			require.NoError(t, err)
			defer tx2.Rollback(ctx)
			_, err = tx2.Exec(ctx, `DROP TRIGGER `+tc.trigger+` ON `+tc.table)
			require.NoError(t, err)
			require.NoError(t, write(tx2), "without %s the write is accepted: that trigger is what refuses it", tc.trigger)
		})
	}
}

// Rollback: the down migration removes only the guards; the up migration is re-runnable.
func TestInsertGuardMigration_RollbackAndReapply(t *testing.T) {
	ctx := context.Background()
	up, down := readMigrationFile(t, "000030_insert_path_guards.up.sql"), readMigrationFile(t, "000030_insert_path_guards.down.sql")
	t.Cleanup(func() { _, _ = testPool.Exec(ctx, up) })
	count := func() (trg, fn int) {
		require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname IN ('trg_guard_population_insert', 'trg_guard_population_lines_insert',
			'trg_guard_book_population_lines_insert', 'trg_guard_certificate_insert')`).Scan(&trg))
		require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM pg_proc WHERE proname IN ('guard_population_insert', 'guard_population_lines_insert',
			'guard_certificate_insert', 'bankrec_holds_account_day_exclusive', 'bankrec_insert_guard_failed')`).Scan(&fn))
		return
	}
	trg, fn := count()
	require.Equal(t, 4, trg)
	require.Equal(t, 5, fn)

	write := func() error {
		g := newRunOnly(t, "RUNNING")
		return asApp(t, g.tenant, func(tx pgx.Tx) error { _, err := g.insertPopulation(ctx, tx); return err })
	}
	requireInsertGuard(t, write(), "installed")
	_, err := testPool.Exec(ctx, down)
	require.NoError(t, err, "the down migration runs cleanly")
	trg, fn = count()
	require.Zero(t, trg)
	require.Zero(t, fn)
	require.NoError(t, write(), "rolled back: INSERTs are accepted from any path again")
	_, err = testPool.Exec(ctx, up)
	require.NoError(t, err)
	_, err = testPool.Exec(ctx, up)
	require.NoError(t, err, "re-runnable")
	requireInsertGuard(t, write(), "enforced again")
}

// Cost: one membership query per statement, not per row.
func TestInsertGuard_BulkPopulationLineCost(t *testing.T) {
	ctx := context.Background()
	g := newPopulated(t, "DRAFT")
	cd := &certifiedDay{tenant: g.tenant, entity: g.entity, acct: g.acct, date: g.date}
	_, err := testPool.Exec(ctx, `INSERT INTO statement_lines (statement_line_id, tenant_id, legal_entity_id, bank_account_id, statement_date, amount, currency_code,
		bank_reference, status, correlation_id, gl_cash_account_code)
		SELECT gen_random_uuid(), $1::uuid, $2::uuid, $3::uuid, $4::date, 1, 'EUR', 'b' || n, 'UNMATCHED', 'c' || n, '1000' FROM generate_series(1, 5000) n`, cd.tenant, cd.entity, cd.acct, cd.date)
	require.NoError(t, err)
	run := func(without bool) time.Duration {
		tx, err := testPool.Begin(ctx)
		require.NoError(t, err)
		defer tx.Rollback(ctx)
		_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(bankrec_account_key($1::uuid, $2::uuid)), pg_advisory_xact_lock(bankrec_account_day_key($1::uuid, $2::uuid, $3::date))`, g.tenant, g.acct, g.date)
		require.NoError(t, err)
		if without {
			_, err = tx.Exec(ctx, `DROP TRIGGER trg_guard_population_lines_insert ON reconciliation_population_lines`)
			require.NoError(t, err)
		}
		start := time.Now()
		_, err = tx.Exec(ctx, `INSERT INTO reconciliation_population_lines (population_id, tenant_id, statement_line_id, source_record_id, transaction_date, amount_cents,
			amount, currency, bank_reference, line_status, included, row_hash)
			SELECT $1::uuid, tenant_id, statement_line_id, statement_line_id::text, statement_date, 100, 1, 'EUR', bank_reference, 'UNMATCHED', true, 'h'
			FROM statement_lines WHERE tenant_id = $2 AND bank_account_id = $3`, g.pop, g.tenant, g.acct)
		require.NoError(t, err)
		return time.Since(start)
	}
	run(false) // warm up
	var with, without time.Duration
	for i := 0; i < 5; i++ {
		with += run(false)
		without += run(true)
	}
	t.Logf("5,000 population lines, mean of 5: %s with the guard, %s without", (with / 5).Round(time.Millisecond), (without / 5).Round(time.Millisecond))
	require.Less(t, float64(with), 2.0*float64(without)+float64(50*time.Millisecond), "the guard must stay a per-statement cost")
}
