package containment

// Review-overdue signal (directive ZS-LEG-DEC-083 F6) for per-entity AND tenant-wide switches.
//
// A switch's expires_at is a REVIEW deadline, never a release (D13). When an ENGAGED switch passes it, this sweep emits one
// review-overdue event (and one audit row) so operators are alerted, and nothing else: it never writes to a switch, never
// changes its status or row_version, never restores or extends it. The switch keeps blocking until an evidenced restore.
//
// The event is deduplicated through the outbox (tenant, event type, dedupe key), so every pass is idempotent. By default the key
// is the switch id and a switch is announced once. With a repeat interval (Q7, WithOverdueRepeat) the key also carries the
// bucket (OverdueBucket), so a switch that stays overdue is re-announced once per elapsed interval, never on every tick. The cross-tenant scan is SELECT-only and names itself with app.containment_overdue_scan
// (migration 000017); each switch is then announced in a transaction scoped to its own tenant.

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/contract-lifecycle-svc/internal/events"
	"zoiko.io/contract-lifecycle-svc/internal/outbox"
)

// Review-overdue event types (legacy names; mapped to canonical types in internal/events).
const (
	EventReviewOverdue       = "containment.switch.review_overdue"
	EventTenantReviewOverdue = "tenant_containment.review_overdue"
)

// Bounds of CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL (Q7). There is no default: unset means announce once.
const (
	MinOverdueRepeatInterval = time.Hour
	MaxOverdueRepeatInterval = 30 * 24 * time.Hour
)

// WithOverdueRepeat sets the repeat interval of the review-overdue alert (Q7). Zero keeps the announce-once behaviour. A
// repeat only re-announces; it never releases, restores, extends or otherwise changes a switch.
func (s *Store) WithOverdueRepeat(d time.Duration) *Store {
	s.overdueRepeat = d
	return s
}

// OverdueBucket is the repeat count of an overdue switch: floor((now - expiresAt) / interval). Bucket 0 is the first interval
// after the deadline and keeps the legacy dedupe key, so a switch announced before repeats were enabled is not announced
// again for the same interval. A zero interval is always bucket 0 (announce once).
func OverdueBucket(now, expiresAt time.Time, interval time.Duration) int64 {
	if interval <= 0 || !now.After(expiresAt) {
		return 0
	}
	return int64(now.Sub(expiresAt) / interval)
}

// overdueDedupeKey is the outbox dedupe key of one announcement: the legacy key for bucket 0, a bucketed key after.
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
	ctx = events.WithSweepRun(ctx) // one system-originated correlation id for every event of this run
	if s == nil || s.pool == nil {
		return 0, fmt.Errorf("containment store has no database")
	}
	refs, err := s.scanOverdue(ctx, now, limit)
	if err != nil {
		return 0, fmt.Errorf("scan overdue containment switches: %w", err)
	}
	announced := 0
	for _, r := range refs {
		ok, err := s.announceOverdue(ctx, r, now)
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
func (s *Store) announceOverdue(ctx context.Context, r overdueRef, now time.Time) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", r.tenantID); err != nil {
		return false, err
	}
	a := Audit{ActorID: ReviewSweepActor, CorrelationID: events.SweepCorrelationFrom(ctx)}
	var inserted bool
	if r.tenantWide {
		sw, err := scanTenantSwitch(tx.QueryRow(ctx, `SELECT `+tenantColumns+` FROM legal_tenant_containment WHERE tenant_switch_id=$1 AND tenant_id=$2 FOR SHARE`, r.id, r.tenantID))
		if err != nil {
			if err == pgx.ErrNoRows {
				return false, nil
			}
			return false, err
		}
		if sw.Status != StatusEngaged || !sw.ExpiresAt.Before(now) {
			return false, nil
		}
		sw.OverdueReview = true
		bucket := OverdueBucket(now, sw.ExpiresAt, s.overdueRepeat)
		if inserted, err = s.emitOverdue(ctx, tx, EventTenantReviewOverdue, "contract_tenant_containment", sw.TenantSwitchID, sw.TenantID, "", sw, a, bucket); err != nil {
			return false, err
		}
		if inserted {
			if err := s.tenantRecord(ctx, tx, sw, "REVIEW_OVERDUE", string(sw.Status), a, s.overdueDetail(sw.ExpiresAt, bucket)); err != nil {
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
		if sw.Status != StatusEngaged || !sw.ExpiresAt.Before(now) {
			return false, nil
		}
		sw.OverdueReview = true
		bucket := OverdueBucket(now, sw.ExpiresAt, s.overdueRepeat)
		if inserted, err = s.emitOverdue(ctx, tx, EventReviewOverdue, "contract_containment_switch", sw.SwitchID, sw.TenantID, sw.LegalEntityID, sw, a, bucket); err != nil {
			return false, err
		}
		if inserted {
			if err := s.record(ctx, tx, sw, "REVIEW_OVERDUE", string(sw.Status), a, s.overdueDetail(sw.ExpiresAt, bucket)); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return inserted, nil
}

// overdueDetail is the audit detail of an announcement; the bucket is recorded only when repeats are configured.
func (s *Store) overdueDetail(expiresAt time.Time, bucket int64) map[string]string {
	d := map[string]string{"expires_at": expiresAt.UTC().Format(time.RFC3339), "blocking": "true"}
	if s.overdueRepeat > 0 {
		d["overdue_bucket"] = strconv.FormatInt(bucket, 10)
	}
	return d
}

// emitOverdue writes the review-overdue event with a dedupe key: once per switch, or once per bucket when repeats are on.
func (s *Store) emitOverdue(ctx context.Context, tx pgx.Tx, eventType, aggregateType, switchID, tenantID, legalEntityID string, payload any, a Audit, bucket int64) (bool, error) {
	body := payload
	if s.overdueRepeat > 0 {
		// The bucket (repeat count) is added to the switch's own fields; without repeats the payload is unchanged.
		raw, err := json.Marshal(payload)
		if err != nil {
			return false, err
		}
		m := map[string]any{}
		if err := json.Unmarshal(raw, &m); err != nil {
			return false, err
		}
		m["overdue_bucket"] = bucket
		body = m
	}
	id := uuid.NewString()
	return outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: aggregateType, AggregateID: switchID, EventType: eventType,
		TenantID: tenantID, LegalEntityID: legalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID, DedupeKey: overdueDedupeKey(switchID, bucket),
		Payload: events.Canonical(events.NewEvent(id, events.PublishParams{
			EventType: eventType, TenantID: tenantID, LegalEntityID: legalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID, Payload: body,
		})),
	})
}
