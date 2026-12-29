package store

// Tracker TR-05b3 (SPEC_DEVIATIONS B51; migration 000038): the posting resumer's queue. Rows are created and finished by
// the database's triggers as transfers settle and complete and returns are attempted; the resumer only finds due work,
// claims it under a lease, records how its attempt ended, and alerts overdue transfers. See domain/tr05b3_posting_resumer.go.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/treasury-svc/internal/domain"
)

const postingWorkColumns = `
	tenant_id, kind, subject_id::text, transfer_id::text, state, due_since, next_attempt_at, attempts,
	COALESCE(lease_owner, ''), lease_expires_at, claimed_at, nudged_at, last_attempt_at, last_outcome, last_detail,
	COALESCE(accountable_actor, ''), overdue_alerted_at`

func scanPostingWork(row pgx.Row, w *domain.PostingWork) error {
	return row.Scan(&w.TenantID, &w.Kind, &w.SubjectID, &w.TransferID, &w.State, &w.DueSince, &w.NextAttemptAt, &w.Attempts,
		&w.LeaseOwner, &w.LeaseExpiresAt, &w.ClaimedAt, &w.NudgedAt, &w.LastAttemptAt, &w.LastOutcome, &w.LastDetail,
		&w.AccountableActor, &w.OverdueAlertedAt)
}

// maxPostingWorkDetail bounds last_detail: an error text, kept for the operator, never a reason to fail the finish.
const maxPostingWorkDetail = 1000

// withPostingScan runs fn with app.treasury_posting_scan installed: the resumer's one cross-tenant read (SELECT only,
// migration 000038). Under FORCE RLS an unscoped reader would see nothing and report nothing wrong.
func (s *PgStore) withPostingScan(ctx context.Context, fn func(tx pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin posting work scan: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.treasury_posting_scan', 'true', true)"); err != nil {
		return fmt.Errorf("set posting work scan context: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PgStore) scanPostingWorkKeys(ctx context.Context, query string, args ...any) ([]domain.PostingWorkKey, error) {
	var out []domain.PostingWorkKey
	err := s.withPostingScan(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k domain.PostingWorkKey
			if err := rows.Scan(&k.TenantID, &k.Kind, &k.SubjectID); err != nil {
				return err
			}
			out = append(out, k)
		}
		return rows.Err()
	})
	return out, err
}

// DuePostingWork lists at most limit pieces of work due now and not leased, across tenants, most overdue first.
func (s *PgStore) DuePostingWork(ctx context.Context, limit int) ([]domain.PostingWorkKey, error) {
	keys, err := s.scanPostingWorkKeys(ctx, `
		SELECT tenant_id, kind, subject_id::text FROM treasury_posting_work
		 WHERE state = 'PENDING' AND next_attempt_at <= now() AND (lease_expires_at IS NULL OR lease_expires_at <= now())
		 ORDER BY next_attempt_at, tenant_id, kind, subject_id LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("scan due posting work: %w", err)
	}
	return keys, nil
}

// ClaimPostingWork leases k to owner for lease, in k's tenant, if it is still PENDING, due and not leased by anyone
// else (two instances racing for it: one wins). nil when it is not claimable. The lease token is owner plus a random
// suffix, so a finish fences on this claim, not on the instance.
func (s *PgStore) ClaimPostingWork(ctx context.Context, k domain.PostingWorkKey, owner string, lease time.Duration) (*domain.PostingWork, error) {
	var w domain.PostingWork
	err := s.withRLS(ctx, k.TenantID, func(tx pgx.Tx) error {
		return scanPostingWork(tx.QueryRow(ctx, `
			UPDATE treasury_posting_work
			   SET lease_owner = $4 || '/' || gen_random_uuid()::text, lease_expires_at = now() + make_interval(secs => $5),
			       claimed_at = now()
			 WHERE tenant_id = $1 AND kind = $2 AND subject_id::text = $3
			   AND state = 'PENDING' AND next_attempt_at <= now() AND (lease_expires_at IS NULL OR lease_expires_at <= now())
			RETURNING `+postingWorkColumns, k.TenantID, k.Kind, k.SubjectID, owner, lease.Seconds()), &w)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("claim posting work %s %s: %w", k.Kind, k.SubjectID, err)
	}
	return &w, nil
}

// FinishPostingWork records how w's attempt ended and releases its lease. It is fenced on the lease: false when the
// lease was lost meanwhile (expired and claimed by another instance), and then nothing is written. Work its subject
// finished meanwhile stays DONE; work a nudge (settlement, leg evidence, a person's attempt) made due during the attempt
// is due at once instead of after f.Delay; f.Wait parks a return until a person acts (never un-finishes anything).
func (s *PgStore) FinishPostingWork(ctx context.Context, w *domain.PostingWork, f domain.PostingWorkFinish) (bool, error) {
	done := false
	err := s.withRLS(ctx, w.TenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE treasury_posting_work
			   SET lease_owner = NULL, lease_expires_at = NULL, claimed_at = NULL,
			       attempts = attempts + 1, last_attempt_at = now(), last_outcome = $5, last_detail = $6,
			       state = CASE WHEN state = 'PENDING' AND $8::boolean AND kind = 'RETURN_CORRECTION' THEN 'WAITING' ELSE state END,
			       next_attempt_at = CASE WHEN nudged_at IS NOT NULL AND nudged_at > claimed_at THEN now()
			                              ELSE now() + make_interval(secs => $7) END
			 WHERE tenant_id = $1 AND kind = $2 AND subject_id::text = $3 AND lease_owner = $4`,
			w.TenantID, w.Kind, w.SubjectID, w.LeaseOwner, f.Outcome, truncateRunes(f.Detail, maxPostingWorkDetail),
			f.Delay.Seconds(), f.Wait)
		if err != nil {
			return err
		}
		done = tag.RowsAffected() == 1
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("finish posting work %s %s: %w", w.Kind, w.SubjectID, err)
	}
	return done, nil
}

