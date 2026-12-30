package store

// Tracker TR-04 (SPEC_DEVIATIONS A16, B39; migration 000029): durable became-stale timers for published cash positions.
// See domain/tr04_stale_timer.go for the rule. Timers notify; they never decide whether cash may be used.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/treasury-svc/internal/domain"
)

const staleTimerColumns = `
	timer_id::text, tenant_id, legal_entity_id::text, snapshot_id::text, reporting_currency,
	source_bank_account_id, source_as_of, policy_version, threshold_seconds, due_at, timer_version,
	status, fired_at, cancelled_at, cancel_reason, created_at`

func scanStaleTimer(row pgx.Row, t *domain.CashPositionStaleTimer) error {
	return row.Scan(&t.TimerID, &t.TenantID, &t.LegalEntityID, &t.SnapshotID, &t.ReportingCurrency,
		&t.SourceBankAccountID, &t.SourceAsOf, &t.PolicyVersion, &t.ThresholdSeconds, &t.DueAt, &t.TimerVersion,
		&t.Status, &t.FiredAt, &t.CancelledAt, &t.CancelReason, &t.CreatedAt)
}

// armStaleTimer schedules snap's became-stale notification inside the transaction that publishes it. A snapshot that
// composed no bank balance has nothing that ages and gets no timer.
func armStaleTimer(ctx context.Context, tx pgx.Tx, snap *domain.CashPositionSnapshot) error {
	account, asOf, due, ok := domain.StaleTimerSchedule(snap.AccountBreakdown)
	if !ok {
		return nil
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO cash_position_stale_timers (tenant_id, legal_entity_id, snapshot_id, reporting_currency,
			source_bank_account_id, source_as_of, policy_version, threshold_seconds, due_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		snap.TenantID, snap.LegalEntityID, snap.SnapshotID, snap.ReportingCurrency,
		account, asOf, domain.CashPositionStalePolicyVersion, int64(domain.BankBalanceStalenessThreshold/time.Second), due)
	return err
}

// cancelStaleTimer cancels snapshotID's timer, if it is still scheduled, inside tx.
func cancelStaleTimer(ctx context.Context, tx pgx.Tx, tenantID, snapshotID, reason string) error {
	_, err := tx.Exec(ctx, `
		UPDATE cash_position_stale_timers SET status = 'CANCELLED', cancelled_at = now(), cancel_reason = $3
		 WHERE tenant_id = $1 AND snapshot_id::text = $2 AND status = 'SCHEDULED'`, tenantID, snapshotID, reason)
	return err
}

// GetCashPositionStaleTimer returns a snapshot's timer (operations and tests); ErrCashPositionSnapshotNotFound when it
// has none.
func (s *PgStore) GetCashPositionStaleTimer(ctx context.Context, tenantID, snapshotID string) (*domain.CashPositionStaleTimer, error) {
	var t domain.CashPositionStaleTimer
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return scanStaleTimer(tx.QueryRow(ctx, `SELECT `+staleTimerColumns+` FROM cash_position_stale_timers
			WHERE tenant_id = $1 AND snapshot_id::text = $2`, tenantID, snapshotID), &t)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrCashPositionSnapshotNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return &t, nil
}

type dueStaleTimer struct {
	tenantID, timerID string
	version           int
}

// withStaleScan runs fn with app.cash_position_stale_scan installed: the sweep's one cross-tenant read (SELECT only,
// migration 000029). Under FORCE RLS an unscoped reader would see nothing and report nothing wrong.
func (s *PgStore) withStaleScan(ctx context.Context, fn func(tx pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin stale timer scan: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.cash_position_stale_scan', 'true', true)"); err != nil {
		return fmt.Errorf("set stale timer scan context: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PgStore) scanStaleTimers(ctx context.Context, query string, limit int) ([]dueStaleTimer, error) {
	var out []dueStaleTimer
	err := s.withStaleScan(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, limit, domain.CashPositionStalePolicyVersion)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d dueStaleTimer
			if err := rows.Scan(&d.tenantID, &d.timerID, &d.version); err != nil {
				return err
			}
			out = append(out, d)
		}
		return rows.Err()
	})
	return out, err
}

