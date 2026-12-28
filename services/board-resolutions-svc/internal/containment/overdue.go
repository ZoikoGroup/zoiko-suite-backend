package containment

// Review-overdue signal (directive ZS-LEG-DEC-083 F6) for per-entity AND tenant-wide switches.
//
// A switch's expires_at is a REVIEW deadline, never a release (D13). When an ENGAGED switch passes it, this sweep emits one
// review-overdue event (and one audit row) so operators are alerted, and nothing else: it never writes to a switch, never
// changes its status or row_version, never restores or extends it. The switch keeps blocking until an evidenced restore.
//
// The event is deduplicated through the outbox (tenant, event type, dedupe key = the switch id), so every pass is idempotent
// and a switch is announced once.
//
// Optional repeat (Q7, CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL, default off = announce once): while a switch stays ENGAGED
// past its deadline the alert is repeated once per elapsed interval. bucket = floor((now - expires_at) / interval); bucket 0 keeps
// the legacy key "review-overdue:<id>" (so switches announced before the repeat existed are not announced again on upgrade),
// bucket >= 1 uses "review-overdue:<id>:<bucket>". A bucket missed while the service was down is not back-filled: only the
// current bucket is announced. Repeating never releases, restores, extends or otherwise changes a switch. The cross-tenant scan is SELECT-only and names itself with app.containment_overdue_scan
// (migration 000016); each switch is then announced in a transaction scoped to its own tenant.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/board-resolutions-svc/internal/events"
	"zoiko.io/board-resolutions-svc/internal/outbox"
)

// Review-overdue event types (legacy names; mapped to canonical types in internal/events).
const (
	EventReviewOverdue       = "containment.switch.review_overdue"
	EventTenantReviewOverdue = "tenant_containment.review_overdue"
)

// Bounds of the repeat interval (Q7). There is deliberately no default: unset means "announce once".
const (
	MinOverdueRepeatInterval = time.Hour
	MaxOverdueRepeatInterval = 30 * 24 * time.Hour
)

// ParseOverdueRepeatInterval parses CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL. Empty is 0 (announce once, the behaviour
// before Q7). A set value must be a Go duration from 1h to 30 days; anything else is an error (startup refuses), never a fallback.
func ParseOverdueRepeatInterval(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < MinOverdueRepeatInterval || d > MaxOverdueRepeatInterval {
		return 0, fmt.Errorf("CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL must be a Go duration from %s to %s (unset = announce once), got %q", MinOverdueRepeatInterval, MaxOverdueRepeatInterval, raw)
	}
	return d, nil
}

// WithOverdueRepeatInterval turns on the repeat (Q7). Zero is off. It returns s for chaining and must be called before use.
func (s *Store) WithOverdueRepeatInterval(d time.Duration) *Store {
	s.repeatEvery = d
	return s
}

// overdueBucket is the repeat count of an overdue switch at now: 0 while repeating is off or within the first interval.
func overdueBucket(expiresAt, now time.Time, every time.Duration) int64 {
	if every <= 0 || !expiresAt.Before(now) {
		return 0
	}
	return int64(now.Sub(expiresAt) / every)
}

// overdueDedupeKey is "review-overdue:<id>" for bucket 0 (the legacy key) and "review-overdue:<id>:<bucket>" after.
func overdueDedupeKey(switchID string, bucket int64) string {
	if bucket <= 0 {
		return "review-overdue:" + switchID
	}
	return fmt.Sprintf("review-overdue:%s:%d", switchID, bucket)
}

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
	// One id per RUN: every event this run emits shares it as correlation and causation id. The sweep is not a request and
	// has no actor, so the id is a fresh UUID and the system actor (ReviewSweepActor, "system:" prefix) marks the origin.
	runID := events.NewRunCorrelationID()
	announced := 0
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
	// The sweep is not a request, so the run names the correlation id: the A10 event context requires one (and a causation id).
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
		bucket := overdueBucket(sw.ExpiresAt, now, s.repeatEvery)
		if inserted, err = emitOverdue(ctx, tx, EventTenantReviewOverdue, sw.TenantSwitchID, sw.TenantID, "", sw.RowVersion, overduePayload(sw, bucket, s.repeatEvery), bucket, a); err != nil {
			return false, err
		}
		if inserted {
			if err := s.tenantRecord(ctx, tx, sw, "REVIEW_OVERDUE", string(sw.Status), a, overdueDetail(sw.ExpiresAt, bucket, s.repeatEvery)); err != nil {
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
		bucket := overdueBucket(sw.ExpiresAt, now, s.repeatEvery)
		if inserted, err = emitOverdue(ctx, tx, EventReviewOverdue, sw.SwitchID, sw.TenantID, sw.LegalEntityID, sw.RowVersion, overduePayload(sw, bucket, s.repeatEvery), bucket, a); err != nil {
			return false, err
		}
		if inserted {
			if err := s.record(ctx, tx, sw, "REVIEW_OVERDUE", string(sw.Status), a, overdueDetail(sw.ExpiresAt, bucket, s.repeatEvery)); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return inserted, nil
}

// emitOverdue writes the review-overdue event with a dedupe key so it is announced once per switch (and bucket, with Q7 on). It is built with the
// service's event helpers, so it carries the A10 legal context (the switch row version is the aggregate row version).
func emitOverdue(ctx context.Context, tx pgx.Tx, eventType, switchID, tenantID, legalEntityID string, rowVersion int64, payload any, bucket int64, a Audit) (bool, error) {
	id := uuid.NewString()
	body, err := json.Marshal(events.Canonical(events.NewEvent("evt-"+id, events.PublishParams{
		EventType: eventType, EntityID: switchID, TenantID: tenantID, LegalEntityID: legalEntityID,
		ActorID: a.ActorID, CorrelationID: a.CorrelationID, CausationID: a.CorrelationID, AggregateRowVersion: &rowVersion, Payload: payload,
	})))
	if err != nil {
		return false, fmt.Errorf("build %s event: %w", eventType, err)
	}
	return outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: events.AggregateType(eventType), AggregateID: switchID, EventType: eventType,
		TenantID: tenantID, LegalEntityID: legalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID, DedupeKey: overdueDedupeKey(switchID, bucket),
		Payload: json.RawMessage(body),
	})
}

// overduePayload is the event payload: the switch as before, plus (only when repeating is on) review_overdue_repeat, the
// bucket / repeat count (0 = the first announcement). With repeating off the payload is exactly the switch, as before Q7.
func overduePayload(sw any, bucket int64, every time.Duration) any {
	if every <= 0 {
		return sw
	}
	raw, err := json.Marshal(sw)
	if err != nil {
		return sw
	}
	m := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return sw
	}
	m["review_overdue_repeat"] = json.RawMessage(fmt.Sprint(bucket))
	return m
}

func overdueDetail(expiresAt time.Time, bucket int64, every time.Duration) map[string]string {
	d := map[string]string{"expires_at": expiresAt.UTC().Format(time.RFC3339), "blocking": "true"}
	if every > 0 {
		d["repeat"] = fmt.Sprint(bucket)
	}
	return d
}
