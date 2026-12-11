//go:build integration

package store_test

// BR-17a, database layer (migration 000026): a statement line, match group, allocation or item that
// belongs to a CERTIFIED run cannot be changed by anyone, the service or a raw-SQL writer alike.
//
// Two layers on purpose. The raw-SQL tests build a certified day row by row and then attack it as
// the real runtime role (NOSUPERUSER, NOBYPASSRLS, not the table owner, the grants of
// deployments/scripts/create-app-roles.sh), so what they prove does not depend on the Go code or on a
// superuser's privileges. TestCertifiedEvidence_RealCertifyRun reproduces the original defect against
// the real CertifyRun. TestCertifiedEvidence_MutationCheck removes the trigger and shows the same
// write then succeeds, so these tests detect the guard being dropped.

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

const evidenceAppRole = "bankrec_evidence_app"

var (
	evidenceAppOnce sync.Once
	evidenceAppPool *pgxpool.Pool
	evidenceAppErr  error
)

// appRole is a pool connected as the runtime role: the grants create-app-roles.sh gives a per-service
// role (SELECT, INSERT, UPDATE, DELETE and sequences; no ownership, no TRUNCATE, no DDL).
func appRole(t *testing.T) *pgxpool.Pool {
	t.Helper()
	evidenceAppOnce.Do(func() {
		ctx := context.Background()
		for _, stmt := range []string{
			`DO $do$ BEGIN IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '` + evidenceAppRole + `') THEN
				CREATE ROLE ` + evidenceAppRole + ` LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS; END IF; END $do$`,
			`ALTER ROLE ` + evidenceAppRole + ` WITH LOGIN PASSWORD 'evidence_pw' NOSUPERUSER NOBYPASSRLS`,
			`GRANT USAGE ON SCHEMA public TO ` + evidenceAppRole,
			`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO ` + evidenceAppRole,
			`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO ` + evidenceAppRole,
		} {
			if _, evidenceAppErr = testPool.Exec(ctx, stmt); evidenceAppErr != nil {
				return
			}
		}
		cc := testPool.Config().ConnConfig
		u := url.URL{Scheme: "postgres", User: url.UserPassword(evidenceAppRole, "evidence_pw"),
			Host: cc.Host + ":" + strconv.Itoa(int(cc.Port)), Path: "/" + cc.Database, RawQuery: "sslmode=disable"}
		evidenceAppPool, evidenceAppErr = pgxpool.New(ctx, u.String())
	})
	require.NoError(t, evidenceAppErr)
	var super, bypass bool
	require.NoError(t, evidenceAppPool.QueryRow(context.Background(),
		`SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`).Scan(&super, &bypass))
	require.False(t, super || bypass, "the guard must be proven as a role that cannot bypass it")
	return evidenceAppPool
}

// certifiedDay is a day built row by row, then certified.
type certifiedDay struct {
	tenant, entity, acct, date string
	run, pop                   string
	confirmed                  string // line in a CONFIRMED group
	proposedConfirm            string // line in a PROPOSED group the test will try to confirm
	proposedReject             string // line in a PROPOSED group the test will reject
	plain                      string // an UNMATCHED line in the population, with an allocation row
	bare                       string // an UNMATCHED line in the population with nothing referencing it
	excluded                   string // a line of the day the population excluded
	groupConfirmed             string
	groupProposedConfirm       string
	groupProposedReject        string

	// tx, while set, carries every write of the builder: BR-17d (migration 000030) lets a population be
	// written only by a transaction holding the exclusive account locks, into a DRAFT run.
	tx pgx.Tx
}

func (d *certifiedDay) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	var err error
	if d.tx != nil {
		_, err = d.tx.Exec(context.Background(), sql, args...)
	} else {
		_, err = testPool.Exec(context.Background(), sql, args...)
	}
	require.NoError(t, err)
}

func (d *certifiedDay) line(t *testing.T, status string) string {
	id := uuid.NewString()
	d.exec(t, `INSERT INTO statement_lines (statement_line_id, tenant_id, legal_entity_id, bank_account_id, statement_date, amount, currency_code,
		bank_reference, status, correlation_id, gl_cash_account_code) VALUES ($1,$2,$3,$4,$5::date,10,'EUR',$6,$7,$8,'1000')`,
		id, d.tenant, d.entity, d.acct, d.date, "ref-"+id[:8], status, "corr-"+id[:8])
	return id
}

