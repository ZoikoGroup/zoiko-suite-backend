package containment

// Review-due-soon signal (directive ZS-LEG-DEC-083 F6), the early companion of the review-overdue sweep.
//
// When an ENGAGED switch (per-entity or tenant-wide) is within the configured window of its review deadline, ONE
// review-due-soon event (and one audit row) is announced so operators can review in time. It is an alert and nothing
// else: it never writes to a switch, never changes its status or row_version, and never restores, releases or extends
// it. Idempotent per switch per deadline through the outbox dedupe key (tenant, event type, "review-due-soon:<switch id>:<deadline>"),
// so a sweep tick never repeats it. A switch already past its deadline is the overdue sweep's, not this one's.
//
// "Restore failed" is deliberately NOT built: the state machine has no failed or rejected restore outcome (a restore either
// commits and the switch is RESTORED, or the call is refused and nothing is stored), so there is nothing real to alert on.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/corporate-actions-svc/internal/events"
)

// Review-due-soon event types (legacy names; mapped to canonical types in internal/events).
const (
	EventReviewDueSoon       = "containment.switch.review_due_soon"
	EventTenantReviewDueSoon = "tenant_containment.review_due_soon"
)

// SweepDueSoonReviews announces ENGAGED switches whose review deadline is not yet past but falls within window of now, and
// returns how many were newly announced. pageSize (<= 0 means DefaultScanPageSize) is the keyset page size: every matching
// switch is visited, page after page. A window <= 0 announces nothing. It never changes a switch.
func (s *Store) SweepDueSoonReviews(ctx context.Context, now time.Time, window time.Duration, pageSize int) (int, error) {
	if s == nil || s.pool == nil {
		return 0, fmt.Errorf("containment store has no database")
	}
	if window <= 0 {
		return 0, nil
	}
	runID := events.NewSystemRunID() // one id for every event of this run (not per page)
	// Same SELECT-only scan policy as the overdue sweep (migration 000023): read-only, no tenant context.
	n, err := s.sweepPaged(ctx, pageSize, "expires_at >= $1 AND expires_at < $2", []any{now, now.Add(window)}, func(r overdueRef) (bool, error) {
		return s.announceDueSoon(ctx, r, now, window, runID)
	})
	if err != nil {
		return n, fmt.Errorf("sweep due-soon containment switches: %w", err)
	}
	return n, nil
}

// announceDueSoon re-reads the switch in its own tenant under a share lock (a concurrent restore wins) and, if it is still
// ENGAGED and inside the window, writes the deduplicated event and the audit row. It issues no UPDATE.
func (s *Store) announceDueSoon(ctx context.Context, r overdueRef, now time.Time, window time.Duration, runID string) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", r.tenantID); err != nil {
		return false, err
	}
	a := Audit{ActorID: ReviewSweepActor, CorrelationID: runID}
	detail := func(expires time.Time) map[string]string {
		return map[string]string{"expires_at": expires.UTC().Format(time.RFC3339), "window": window.String(), "blocking": "true"}
	}
	inWindow := func(st Status, expires time.Time) bool {
		return st == StatusEngaged && !expires.Before(now) && expires.Before(now.Add(window))
	}
	var inserted bool
	if r.tenantWide {
		sw, err := scanTenantSwitch(tx.QueryRow(ctx, `SELECT `+tenantColumns+` FROM legal_tenant_containment WHERE tenant_switch_id=$1 AND tenant_id=$2 FOR SHARE`, r.id, r.tenantID))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		if !inWindow(sw.Status, sw.ExpiresAt) {
			return false, nil
		}
		key := "review-due-soon:" + sw.TenantSwitchID + ":" + sw.ExpiresAt.UTC().Format(time.RFC3339Nano)
		if inserted, err = emitAlert(ctx, tx, EventTenantReviewDueSoon, "corporate_tenant_containment", sw.TenantSwitchID, sw.TenantID, "", key, switchRowVersion(sw.RowVersion), sw, a); err != nil {
			return false, err
		}
		if inserted {
			if err := s.tenantRecord(ctx, tx, sw, "REVIEW_DUE_SOON", string(sw.Status), a, detail(sw.ExpiresAt)); err != nil {
				return false, err
			}
		}
	} else {
		sw, err := scanSwitch(tx.QueryRow(ctx, `SELECT `+switchColumns+` FROM legal_containment_switches WHERE switch_id=$1 AND tenant_id=$2 FOR SHARE`, r.id, r.tenantID))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		if !inWindow(sw.Status, sw.ExpiresAt) {
			return false, nil
		}
		key := "review-due-soon:" + sw.SwitchID + ":" + sw.ExpiresAt.UTC().Format(time.RFC3339Nano)
		if inserted, err = emitAlert(ctx, tx, EventReviewDueSoon, "share_filing_containment_switch", sw.SwitchID, sw.TenantID, sw.LegalEntityID, key, switchRowVersion(sw.RowVersion), sw, a); err != nil {
			return false, err
		}
		if inserted {
			if err := s.record(ctx, tx, sw, "REVIEW_DUE_SOON", string(sw.Status), a, detail(sw.ExpiresAt)); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return inserted, nil
}
