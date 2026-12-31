package containment

// Review-overdue signal (directive ZS-LEG-DEC-083 F6) for per-entity AND tenant-wide switches.
//
// A switch's expires_at is a REVIEW deadline, never a release (D13). When an ENGAGED switch passes it, this sweep emits one
// review-overdue event (and one audit row) so operators are alerted, and nothing else: it never writes to a switch, never
// changes its status or row_version, never restores or extends it. The switch keeps blocking until an evidenced restore.
//
// The event is deduplicated through the outbox (tenant, event type, dedupe key = "review-overdue:<switch id>"), so every pass is
// idempotent and a switch is announced once. With CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL set (Q7) a switch that stays
// overdue is announced again once per elapsed interval: bucket = floor((now - expires_at) / interval), dedupe key
// "review-overdue:<switch id>:<bucket>" for bucket >= 1; bucket 0 keeps the key above. Repeats only alert: they never release,
// restore or change a switch, and a restored or cancelled switch is no longer scanned. The cross-tenant scan is SELECT-only and names itself with app.containment_overdue_scan
// (migration 000017); each switch is then announced in a transaction scoped to its own tenant.

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/obligation-tracking-svc/internal/events"
	"zoiko.io/obligation-tracking-svc/internal/outbox"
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

// SweepOverdueReviews announces ENGAGED switches (per-entity and tenant-wide) whose review deadline is before now and returns
// how many were newly announced. It pages through ALL matching switches with keyset pagination, pageSize rows at a time (the
// server passes DefaultSweepPageSize; a value <= 0 means that default). It never changes a switch.
func (s *Store) SweepOverdueReviews(ctx context.Context, now time.Time, pageSize int) (int, error) {
	if s == nil || s.pool == nil {
		return 0, fmt.Errorf("containment store has no database")
	}
	// one system-originated correlation id per run (not per page), shared by every event the run emits; never part of a dedupe key
	runID := events.NewRunCorrelationID()
	n, err := s.sweepPaged(ctx, pageSize, "expires_at < $1", []any{now}, func(r overdueRef) (bool, error) {
		return s.announceOverdue(ctx, r, now, runID)
	})
	if err != nil {
		return n, fmt.Errorf("sweep overdue containment switches: %w", err)
	}
	return n, nil
}

// DefaultSweepPageSize is the page size of the review-overdue and review-due-soon scans.
const DefaultSweepPageSize = 500

// sweepCursor is the keyset position after the last row of a page. The total order is (expires_at, tenant_id, id), which is
// unique (the primary key of both tables is (id, tenant_id); id alone is only unique per tenant), so the cursor strictly
// advances with every page.
type sweepCursor struct {
	set       bool
	expiresAt time.Time
	tenantID  string
	id        string
}

func (c sweepCursor) after(o sweepCursor) bool {
	if !c.expiresAt.Equal(o.expiresAt) {
		return c.expiresAt.After(o.expiresAt)
	}
	if c.tenantID != o.tenantID {
		return c.tenantID > o.tenantID
	}
	return c.id > o.id
}

// sweepScanSQL is the SELECT-only keyset page query. where uses $1..$nargs; the cursor takes the next four parameters
// (first-page flag, expires_at, tenant_id, id) and the page size the one after.
func sweepScanSQL(table, idCol, where string, nargs int) string {
	n := nargs + 1
	return fmt.Sprintf(`SELECT tenant_id, %[1]s, expires_at FROM %[2]s WHERE status='ENGAGED' AND %[3]s `+
		`AND ($%[4]d::boolean OR (expires_at, tenant_id, %[1]s) > ($%[5]d::timestamptz, $%[6]d::text, $%[7]d::text)) `+
		`ORDER BY expires_at, tenant_id, %[1]s LIMIT $%[8]d`, idCol, table, where, n, n+1, n+2, n+3, n+4)
}