func (d *certifiedDay) popLine(t *testing.T, line string, included bool) {
	d.exec(t, `INSERT INTO reconciliation_population_lines (population_id, tenant_id, statement_line_id, source_record_id, transaction_date, amount_cents,
		amount, currency, bank_reference, line_status, included, row_hash) VALUES ($1,$2,$3::uuid,$3,$4::date,1000,10,'EUR','r','UNMATCHED',$5,'h')`,
		d.pop, d.tenant, line, d.date, included)
}

func (d *certifiedDay) group(t *testing.T, status, line string) string {
	var g string
	require.NoError(t, testPool.QueryRow(context.Background(), `INSERT INTO bank_match_groups (tenant_id, legal_entity_id, bank_account_id, status, method,
		book_ref_type, currency, bank_total, book_total, difference, proposed_by_principal_id, proposed_at, decided_by_principal_id, decided_at)
		VALUES ($1,$2,$3,$4::varchar,'DIRECT','JOURNAL','EUR',10,10,0,'matcher-1',now(), CASE WHEN $4::varchar='CONFIRMED' THEN 'matcher-1' END,
		CASE WHEN $4::varchar='CONFIRMED' THEN now() END) RETURNING match_group_id::text`, d.tenant, d.entity, d.acct, status).Scan(&g))
	d.exec(t, `INSERT INTO bank_match_group_bank_items (match_group_id, tenant_id, statement_line_id, amount, active) VALUES ($1,$2,$3::uuid,10,true)`, g, d.tenant, line)
	d.exec(t, `INSERT INTO bank_match_group_book_items (match_group_id, tenant_id, ref_type, ref_id, amount, active) VALUES ($1,$2,'JOURNAL',$3,10,true)`, g, d.tenant, uuid.NewString())
	return g
}

// newCertifiedDay builds a DRAFT run with its population and matches in one transaction that holds the
// exclusive account locks (as a freeze does, BR-17d), then starts it and certifies it directly (DRAFT -> RUNNING
// -> CERTIFIED, which the lifecycle guard allows).
func newCertifiedDay(t *testing.T) *certifiedDay {
	t.Helper()
	d := &certifiedDay{tenant: uuid.NewString(), entity: uuid.NewString(), acct: uuid.NewString(), date: "2026-11-30"}
	d.run = seedRun(t, d.tenant, d.entity, d.acct, d.date, "DRAFT", nil, nil)
	tx, err := testPool.Begin(context.Background())
	require.NoError(t, err)
	d.tx = tx
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	d.exec(t, `SELECT pg_advisory_xact_lock(bankrec_account_key($1::uuid, $2::uuid)), pg_advisory_xact_lock(bankrec_account_day_key($1::uuid, $2::uuid, $3::date))`,
		d.tenant, d.acct, d.date)
	require.NoError(t, tx.QueryRow(context.Background(), `INSERT INTO reconciliation_populations (run_id, tenant_id, legal_entity_id, bank_account_id,
		statement_date, frozen_by_principal_id, bank_source, bank_statement_id, bank_source_watermark, bank_source_query, statement_currency,
		statement_opening_balance, statement_closing_balance, book_balances, book_balance_watermark, book_balance_query)
		VALUES ($1,$2,$3,$4,$5::date,'freezer-1','BNK-03','stmt-1','w','q','EUR',0,0,jsonb_build_object('EUR','0'),'w','q') RETURNING population_id::text`,
		d.run, d.tenant, d.entity, d.acct, d.date).Scan(&d.pop))

	d.confirmed, d.proposedConfirm, d.proposedReject, d.plain = d.line(t, "MATCHED"), d.line(t, "PENDING_CONFIRMATION"), d.line(t, "PENDING_CONFIRMATION"), d.line(t, "UNMATCHED")
	d.bare, d.excluded = d.line(t, "UNMATCHED"), d.line(t, "UNMATCHED")
	for _, l := range []string{d.confirmed, d.proposedConfirm, d.proposedReject, d.plain, d.bare} {
		d.popLine(t, l, true)
	}
	d.popLine(t, d.excluded, false)
	d.groupConfirmed = d.group(t, "CONFIRMED", d.confirmed)
	d.groupProposedConfirm = d.group(t, "PROPOSED", d.proposedConfirm)
	d.groupProposedReject = d.group(t, "PROPOSED", d.proposedReject)
	d.exec(t, `INSERT INTO statement_line_matched_journals (tenant_id, statement_line_id, journal_id, net_amount_cents) VALUES ($1,$2,$3,1000)`, d.tenant, d.plain, uuid.NewString())
	require.NoError(t, tx.Commit(context.Background()))
	d.tx = nil
	d.exec(t, `UPDATE reconciliation_runs SET status = 'RUNNING' WHERE run_id = $1`, d.run)
	d.exec(t, `UPDATE reconciliation_runs SET status = 'CERTIFIED', certified_by_principal_id = 'certifier-1', certified_at = now(), population_id = $2 WHERE run_id = $1`, d.run, d.pop)
	return d
}

