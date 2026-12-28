package containment

// Review-due-soon signal (directive ZS-LEG-DEC-083 F6), alongside the review-overdue sweep, for per-entity AND tenant-wide
// switches.
//
// When the review deadline (expires_at) of an ENGAGED switch falls inside the alert window, this sweep emits one
// review-due-soon event (and one audit row) so the review can be done before the deadline. It is a notification and nothing
// else: it never writes to a switch, never changes its status or row_version, never restores, extends or releases it.
//
// Idempotency: expires_at is never updated after a switch is proposed (a longer containment is a new proposal), so a switch has
// exactly one deadline and therefore one window. The event is deduplicated through the outbox (tenant, event type, dedupe key =
// the switch id), so a switch is announced once however often the sweep runs. A switch that later passes its deadline is
// additionally announced by the overdue sweep, which is a different event type.
//
// A "restore failed" alert is NOT built: the state machine (PROPOSED, ENGAGED, RESTORED, CANCELLED) has no failed or rejected
// restore outcome. A restore that does not meet its requirements is refused with an error and records nothing, so there is
// no persisted outcome to alert on.

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/obligation-tracking-svc/internal/events"
	"zoiko.io/obligation-tracking-svc/internal/outbox"
)

// Review-due-soon event types (legacy names; mapped to canonical types in internal/events).
const (
	EventReviewDueSoon       = "containment.switch.review_due_soon"
	EventTenantReviewDueSoon = "tenant_containment.review_due_soon"
)

// SweepDueSoonReviews announces ENGAGED switches (per-entity and tenant-wide) whose review deadline is not yet past but falls
// within window of now, at most limit per kind, and returns how many were newly announced. It never changes a switch. A window
// of zero or less announces nothing.
func (s *Store) SweepDueSoonReviews(ctx context.Context, now time.Time, window time.Duration, limit int) (int, error) {
	if s == nil || s.pool == nil {
		return 0, fmt.Errorf("containment store has no database")
	}
	if window <= 0 {
		return 0, nil
	}
	refs, err := s.scanDueSoon(ctx, now, now.Add(window), limit)
	if err != nil {
		return 0, fmt.Errorf("scan containment switches due for review: %w", err)
	}
	// one system-originated correlation id per run, shared by every event the run emits; never part of a dedupe key
	runID := events.NewRunCorrelationID()
	announced := 0
	for _, r := range refs {
		ok, err := s.announceDueSoon(ctx, r, now, window, runID)
		if err != nil {
			return announced, fmt.Errorf("announce due-soon switch %s: %w", r.id, err)
		}
		if ok {
			announced++
		}
	}
	return announced, nil
}

func (s *Store) scanDueSoon(ctx context.Context, now, until time.Time, limit int) ([]overdueRef, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// the same SELECT-only cross-tenant scan marker as the overdue sweep (migration 000017)
	if _, err := tx.Exec(ctx, "SELECT set_config('app.containment_overdue_scan', 'true', true)"); err != nil {
		return nil, err
	}
	var out []overdueRef
	for _, q := range []struct {
		sql  string
		wide bool
	}{
		{`SELECT tenant_id, switch_id FROM legal_containment_switches WHERE status='ENGAGED' AND expires_at >= $1 AND expires_at < $2 ORDER BY expires_at LIMIT $3`, false},
		{`SELECT tenant_id, tenant_switch_id FROM legal_tenant_containment WHERE status='ENGAGED' AND expires_at >= $1 AND expires_at < $2 ORDER BY expires_at LIMIT $3`, true},
	} {
		rows, err := tx.Query(ctx, q.sql, now, until, limit)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			r := overdueRef{tenantWide: q.wide}
			if err := rows.Scan(&r.tenantID, &r.id); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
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
	inWindow := func(st Status, exp time.Time) bool {
		return st == StatusEngaged && !exp.Before(now) && exp.Before(now.Add(window))
	}
	detail := func(exp time.Time) map[string]string {
		return map[string]string{"expires_at": exp.UTC().Format(time.RFC3339), "window": window.String(), "blocking": "true"}
	}
	var inserted bool
	if r.tenantWide {
		sw, err := scanTenantSwitch(tx.QueryRow(ctx, `SELECT `+tenantColumns+` FROM legal_tenant_containment WHERE tenant_switch_id=$1 AND tenant_id=$2 FOR SHARE`, r.id, r.tenantID))
		if err != nil {
			if err == pgx.ErrNoRows {
				return false, nil
			}
			return false, err
		}
		if !inWindow(sw.Status, sw.ExpiresAt) {
			return false, nil
		}
		sw.ReviewDueSoon = true
		if inserted, err = emitAlert(ctx, tx, EventTenantReviewDueSoon, "review-due-soon:", "obligation_tenant_containment", sw.TenantSwitchID, sw.TenantID, "", sw.RowVersion, sw, a); err != nil {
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
			if err == pgx.ErrNoRows {
				return false, nil
			}
			return false, err
		}
		if !inWindow(sw.Status, sw.ExpiresAt) {
			return false, nil
		}
		sw.ReviewDueSoon = true
		if inserted, err = emitAlert(ctx, tx, EventReviewDueSoon, "review-due-soon:", "dispute_containment_switch", sw.SwitchID, sw.TenantID, sw.LegalEntityID, sw.RowVersion, sw, a); err != nil {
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

// emitAlert writes an alert event with a dedupe key so it is announced once per switch.
func emitAlert(ctx context.Context, tx pgx.Tx, eventType, dedupePrefix, aggregateType, switchID, tenantID, legalEntityID string, rowVersion int64, payload any, a Audit) (bool, error) {
	id := uuid.NewString()
	return outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: aggregateType, AggregateID: switchID, EventType: eventType,
		TenantID: tenantID, LegalEntityID: legalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID, DedupeKey: dedupePrefix + switchID,
		Payload: events.Canonical(events.NewEvent(id, events.PublishParams{
			EventType: eventType, TenantID: tenantID, LegalEntityID: legalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
			AggregateRowVersion: rowVersionPtr(rowVersion), Payload: payload,
		})),
	})
}