// sweepPaged runs the per-entity pages to exhaustion and then the tenant-wide pages. Each page is read in its own short
// SELECT-only transaction, then each of its switches is announced in its own tenant-scoped transaction (announce), exactly as
// before; no transaction spans pages. A page shorter than pageSize ends a kind; a full page whose last key did not advance
// is an error, so the loop always terminates.
func (s *Store) sweepPaged(ctx context.Context, pageSize int, where string, args []any, announce func(overdueRef) (bool, error)) (int, error) {
	if pageSize <= 0 {
		pageSize = DefaultSweepPageSize
	}
	announced := 0
	for _, k := range []struct {
		table, idCol string
		wide         bool
	}{
		{"legal_containment_switches", "switch_id", false},
		{"legal_tenant_containment", "tenant_switch_id", true},
	} {
		sql := sweepScanSQL(k.table, k.idCol, where, len(args))
		var cur sweepCursor
		for {
			refs, last, err := s.scanPage(ctx, sql, args, cur, pageSize, k.wide)
			if err != nil {
				return announced, err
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
			if cur.set && !last.after(cur) {
				return announced, fmt.Errorf("sweep cursor did not advance past %s/%s", cur.tenantID, cur.id)
			}
			cur = last
		}
	}
	return announced, nil
}

func (s *Store) scanPage(ctx context.Context, sql string, args []any, cur sweepCursor, pageSize int, wide bool) ([]overdueRef, sweepCursor, error) {
	var last sweepCursor
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, last, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.containment_overdue_scan', 'true', true)"); err != nil {
		return nil, last, err
	}
	all := append(append([]any{}, args...), !cur.set, cur.expiresAt, cur.tenantID, cur.id, pageSize)
	rows, err := tx.Query(ctx, sql, all...)
	if err != nil {
		return nil, last, err
	}
	defer rows.Close()
	var out []overdueRef
	for rows.Next() {
		r := overdueRef{tenantWide: wide}
		var exp time.Time
		if err := rows.Scan(&r.tenantID, &r.id, &exp); err != nil {
			return nil, last, err
		}
		out = append(out, r)
		last = sweepCursor{set: true, expiresAt: exp, tenantID: r.tenantID, id: r.id}
	}
	if err := rows.Err(); err != nil {
		return nil, last, err
	}
	return out, last, nil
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
			if err == pgx.ErrNoRows {
				return false, nil
			}
			return false, err
		}
		if sw.Status != StatusEngaged || !sw.ExpiresAt.Before(now) {
			return false, nil
		}
		sw.OverdueReview = true
		bucket := s.overdueBucket(now, sw.ExpiresAt)
		if s.overdueRepeat > 0 {
			sw.OverdueRepeatCount = &bucket
		}
		if inserted, err = emitOverdue(ctx, tx, EventTenantReviewOverdue, "obligation_tenant_containment", sw.TenantSwitchID, sw.TenantID, "", sw.RowVersion, sw, a, overdueDedupeKey(sw.TenantSwitchID, bucket)); err != nil {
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
			if err == pgx.ErrNoRows {
				return false, nil
			}
			return false, err
		}
		if sw.Status != StatusEngaged || !sw.ExpiresAt.Before(now) {
			return false, nil
		}
		sw.OverdueReview = true
		bucket := s.overdueBucket(now, sw.ExpiresAt)
		if s.overdueRepeat > 0 {
			sw.OverdueRepeatCount = &bucket
		}
		if inserted, err = emitOverdue(ctx, tx, EventReviewOverdue, "dispute_containment_switch", sw.SwitchID, sw.TenantID, sw.LegalEntityID, sw.RowVersion, sw, a, overdueDedupeKey(sw.SwitchID, bucket)); err != nil {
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

// overdueBucket is the number of whole repeat intervals elapsed since the review deadline (0 when repeats are off, or inside the
// first interval).
func (s *Store) overdueBucket(now, expiresAt time.Time) int64 {
	if s.overdueRepeat <= 0 || !now.After(expiresAt) {
		return 0
	}
	return int64(now.Sub(expiresAt) / s.overdueRepeat)
}

// overdueDedupeKey is the outbox dedupe key of one review-overdue announcement. Bucket 0 keeps the legacy key
// "review-overdue:<switchId>" so a switch announced before repeats existed (or with them off) is not announced again for its
// first window; later buckets append ":<bucket>".
func overdueDedupeKey(switchID string, bucket int64) string {
	if bucket <= 0 {
		return "review-overdue:" + switchID
	}
	return fmt.Sprintf("review-overdue:%s:%d", switchID, bucket)
}

// emitOverdue writes the review-overdue event with the given dedupe key, so each (switch, bucket) is announced once.
func emitOverdue(ctx context.Context, tx pgx.Tx, eventType, aggregateType, switchID, tenantID, legalEntityID string, rowVersion int64, payload any, a Audit, dedupeKey string) (bool, error) {
	id := uuid.NewString()
	return outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: aggregateType, AggregateID: switchID, EventType: eventType,
		TenantID: tenantID, LegalEntityID: legalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID, DedupeKey: dedupeKey,
		Payload: events.Canonical(events.NewEvent(id, events.PublishParams{
			EventType: eventType, TenantID: tenantID, LegalEntityID: legalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID, AggregateRowVersion: rowVersionPtr(rowVersion), Payload: payload,
		})),
	})
}
