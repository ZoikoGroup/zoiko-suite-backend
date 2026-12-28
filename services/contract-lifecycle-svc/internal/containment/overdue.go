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

// DefaultScanPageSize is the number of switches one scan page reads. The sweeps page through ALL matching switches with keyset
// pagination, so it bounds the size of one read, never the number of switches announced in a run. The sweeps take it as their
// last argument (<= 0 means this default); tests pass a small value to force several pages.
const DefaultScanPageSize = 500

// sweepKind is one of the two switch tables a sweep scans: per-entity (tenant_id, switch_id) or tenant-wide.
type sweepKind struct {
	table, idCol string
	wide         bool
}

var sweepKinds = []sweepKind{
	{"legal_containment_switches", "switch_id", false},
	{"legal_tenant_containment", "tenant_switch_id", true},
}

// scanKey is the keyset cursor: the sort key (expires_at, tenant_id, id) of the last switch of a page. The primary key of both
// tables is (id, tenant_id), so the id alone is not unique across tenants; the tenant is part of the key so no switch is skipped.
type scanKey struct {
	expiresAt time.Time
	tenantID  string
	id        string
}

// after reports whether k sorts strictly after o (used only to prove the cursor advances).
func (k scanKey) after(o scanKey) bool {
	if !k.expiresAt.Equal(o.expiresAt) {
		return k.expiresAt.After(o.expiresAt)
	}
	if k.tenantID != o.tenantID {
		return k.tenantID > o.tenantID
	}
	return k.id > o.id
}

// scanPages pages through every ENGAGED switch of both kinds matching rangeSQL (a condition on expires_at using $1..$n of
// rangeArgs) in (expires_at, tenant_id, id) order, pageSize rows at a time, and calls announce for each. Each page is read in its
// own short SELECT-only transaction (which names itself with app.containment_overdue_scan, migration 000040) and each switch is
// announced in its own tenant transaction, so there is never one transaction over several pages. The loop ends when a page is
// shorter than pageSize; the cursor must strictly advance every page (checked, else an error), so it terminates. announce never
// changes a switch, so the keyset is stable while the run goes on.
func (s *Store) scanPages(ctx context.Context, pageSize int, rangeSQL string, rangeArgs []any, announce func(overdueRef) (bool, error)) (int, error) {
	if pageSize <= 0 {
		pageSize = DefaultScanPageSize
	}
	announced := 0
	for _, k := range sweepKinds {
		var cur *scanKey
		for {
			refs, last, err := s.scanPage(ctx, k, pageSize, rangeSQL, rangeArgs, cur)
			if err != nil {
				return announced, fmt.Errorf("scan %s: %w", k.table, err)
			}
			for _, r := range refs {
				ok, err := announce(r)
				if err != nil {
					return announced, fmt.Errorf("announce switch %s: %w", r.id, err)
				}
				if ok {
					announced++
				}
			}
			if len(refs) < pageSize {
				break
			}
			if cur != nil && !last.after(*cur) {
				return announced, fmt.Errorf("scan %s: keyset cursor did not advance", k.table)
			}
			cur = &last
		}
	}
	return announced, nil
}

func (s *Store) scanPage(ctx context.Context, k sweepKind, pageSize int, rangeSQL string, rangeArgs []any, cur *scanKey) ([]overdueRef, scanKey, error) {
	var last scanKey
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, last, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.containment_overdue_scan', 'true', true)"); err != nil {
		return nil, last, err
	}
	n := len(rangeArgs)
	args := append([]any{}, rangeArgs...)
	where := "status='ENGAGED' AND " + rangeSQL
	if cur != nil {
		where += fmt.Sprintf(" AND (expires_at, tenant_id, %s) > ($%d, $%d, $%d)", k.idCol, n+1, n+2, n+3)
		args = append(args, cur.expiresAt, cur.tenantID, cur.id)
	}
	args = append(args, pageSize)
	q := fmt.Sprintf("SELECT tenant_id, %s, expires_at FROM %s WHERE %s ORDER BY expires_at, tenant_id, %s LIMIT $%d", k.idCol, k.table, where, k.idCol, len(args))
	rows, err := tx.Query(ctx, q, args...)
	if err != nil {
		return nil, last, err
	}
	defer rows.Close()
	var out []overdueRef
	for rows.Next() {
		r := overdueRef{tenantWide: k.wide}
		var exp time.Time
		if err := rows.Scan(&r.tenantID, &r.id, &exp); err != nil {
			return nil, last, err
		}
		out = append(out, r)
		last = scanKey{expiresAt: exp, tenantID: r.tenantID, id: r.id}
	}
	if err := rows.Err(); err != nil {
		return nil, last, err
	}
	return out, last, nil
}

// SweepOverdueReviews announces ENGAGED switches (per-entity and tenant-wide) whose review deadline is before now, paging
// through all of them pageSize at a time (<= 0 means DefaultScanPageSize), and returns how many were newly announced. It never
// changes a switch.
func (s *Store) SweepOverdueReviews(ctx context.Context, now time.Time, pageSize int) (int, error) {
	ctx = events.WithSweepRun(ctx) // one system-originated correlation id for every event of this run (not per page)
	if s == nil || s.pool == nil {
		return 0, fmt.Errorf("containment store has no database")
	}
	n, err := s.scanPages(ctx, pageSize, "expires_at < $1", []any{now}, func(r overdueRef) (bool, error) {
		return s.announceOverdue(ctx, r, now)
	})
	if err != nil {
		return n, fmt.Errorf("overdue containment switches: %w", err)
	}
	return n, nil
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