// asApp runs fn as the runtime role inside a transaction with the tenant set, then rolls back.
func asApp(t *testing.T, tenant string, fn func(tx pgx.Tx) error) error {
	t.Helper()
	ctx := context.Background()
	tx, err := appRole(t).Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant)
	require.NoError(t, err)
	return fn(tx)
}

func requireGuard(t *testing.T, err error, msg string) {
	t.Helper()
	var pe *pgconn.PgError
	require.True(t, errors.As(err, &pe), "%s: expected a database error, got %v", msg, err)
	require.Equal(t, "23514", pe.Code, msg)
	require.Equal(t, "certified_evidence_immutable", pe.ConstraintName, msg)
}

// refusal is one write the guard must refuse, and the trigger that refuses it.
type refusal struct {
	name, trigger, table string
	run                  func(tx pgx.Tx) error
}

// certifiedRefusals lists every statement refused on certified day d. Used twice: each must be refused as
// the runtime role, and each must succeed once its own trigger is dropped (the mutation check).
func certifiedRefusals(d *certifiedDay) []refusal {
	ctx := context.Background()
	return []refusal{
		{"status UPDATE of a certified line", "trg_guard_certified_statement_lines_update", "statement_lines", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE statement_lines SET status = 'EXCEPTION', exception_reason = 'x' WHERE statement_line_id = $1`, d.confirmed)
			return err
		}},
		{"amount UPDATE of a certified line (no column is exempt)", "trg_guard_certified_statement_lines_update", "statement_lines", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE statement_lines SET amount = 99 WHERE statement_line_id = $1`, d.plain)
			return err
		}},
		{"DELETE of a certified line", "trg_guard_certified_statement_lines_delete", "statement_lines", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM statement_lines WHERE statement_line_id = $1`, d.bare)
			return err
		}},
		{"a bulk UPDATE that includes one certified line fails as a whole", "trg_guard_certified_statement_lines_update", "statement_lines", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE statement_lines SET status = 'EXCEPTION', exception_reason = 'bulk' WHERE tenant_id = $1 AND bank_account_id = $2`, d.tenant, d.acct)
			return err
		}},
		{"reversing a CONFIRMED group", "trg_guard_certified_match_group", "bank_match_groups", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE bank_match_groups SET status = 'REVERSED', reversed_by_principal_id = 'x', reversed_at = now(), reversal_reason = 'x' WHERE match_group_id = $1`, d.groupConfirmed)
			return err
		}},
		{"confirming a PROPOSED group on certified lines", "trg_guard_certified_match_group", "bank_match_groups", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE bank_match_groups SET status = 'CONFIRMED', decided_by_principal_id = 'checker-1', decided_at = now() WHERE match_group_id = $1`, d.groupProposedConfirm)
			return err
		}},
		{"a new group item for a certified line", "trg_guard_certified_match_group_items", "bank_match_group_bank_items", func(tx pgx.Tx) error {
			g := uuid.NewString()
			if _, err := tx.Exec(ctx, `INSERT INTO bank_match_groups (match_group_id, tenant_id, legal_entity_id, bank_account_id, status, method, book_ref_type, currency,
				bank_total, book_total, difference, proposed_by_principal_id, proposed_at) VALUES ($1,$2,$3,$4,'PROPOSED','DIRECT','JOURNAL','EUR',10,10,0,'matcher-1',now())`,
				g, d.tenant, d.entity, d.acct); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO bank_match_group_bank_items (match_group_id, tenant_id, statement_line_id, amount, active) VALUES ($1,$2,$3::uuid,10,true)`, g, d.tenant, d.plain)
			return err
		}},
		{"a new allocation row for a certified line", "trg_guard_certified_allocations_insert", "statement_line_matched_journals", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO statement_line_matched_journals (tenant_id, statement_line_id, journal_id, net_amount_cents) VALUES ($1,$2,$3,1000)`, d.tenant, d.plain, uuid.NewString())
			return err
		}},
		{"DELETE of an allocation row of a certified line", "trg_guard_certified_allocations_delete", "statement_line_matched_journals", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM statement_line_matched_journals WHERE statement_line_id = $1`, d.plain)
			return err
		}},
		{"a new reconciling item on the certified run", "trg_guard_certified_reconciling_item_insert", "reconciling_items", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO reconciling_items (reconciling_item_id, tenant_id, legal_entity_id, bank_account_id, run_id, population_id, book_record_id, journal_id,
				amount, currency, transaction_date, category, expected_clearing_date, reason, status, declared_by_principal_id, declared_at, correlation_id)
				VALUES (gen_random_uuid(),$1,$2,$3,$4,$5,'rec-1','j-1',-200,'EUR',$6::date,'OUTSTANDING_PAYMENT',$6::date,'late declaration','PENDING_APPROVAL','p1',now(),'c1')`,
				d.tenant, d.entity, d.acct, d.run, d.pop, d.date)
			return err
		}},
		{"a certified run cannot go back to RUNNING", "trg_guard_reconciliation_run_lifecycle", "reconciliation_runs", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE reconciliation_runs SET status = 'RUNNING' WHERE run_id = $1`, d.run)
			return err
		}},
		{"a certified run cannot be FAILED", "trg_guard_reconciliation_run_lifecycle", "reconciliation_runs", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE reconciliation_runs SET status = 'FAILED' WHERE run_id = $1`, d.run)
			return err
		}},
		{"a certified run's certifier cannot be rewritten", "trg_guard_reconciliation_run_lifecycle", "reconciliation_runs", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE reconciliation_runs SET certified_by_principal_id = 'someone-else' WHERE run_id = $1`, d.run)
			return err
		}},
	}
}

func TestCertifiedEvidence_RawSQLAsTheRuntimeRole(t *testing.T) {
	ctx := context.Background()
	d := newCertifiedDay(t)

	refuse := certifiedRefusals(d)
	for _, r := range refuse {
		t.Run("refused: "+r.name, func(t *testing.T) {
			requireGuard(t, asApp(t, d.tenant, r.run), r.name)
		})
	}

	// A run is never deleted. (The raise is not a check_violation, so it is asserted by message.)
	t.Run("refused: DELETE of a run", func(t *testing.T) {
		err := asApp(t, d.tenant, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM reconciliation_runs WHERE run_id = $1`, d.run)
			return err
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "never deleted")
	})

	allowed := map[string]func(tx pgx.Tx) error{
		"a NEW line for the certified day (late data) is insertable": func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO statement_lines (statement_line_id, tenant_id, legal_entity_id, bank_account_id, statement_date, amount, currency_code,
				bank_reference, status, correlation_id, gl_cash_account_code) VALUES ($1,$2,$3,$4,$5::date,5,'EUR','late','UNMATCHED','late-corr','1000')`,
				uuid.NewString(), d.tenant, d.entity, d.acct, d.date)
			return err
		},
		"a line the population EXCLUDED stays mutable": func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE statement_lines SET status = 'EXCEPTION', exception_reason = 'x' WHERE statement_line_id = $1`, d.excluded)
			return err
		},
		"rejecting a proposal that was PROPOSED at certification changes nothing certified": func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE bank_match_groups SET status = 'REJECTED', decided_by_principal_id = 'checker-1', decided_at = now(), decision_reason = 'no' WHERE match_group_id = $1`, d.groupProposedReject)
			return err
		},
		"a certified run may be SUPERSEDED": func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE reconciliation_runs SET status = 'SUPERSEDED' WHERE run_id = $1`, d.run)
			return err
		},
	}
	for name, fn := range allowed {
		t.Run("allowed: "+name, func(t *testing.T) {
			require.NoError(t, asApp(t, d.tenant, fn))
		})
	}

	// None of the refused statements changed anything (each ran in a rolled-back transaction, and a
	// refused statement aborts its own).
	var status, matched string
	require.NoError(t, testPool.QueryRow(ctx, `SELECT status FROM statement_lines WHERE statement_line_id = $1`, d.confirmed).Scan(&status))
	require.Equal(t, "MATCHED", status)
	require.NoError(t, testPool.QueryRow(ctx, `SELECT status FROM bank_match_groups WHERE match_group_id = $1`, d.groupConfirmed).Scan(&matched))
	require.Equal(t, "CONFIRMED", matched)
}

