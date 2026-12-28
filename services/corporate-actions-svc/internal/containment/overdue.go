package containment

// Review-overdue signal (directive ZS-LEG-DEC-083 F6) for per-entity AND tenant-wide switches.
//
// A switch's expires_at is a REVIEW deadline, never a release (D13). When an ENGAGED switch passes it, this sweep emits one
// review-overdue event (and one audit row) so operators are alerted, and nothing else: it never writes to a switch, never
// changes its status or row_version, never restores or extends it. The switch keeps blocking until an evidenced restore.
//
// The event is deduplicated through the outbox (tenant, event type, dedupe key = the switch id), so every pass is idempotent
// and a switch is announced once. The cross-tenant scan is SELECT-only and names itself with app.containment_overdue_scan
// (migration 000023); each switch is then announced in a transaction scoped to its own tenant.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/corporate-actions-svc/internal/events"
	"zoiko.io/corporate-actions-svc/internal/outbox"
)

// Review-overdue event types (legacy names; mapped to canonical types in internal/events).
const (
	EventReviewOverdue       = "containment.switch.review_overdue"
	EventTenantReviewOverdue = "tenant_containment.review_overdue"
)

// ReviewSweepActor is the actor recorded on the audit row of an overdue announcement.
const ReviewSweepActor = "system:containment-review-sweep"

type overdueRef struct {
	tenantID, id string
	tenantWide   bool
}

// SweepOverdueReviews announces ENGAGED switches (per-entity and tenant-wide) whose review deadline is before now, at most
// limit per kind, and returns how many were newly announced. It never changes a switch.
func (s *Store) SweepOverdueReviews(ctx context.Context, now time.Time, limit int) (int, error) {
	if s == nil || s.pool == nil {
		return 0, fmt.Errorf("containment store has no database")
	}
	refs, err := s.scanOverdue(ctx, now, limit)
	if err != nil {
		return 0, fmt.Errorf("scan overdue containment switches: %w", err)
	}
	announced := 0
	runID := events.NewSystemRunID() // one id for every event of this run
	for _, r := range refs {
		ok, err := s.announceOverdue(ctx, r, now, runID)
		if err != nil {
			return announced, fmt.Errorf("announce overdue switch %s: %w", r.id, err)
		}
		if ok {
			announced++
		}
	}
	return announced, nil
}

func (s *Store) scanOverdue(ctx context.Context, now time.Time, limit int) ([]overdueRef, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.containment_overdue_scan', 'true', true)"); err != nil {
		return nil, err
	}
	var out []overdueRef
	for _, q := range []struct {
		sql  string
		wide bool
	}{
		{`SELECT tenant_id, switch_id FROM legal_containment_switches WHERE status='ENGAGED' AND expires_at < $1 ORDER BY expires_at LIMIT $2`, false},
		{`SELECT tenant_id, tenant_switch_id FROM legal_tenant_containment WHERE status='ENGAGED' AND expires_at < $1 ORDER BY expires_at LIMIT $2`, true},
	} {
		rows, err := tx.Query(ctx, q.sql, now, limit)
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

// announceOverdue re-reads the switch in its own tenant under a share lock (a concurrent restore wins) and, if it is still
// ENGAGED and past its deadline, writes the deduplicated event and the audit row. It issues no UPDATE.
func (s *Store) announceOverdue(ctx context.Context, r overdueRef, now time.Time, runID string) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", r.tenantID); err != nil {
		return false, err
	}
	a := Audit{ActorID: ReviewSweepActor, CorrelationID: runID}
	var inserted bool
	if r.tenantWide {
		sw, err := scanTenantSwitch(tx.QueryRow(ctx, `SELECT `+tenantColumns+` FROM legal_tenant_containment WHERE tenant_switch_id=$1 AND tenant_id=$2 FOR SHARE`, r.id, r.tenantID))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		if sw.Status != StatusEngaged || !sw.ExpiresAt.Before(now) {
			return false, nil
		}
		sw.OverdueReview = true
		if inserted, err = emitOverdue(ctx, tx, EventTenantReviewOverdue, "corporate_tenant_containment", sw.TenantSwitchID, sw.TenantID, "", switchRowVersion(sw.RowVersion), sw, a); err != nil {
			return false, err
		}
		if inserted {
			if err := s.tenantRecord(ctx, tx, sw, "REVIEW_OVERDUE", string(sw.Status), a, map[string]string{"expires_at": sw.ExpiresAt.UTC().Format(time.RFC3339), "blocking": "true"}); err != nil {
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
		if sw.Status != StatusEngaged || !sw.ExpiresAt.Before(now) {
			return false, nil
		}
		sw.OverdueReview = true
		if inserted, err = emitOverdue(ctx, tx, EventReviewOverdue, "share_filing_containment_switch", sw.SwitchID, sw.TenantID, sw.LegalEntityID, switchRowVersion(sw.RowVersion), sw, a); err != nil {
			return false, err
		}
		if inserted {
			if err := s.record(ctx, tx, sw, "REVIEW_OVERDUE", string(sw.Status), a, map[string]string{"expires_at": sw.ExpiresAt.UTC().Format(time.RFC3339), "blocking": "true"}); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return inserted, nil
}

// emitOverdue writes the review-overdue event with a dedupe key so it is announced once per switch.
func emitOverdue(ctx context.Context, tx pgx.Tx, eventType, aggregateType, switchID, tenantID, legalEntityID string, rowVersion *int64, payload any, a Audit) (bool, error) {
	return emitAlert(ctx, tx, eventType, aggregateType, switchID, tenantID, legalEntityID, "review-overdue:"+switchID, rowVersion, payload, a)
}

// emitAlert writes a deduplicated monitoring event (never a state change) for a switch.
func emitAlert(ctx context.Context, tx pgx.Tx, eventType, aggregateType, switchID, tenantID, legalEntityID, dedupeKey string, rowVersion *int64, payload any, a Audit) (bool, error) {
	id := uuid.NewString()
	return outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: aggregateType, AggregateID: switchID, EventType: eventType,
		TenantID: tenantID, LegalEntityID: legalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID, DedupeKey: dedupeKey,
		Payload: events.Canonical(events.NewEvent(id, events.PublishParams{
			EventType: eventType, TenantID: tenantID, LegalEntityID: legalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID, Payload: payload,
			LegalContext: legalEntityID != "", AggregateRowVersion: rowVersion,
		})),
	})
}