// SweepCashPositionStaleTimers does one pass of at most limit timers of each kind:
//
//  1. Timers scheduled under an older policy version are recomputed under the current one (version + 1), whether due
//     or not, so a changed rule takes effect before anything fires under the old one.
//  2. Due timers fire. Each in its own transaction scoped to its tenant: the timer is locked and must still be the
//     SCHEDULED version the scan read (the fence); its snapshot must still be PUBLISHED (otherwise the timer is
//     cancelled) and stale at the database's clock; then the timer is marked FIRED and cash-position.became-stale is
//     enqueued in the same transaction. A crash before commit leaves the timer SCHEDULED, so it fires on a later
//     pass; after commit it is FIRED and never fires again.
//
// An error on one timer stops the pass with the counts so far; the sweep runs again on its next tick.
func (s *PgStore) SweepCashPositionStaleTimers(ctx context.Context, limit int) (domain.StaleSweepResult, error) {
	var res domain.StaleSweepResult
	stale, err := s.scanStaleTimers(ctx, `
		SELECT tenant_id, timer_id::text, timer_version FROM cash_position_stale_timers
		 WHERE status = 'SCHEDULED' AND policy_version <> $2
		 ORDER BY due_at, timer_id LIMIT $1`, limit)
	if err != nil {
		return res, fmt.Errorf("scan stale timers to recompute: %w", err)
	}
	for _, d := range stale {
		done, err := s.rearmStaleTimer(ctx, d)
		if err != nil {
			return res, fmt.Errorf("recompute stale timer %s: %w", d.timerID, err)
		}
		if done {
			res.Rearmed++
		}
	}
	due, err := s.scanStaleTimers(ctx, `
		SELECT tenant_id, timer_id::text, timer_version FROM cash_position_stale_timers
		 WHERE status = 'SCHEDULED' AND due_at <= now() AND policy_version = $2
		 ORDER BY due_at, timer_id LIMIT $1`, limit)
	if err != nil {
		return res, fmt.Errorf("scan due stale timers: %w", err)
	}
	for _, d := range due {
		outcome, err := s.fireStaleTimer(ctx, d)
		if err != nil {
			return res, fmt.Errorf("fire stale timer %s: %w", d.timerID, err)
		}
		switch outcome {
		case domain.StaleTimerFired:
			res.Fired++
		case domain.StaleTimerCancelled:
			res.Cancelled++
		}
	}
	return res, nil
}

// lockStaleTimer locks d's timer in its tenant's transaction; ok is false when it is no longer the scheduled version
// the scan read (fired, cancelled or rescheduled meanwhile).
func lockStaleTimer(ctx context.Context, tx pgx.Tx, d dueStaleTimer) (*domain.CashPositionStaleTimer, bool, error) {
	var t domain.CashPositionStaleTimer
	err := scanStaleTimer(tx.QueryRow(ctx, `SELECT `+staleTimerColumns+` FROM cash_position_stale_timers
		WHERE tenant_id = $1 AND timer_id::text = $2 FOR UPDATE`, d.tenantID, d.timerID), &t)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if t.Status != domain.StaleTimerScheduled || t.TimerVersion != d.version {
		return nil, false, nil
	}
	return &t, true, nil
}