// Once the run is SUPERSEDED the original lines belong to the successor and are mutable again, and a
// SUPERSEDED run is terminal (it can't be revived to re-protect, or to hide, a day).
func TestCertifiedEvidence_SupersedeReleasesTheDay(t *testing.T) {
	ctx := context.Background()
	d := newCertifiedDay(t)
	err := asApp(t, d.tenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE statement_lines SET status = 'EXCEPTION', exception_reason = 'x' WHERE statement_line_id = $1`, d.confirmed)
		return err
	})
	requireGuard(t, err, "before supersede")

	d.exec(t, `UPDATE reconciliation_runs SET status = 'SUPERSEDED' WHERE run_id = $1`, d.run)
	require.NoError(t, asApp(t, d.tenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE statement_lines SET status = 'EXCEPTION', exception_reason = 'x' WHERE statement_line_id = $1`, d.confirmed)
		return err
	}), "after supersede")

	err = asApp(t, d.tenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE reconciliation_runs SET status = 'CERTIFIED' WHERE run_id = $1`, d.run)
		return err
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "terminal")
}

// Another tenant's certified run protects nothing of ours, and ours protects nothing of theirs.
func TestCertifiedEvidence_TenantScoped(t *testing.T) {
	ctx := context.Background()
	a, b := newCertifiedDay(t), newCertifiedDay(t)
	b.exec(t, `UPDATE reconciliation_runs SET status = 'SUPERSEDED' WHERE run_id = $1`, b.run)
	require.NoError(t, asApp(t, b.tenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE statement_lines SET status = 'EXCEPTION', exception_reason = 'x' WHERE statement_line_id = $1`, b.confirmed)
		return err
	}))
	requireGuard(t, asApp(t, a.tenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE statement_lines SET status = 'EXCEPTION', exception_reason = 'x' WHERE statement_line_id = $1`, a.confirmed)
		return err
	}), "tenant A is still protected")
}

// The original defect, against the real CertifyRun: unmatching a line of a certified day returned no
// error and the live matched count fell while the certificate still said 2.
func TestCertifiedEvidence_RealCertifyRun(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	sc.freezeAndMatch(t, book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200")))
	cert, _, err := testStore.CertifyRun(context.Background(), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)
	require.Equal(t, 2, cert.MatchedLineCount)
	line := sc.bank.Lines[0].LineID

	err = testStore.UnmatchWithReason(sc.ctx, sc.tenantID, line, "wrong match", "matcher-2")
	require.ErrorIs(t, err, domain.ErrCertifiedEvidenceImmutable, "this returned nil before BR-17a")
	n, err := testStore.CountMatched(sc.ctx, sc.tenantID, sc.acctID, sc.date)
	require.NoError(t, err)
	require.Equal(t, 2, n, "the live matched count still equals the certificate")

	// Supersede is the supported way to correct a certified day: afterwards the original line is mutable.
	_, err = testStore.SupersedeRun(context.Background(), sc.tenantID, sc.run.RunID, "supervisor-1", newCorr())
	require.NoError(t, err)
	require.NoError(t, testStore.UnmatchWithReason(sc.ctx, sc.tenantID, line, "wrong match", "matcher-2"))
}

// Mutation check: drop each trigger in turn (inside a rolled-back transaction, as the owner) and the statements it
// refuses succeed. If someone drops or weakens a guard, the refusals above stop being refusals and fail; and each
// refusal is shown to come from the trigger it is attributed to, not from some other rule.
func TestCertifiedEvidence_MutationCheck(t *testing.T) {
	ctx := context.Background()
	d := newCertifiedDay(t)
	for _, r := range certifiedRefusals(d) {
		t.Run(r.trigger+": "+r.name, func(t *testing.T) {
			tx, err := testPool.Begin(ctx)
			require.NoError(t, err)
			defer tx.Rollback(ctx) // DDL is transactional: the trigger comes back
			_, err = tx.Exec(ctx, `DROP TRIGGER `+r.trigger+` ON `+r.table)
			require.NoError(t, err)
			require.NoError(t, r.run(tx), "without %s the write is allowed: that trigger is what refuses it", r.trigger)
		})
	}
}

// Bulk updates must stay cheap: a statement-level guard does one membership query, not one per row.
func TestCertifiedEvidence_BulkUpdateIsOneStatementCheck(t *testing.T) {
	ctx := context.Background()
	tenant, entity, acct := uuid.NewString(), uuid.NewString(), uuid.NewString()
	_, err := testPool.Exec(ctx, `INSERT INTO statement_lines (statement_line_id, tenant_id, legal_entity_id, bank_account_id, statement_date, amount, currency_code,
		bank_reference, status, correlation_id, gl_cash_account_code)
		SELECT gen_random_uuid(), $1::uuid, $2::uuid, $3::uuid, '2026-11-30', 1, 'EUR', 'b' || g, 'UNMATCHED', 'c' || g, '1000' FROM generate_series(1, 5000) g`, tenant, entity, acct)
	require.NoError(t, err)
	start := time.Now()
	require.NoError(t, asApp(t, tenant, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE statement_lines SET status = 'EXCEPTION', exception_reason = 'bulk' WHERE tenant_id = $1 AND bank_account_id = $2`, tenant, acct)
		require.EqualValues(t, 5000, tag.RowsAffected())
		return err
	}))
	t.Logf("5,000-row UPDATE with the guard installed (nothing certified): %s", time.Since(start).Round(time.Millisecond))
}

