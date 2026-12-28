package containment

// Review-due-soon alert (directive ZS-LEG-DEC-083 F6), the early warning that precedes the review-overdue alert, for
// per-entity AND tenant-wide switches.
//
// An ENGAGED switch whose review deadline (expires_at) falls inside the configured window, and has not yet passed, is
// announced once with a review-due-soon event and one audit row. Like the overdue sweep it is an alert and nothing else:
// it never writes to a switch, never changes its status or row_version, and never restores, releases or extends it.
//
// Idempotency: the event is deduplicated through the outbox (tenant, event type, dedupe key = the switch id). A switch's
// deadline is fixed for its life (it is extended only by proposing a new switch), so one switch has one due-soon alert, however
// many sweep ticks it stays inside the window. Changing the window later does not re-announce a switch already announced.
//
// There is deliberately NO restore-failed alert: neither state machine has a failed or rejected restore outcome (statuses
// are PROPOSED, ENGAGED, RESTORED, CANCELLED, and a restore without evidence is refused with a 400 before anything is
// written), so there is nothing real to hang it on and none is invented.

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/contract-lifecycle-svc/internal/events"
	"zoiko.io/contract-lifecycle-svc/internal/outbox"
)

// Review-due-soon event types (legacy names; mapped to canonical types in internal/events).
const (
	EventReviewDueSoon       = "containment.switch.review_due_soon"
	EventTenantReviewDueSoon = "tenant_containment.review_due_soon"
)

// SweepReviewDueSoon announces ENGAGED switches (per-entity and tenant-wide) whose review deadline is not yet past at now but
// falls before now+window, at most limit per kind, and returns how many were newly announced. It never changes a switch.
func (s *Store) SweepReviewDueSoon(ctx context.Context, now time.Time, window time.Duration, limit int) (int, error) {
	ctx = events.WithSweepRun(ctx) // one system-originated correlation id for every event of this run
	if s == nil || s.pool == nil {
		return 0, fmt.Errorf("containment store has no database")
	}
	if window <= 0 {
		return 0, fmt.Errorf("review-due-soon window must be positive")
	}
	refs, err := s.scanDueSoon(ctx, now, now.Add(window), limit)
	if err != nil {
		return 0, fmt.Errorf("scan containment switches due for review: %w", err)
	}
	announced := 0
	for _, r := range refs {
		ok, err := s.announceDueSoon(ctx, r, now, window)
		if err != nil {
			return announced, fmt.Errorf("announce due-soon switch %s: %w", r.id, err)
		}
		if ok {
			announced++
		}
	}
	return announced, nil
}

func (s *Store) scanDueSoon(ctx context.Context, now, horizon time.Time, limit int) ([]overdueRef, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The same SELECT-only cross-tenant scan policy as the overdue sweep (migration 000040); it grants no write.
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
		rows, err := tx.Query(ctx, q.sql, now, horizon, limit)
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
func (s *Store) announceDueSoon(ctx context.Context, r overdueRef, now time.Time, window time.Duration) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", r.tenantID); err != nil {
		return false, err
	}
	a := Audit{ActorID: ReviewSweepActor, CorrelationID: events.SweepCorrelationFrom(ctx)}
	detail := func(expires time.Time) map[string]string {
		return map[string]string{"expires_at": expires.UTC().Format(time.RFC3339), "window": window.String(), "blocking": "true"}
	}
	inWindow := func(expires time.Time) bool { return !expires.Before(now) && expires.Before(now.Add(window)) }
	var inserted bool
	if r.tenantWide {
		sw, err := scanTenantSwitch(tx.QueryRow(ctx, `SELECT `+tenantColumns+` FROM legal_tenant_containment WHERE tenant_switch_id=$1 AND tenant_id=$2 FOR SHARE`, r.id, r.tenantID))
		if err != nil {
			if err == pgx.ErrNoRows {
				return false, nil
			}
			return false, err
		}
		if sw.Status != StatusEngaged || !inWindow(sw.ExpiresAt) {
			return false, nil
		}
		// A tenant-wide switch has no legal entity: none is invented.
		if inserted, err = emitDueSoon(ctx, tx, EventTenantReviewDueSoon, "contract_tenant_containment", sw.TenantSwitchID, sw.TenantID, "", sw, window, a); err != nil {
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
		if sw.Status != StatusEngaged || !inWindow(sw.ExpiresAt) {
			return false, nil
		}
		if inserted, err = emitDueSoon(ctx, tx, EventReviewDueSoon, "contract_containment_switch", sw.SwitchID, sw.TenantID, sw.LegalEntityID, sw, window, a); err != nil {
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

// emitDueSoon writes the review-due-soon event with a dedupe key so it is announced once per switch. The payload carries the
// switch as it is (still ENGAGED, still blocking) and the window that triggered the alert.
func emitDueSoon(ctx context.Context, tx pgx.Tx, eventType, aggregateType, switchID, tenantID, legalEntityID string, sw any, window time.Duration, a Audit) (bool, error) {
	id := uuid.NewString()
	return outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: aggregateType, AggregateID: switchID, EventType: eventType,
		TenantID: tenantID, LegalEntityID: legalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID, DedupeKey: "review-due-soon:" + switchID,
		Payload: events.Canonical(events.NewEvent(id, events.PublishParams{
			EventType: eventType, TenantID: tenantID, LegalEntityID: legalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
			Payload: map[string]any{"switch": sw, "review_due_within": window.String(), "blocking": true},
		})),
	})
}