func (s *PgStore) rearmStaleTimer(ctx context.Context, d dueStaleTimer) (bool, error) {
	done := false
	err := s.withRLS(ctx, d.tenantID, func(tx pgx.Tx) error {
		t, ok, err := lockStaleTimer(ctx, tx, d)
		if err != nil || !ok || t.PolicyVersion == domain.CashPositionStalePolicyVersion {
			return err
		}
		threshold := int64(domain.BankBalanceStalenessThreshold / time.Second)
		if _, err := tx.Exec(ctx, `
			UPDATE cash_position_stale_timers
			   SET policy_version = $3, threshold_seconds = $4::bigint, due_at = source_as_of + make_interval(secs => $4::bigint),
			       timer_version = timer_version + 1
			 WHERE tenant_id = $1 AND timer_id::text = $2`,
			d.tenantID, d.timerID, domain.CashPositionStalePolicyVersion, threshold); err != nil {
			return err
		}
		done = true
		return nil
	})
	return done, err
}

// fireStaleTimer returns FIRED, CANCELLED, or "" when the timer was left as it is (moved by someone else, or not yet
// stale at the database's clock).
func (s *PgStore) fireStaleTimer(ctx context.Context, d dueStaleTimer) (string, error) {
	outcome := ""
	err := s.withRLS(ctx, d.tenantID, func(tx pgx.Tx) error {
		t, ok, err := lockStaleTimer(ctx, tx, d)
		if err != nil || !ok {
			return err
		}
		var now time.Time
		if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
			return err
		}
		if t.DueAt.After(now) || t.PolicyVersion != domain.CashPositionStalePolicyVersion {
			return nil
		}
		var snap domain.CashPositionSnapshot
		if err := scanCashPosition(tx.QueryRow(ctx, `SELECT `+cashPositionColumns+` FROM cash_position_snapshots
			WHERE snapshot_id::text = $1 AND tenant_id = $2 FOR SHARE`, t.SnapshotID, d.tenantID), &snap); err != nil {
			return err
		}
		if snap.Status != domain.CashPositionPublished {
			if err := cancelStaleTimer(ctx, tx, d.tenantID, t.SnapshotID, domain.StaleTimerCancelNotPublished); err != nil {
				return err
			}
			outcome = domain.StaleTimerCancelled
			return nil
		}
		if !domain.CashPositionStale(false, snap.AccountBreakdown, now) {
			return nil
		}
		if _, err := tx.Exec(ctx, `
			UPDATE cash_position_stale_timers SET status = 'FIRED', fired_at = $3
			 WHERE tenant_id = $1 AND timer_id::text = $2 AND status = 'SCHEDULED' AND timer_version = $4`,
			d.tenantID, d.timerID, now, d.version); err != nil {
			return err
		}
		if err := s.enqueueCashPositionEvent(ctx, tx, "became-stale", "cash_position.became_stale", d.tenantID, snap.LegalEntityID,
			snap.SnapshotID, domain.StaleTimerActor, "stale-timer:"+t.TimerID, map[string]any{
				"snapshot_id":            snap.SnapshotID,
				"tenant_id":              snap.TenantID,
				"legal_entity_id":        snap.LegalEntityID,
				"reporting_currency":     snap.ReportingCurrency,
				"trigger":                "AGED",
				"timer_id":               t.TimerID,
				"source_bank_account_id": t.SourceBankAccountID,
				"source_as_of":           t.SourceAsOf.UTC().Format(time.RFC3339Nano),
				"due_at":                 t.DueAt.UTC().Format(time.RFC3339Nano),
				"policy_version":         t.PolicyVersion,
			}); err != nil {
			return err
		}
		outcome = domain.StaleTimerFired
		return nil
	})
	return outcome, err
}

// OldestOverdueStaleTimer is how long the most overdue scheduled timer has been due (0 when none is): the signal that
// the sweep has stopped, or that the clocks disagree, for SRE to alert on.
func (s *PgStore) OldestOverdueStaleTimer(ctx context.Context) (time.Duration, error) {
	var secs float64
	err := s.withStaleScan(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT COALESCE(EXTRACT(EPOCH FROM now() - min(due_at)), 0)::float8 FROM cash_position_stale_timers
			 WHERE status = 'SCHEDULED' AND due_at <= now()`).Scan(&secs)
	})
	if err != nil {
		return 0, err
	}
	return time.Duration(secs * float64(time.Second)), nil
}