// GetPostingWork returns a piece of work (operations and tests); nil when there is none.
func (s *PgStore) GetPostingWork(ctx context.Context, k domain.PostingWorkKey) (*domain.PostingWork, error) {
	var w domain.PostingWork
	err := s.withRLS(ctx, k.TenantID, func(tx pgx.Tx) error {
		return scanPostingWork(tx.QueryRow(ctx, `SELECT `+postingWorkColumns+` FROM treasury_posting_work
			WHERE tenant_id = $1 AND kind = $2 AND subject_id::text = $3`, k.TenantID, k.Kind, k.SubjectID), &w)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return &w, nil
}

// AlertOverduePostings alerts, once each, at most limit transfers outstanding for longer than after since they settled:
// in the transfer's tenant, the work row is locked and re-checked, marked alerted, and
// treasury-transfer.became-posting-overdue is enqueued in the same transaction (so a crash alerts it on a later pass, never
// twice). An error stops the pass with what it alerted so far.
func (s *PgStore) AlertOverduePostings(ctx context.Context, after time.Duration, limit int) ([]domain.OverduePosting, error) {
	keys, err := s.scanPostingWorkKeys(ctx, `
		SELECT tenant_id, kind, subject_id::text FROM treasury_posting_work
		 WHERE kind = 'TRANSFER_POSTING' AND state <> 'DONE' AND overdue_alerted_at IS NULL
		   AND due_since <= now() - make_interval(secs => $1)
		 ORDER BY due_since, tenant_id, subject_id LIMIT $2`, after.Seconds(), limit)
	if err != nil {
		return nil, fmt.Errorf("scan overdue postings: %w", err)
	}
	var out []domain.OverduePosting
	for _, k := range keys {
		o, err := s.alertOverduePosting(ctx, k, after)
		if err != nil {
			return out, fmt.Errorf("alert overdue posting %s: %w", k.SubjectID, err)
		}
		if o != nil {
			out = append(out, *o)
		}
	}
	return out, nil
}

func (s *PgStore) alertOverduePosting(ctx context.Context, k domain.PostingWorkKey, after time.Duration) (*domain.OverduePosting, error) {
	var out *domain.OverduePosting
	err := s.withRLS(ctx, k.TenantID, func(tx pgx.Tx) error {
		var w domain.PostingWork
		if err := scanPostingWork(tx.QueryRow(ctx, `SELECT `+postingWorkColumns+` FROM treasury_posting_work
			WHERE tenant_id = $1 AND kind = 'TRANSFER_POSTING' AND subject_id::text = $2
			  AND state <> 'DONE' AND overdue_alerted_at IS NULL AND due_since <= now() - make_interval(secs => $3)
			FOR UPDATE`, k.TenantID, k.SubjectID, after.Seconds()), &w); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil // finished or alerted meanwhile
			}
			return err
		}
		var t domain.TreasuryTransfer
		if err := scanTreasuryTransfer(tx.QueryRow(ctx, `SELECT `+treasuryTransferColumns+` FROM treasury_transfers
			WHERE transfer_id::text = $1 AND tenant_id = $2`, w.TransferID, k.TenantID), &t); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE treasury_posting_work SET overdue_alerted_at = now()
			WHERE tenant_id = $1 AND kind = 'TRANSFER_POSTING' AND subject_id::text = $2`, k.TenantID, k.SubjectID); err != nil {
			return err
		}
		data := map[string]any{
			"transfer_id":           t.TransferID,
			"tenant_id":             t.TenantID,
			"status":                t.Status,
			"settled_at":            t.SettledAt,
			"overdue_since":         w.DueSince.UTC().Format(time.RFC3339Nano),
			"overdue_after_seconds": int64(after / time.Second),
			"attempts":              w.Attempts,
		}
		if w.LastOutcome != "" {
			data["last_outcome"] = w.LastOutcome
		}
		if w.LastAttemptAt != nil {
			data["last_attempt_at"] = w.LastAttemptAt.UTC().Format(time.RFC3339Nano)
		}
		if err := s.enqueueTreasuryTransferEvent(ctx, tx, "became-posting-overdue", "treasury_transfer.became_posting_overdue", &t,
			domain.PostingResumerActor, data); err != nil {
			return err
		}
		out = &domain.OverduePosting{TenantID: k.TenantID, TransferID: t.TransferID, Status: t.Status, DueSince: w.DueSince,
			Attempts: w.Attempts, LastOutcome: w.LastOutcome, OverdueAfter: after}
		return nil
	})
	return out, err
}

// CountOverduePostings is how many transfers are outstanding for longer than after since they settled, alerted or not:
// the gauge SRE alerts on (it falls only when they are posted).
func (s *PgStore) CountOverduePostings(ctx context.Context, after time.Duration) (int, error) {
	var n int
	err := s.withPostingScan(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM treasury_posting_work
			WHERE kind = 'TRANSFER_POSTING' AND state <> 'DONE' AND due_since <= now() - make_interval(secs => $1)`,
			after.Seconds()).Scan(&n)
	})
	return n, err
}