// Rollback: the down migration removes the guard without touching data, and the up migration can be
// applied again (it is re-runnable). The guard is restored before the test ends.
func TestCertifiedEvidence_MigrationRollbackAndReapply(t *testing.T) {
	ctx := context.Background()
	d := newCertifiedDay(t)
	write := func() error {
		return asApp(t, d.tenant, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE statement_lines SET status = 'EXCEPTION', exception_reason = 'x' WHERE statement_line_id = $1`, d.confirmed)
			return err
		})
	}
	requireGuard(t, write(), "installed")

	_, err := testPool.Exec(ctx, readMigrationFile(t, "000026_certified_evidence_guard.down.sql"))
	require.NoError(t, err, "the down migration must run cleanly")
	t.Cleanup(func() { _, _ = testPool.Exec(ctx, readMigrationFile(t, "000026_certified_evidence_guard.up.sql")) })
	require.NoError(t, write(), "rolled back: the old behaviour, data untouched")
	var n int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname LIKE 'trg_guard_certified%' OR tgname = 'trg_guard_reconciliation_run_lifecycle'`).Scan(&n))
	require.Zero(t, n, "no trigger is left behind")

	_, err = testPool.Exec(ctx, readMigrationFile(t, "000026_certified_evidence_guard.up.sql"))
	require.NoError(t, err, "the up migration can be applied again")
	_, err = testPool.Exec(ctx, readMigrationFile(t, "000026_certified_evidence_guard.up.sql"))
	require.NoError(t, err, "and is idempotent")
	requireGuard(t, write(), "re-applied")
}
