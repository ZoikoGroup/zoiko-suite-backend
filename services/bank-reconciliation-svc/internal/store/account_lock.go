package store

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// BR-17c (migration 000029): writers are serialised with certification by two transaction-scoped advisory
// locks per bank account, taken ALWAYS in this order (account, then account-day):
//
//   - exclusive: StartRun, FreezePopulation, CertifyRun, SupersedeRun. Whoever holds them sees a stable
//     account: every writer that could change what a certificate counts has either committed (and is read) or
//     is waiting, or, for the database triggers, fails fast with 55P03.
//   - shared: reconciling-item declare, approve and reject. Many may run together; none overlaps a holder of
//     the exclusive locks.
//
// The keys are computed here and by the SQL functions bankrec_account_key and bankrec_account_day_key; the
// key-equality test keeps the two identical (a drift would make the triggers lock a different key than the
// service and silently stop serialising).
//
// The locks are taken before any row lock of the operation (the run's FOR UPDATE and so on), so the order is
// advisory then row everywhere and cannot cycle. A transaction never upgrades shared to exclusive.
//
// READ COMMITTED is mandatory: each statement then sees everything committed before it starts, which after the
// lock is won includes every writer that finished. Under REPEATABLE READ the snapshot would predate the lock.
type accountLockMode int

const (
	accountLockShared accountLockMode = iota
	accountLockExclusive
)

// defaultAccountLockWait is how long a transaction waits for a lock held by another before giving up with
// 55P03 (mapped to domain.ErrReconciliationBusy). It is SET LOCAL, so it applies to the rest of the
// transaction, which is the intent (nothing in these transactions should wait longer).
const defaultAccountLockWait = 5 * time.Second

// WithAccountLockWait overrides the wait (tests; an operator who runs very large freezes may raise it).
func WithAccountLockWait(d time.Duration) Option {
	return func(s *PgStore) { s.lockWait = d }
}

func (s *PgStore) accountLockWait() time.Duration {
	if s.lockWait > 0 {
		return s.lockWait
	}
	return defaultAccountLockWait
}

func hashKey(s string) int64 {
	sum := sha256.Sum256([]byte(s))
	return int64(binary.BigEndian.Uint64(sum[:8]))
}

// canonicalID is the lower-case hyphenated form PostgreSQL prints for a uuid (what the SQL functions hash).
func canonicalID(id string) (string, error) {
	u, err := uuid.Parse(id)
	if err != nil {
		return "", domain.ErrInvalidIdentifier
	}
	return u.String(), nil
}

// canonicalDate is YYYY-MM-DD, as to_char(date, 'YYYY-MM-DD') prints it. Anything after the date (a
// timestamp suffix) is ignored; a value that is not a date is an invalid identifier, as the database
// would have said.
func canonicalDate(d string) (string, error) {
	if len(d) < 10 {
		return "", domain.ErrInvalidIdentifier
	}
	t, err := time.Parse("2006-01-02", d[:10])
	if err != nil {
		return "", domain.ErrInvalidIdentifier
	}
	return t.Format("2006-01-02"), nil
}

func accountKey(tenantID, accountID string) (int64, error) {
	t, err := canonicalID(tenantID)
	if err != nil {
		return 0, err
	}
	a, err := canonicalID(accountID)
	if err != nil {
		return 0, err
	}
	return hashKey("bankrec:acct:v1|" + t + "|" + a), nil
}

func accountDayKey(tenantID, accountID, date string) (int64, error) {
	t, err := canonicalID(tenantID)
	if err != nil {
		return 0, err
	}
	a, err := canonicalID(accountID)
	if err != nil {
		return 0, err
	}
	d, err := canonicalDate(date)
	if err != nil {
		return 0, err
	}
	return hashKey("bankrec:acctday:v1|" + t + "|" + a + "|" + d), nil
}

// lockAccountDay takes the account lock, then the account-day lock, in the given mode. It must be the first
// thing the transaction does after the tenant is set.
func (s *PgStore) lockAccountDay(ctx context.Context, tx pgx.Tx, tenantID, accountID, date string, mode accountLockMode) error {
	acct, err := accountKey(tenantID, accountID)
	if err != nil {
		return err
	}
	day, err := accountDayKey(tenantID, accountID, date)
	if err != nil {
		return err
	}
	var iso string
	if err := tx.QueryRow(ctx, `SELECT current_setting('transaction_isolation'), set_config('lock_timeout', $1, true)`,
		fmt.Sprintf("%dms", s.accountLockWait().Milliseconds())).Scan(&iso, new(string)); err != nil {
		return err
	}
	if iso != "read committed" {
		return fmt.Errorf("reconciliation account locks need a READ COMMITTED transaction, this one is %s", iso)
	}
	fn := "pg_advisory_xact_lock_shared"
	if mode == accountLockExclusive {
		fn = "pg_advisory_xact_lock"
	}
	for _, key := range []int64{acct, day} { // account first, then day: the one order everywhere
		if _, err := tx.Exec(ctx, `SELECT `+fn+`($1)`, key); err != nil {
			return err
		}
	}
	return nil
}

// lockRunAccountDay locks the account and day of an existing run. The run's account and date never change,
// so reading them before the lock is safe; everything else about the run is read after it.
func (s *PgStore) lockRunAccountDay(ctx context.Context, tx pgx.Tx, tenantID, runID string, mode accountLockMode) error {
	var acct, date string
	err := tx.QueryRow(ctx, `SELECT bank_account_id::text, statement_date::text FROM reconciliation_runs
		WHERE run_id = $1 AND tenant_id = $2`, runID, tenantID).Scan(&acct, &date)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrRunNotFound
	}
	if err != nil {
		return err
	}
	return s.lockAccountDay(ctx, tx, tenantID, acct, date, mode)
}
