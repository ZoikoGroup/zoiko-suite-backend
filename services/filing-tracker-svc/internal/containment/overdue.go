package containment

// Review-overdue signal (directive ZS-LEG-DEC-083 F6) for per-entity AND tenant-wide switches.
//
// A switch's expires_at is a REVIEW deadline, never a release (D13). When an ENGAGED switch passes it, this sweep emits one
// review-overdue event (and one audit row) so operators are alerted, and nothing else: it never writes to a switch, never
// changes its status or row_version, never restores or extends it. The switch keeps blocking until an evidenced restore.
//
// A switch is announced once: the audit row REVIEW_OVERDUE is inserted first, guarded by a partial unique index (migration
// 000021, widened by 000023), and the event is written to the outbox only when that insert was new, in the same transaction.
// Every pass is therefore idempotent.
//
// Repeat (Q7). By default the announcement is made once per switch, exactly as above. When a repeat interval is configured
// (CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL) a switch that is still ENGAGED and past its deadline is announced again once
// per elapsed bucket, bucket = floor((now - expires_at) / interval). The dedupe key is (switch, bucket): bucket 0 is the
// legacy key (a REVIEW_OVERDUE audit row that carries no bucket), so a switch announced before the upgrade is not announced
// again while it is still in bucket 0; bucket n >= 1 is a row whose detail carries "bucket": n. Only the CURRENT bucket is
// announced (a pause of the sweep never causes a burst of catch-up alerts). A repeat never writes to a switch either. The cross-tenant scan is SELECT-only and names itself with app.containment_overdue_scan (000021);
// each switch is then announced in a transaction scoped to its own tenant.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/filing-tracker-svc/internal/events"
)

// Review-overdue event types (legacy names; mapped to canonical types in internal/events).
const (
	EventReviewOverdue       = "containment.switch.review_overdue"
	EventTenantReviewOverdue = "tenant_containment.review_overdue"
)

// ReviewSweepActor is the actor recorded on the audit row and the event of an overdue announcement.
const ReviewSweepActor = "system:containment-review-sweep"

// overdueSwitch / overdueTenantSwitch wrap the switch with the repeat count (the bucket) for the event payload. The count
// is only present when a repeat interval is configured, so the default payload is unchanged.
type overdueSwitch struct {
	*Switch
	OverdueRepeat *int `json:"overdue_repeat,omitempty"`
}

type overdueTenantSwitch struct {
	*TenantSwitch
	OverdueRepeat *int `json:"overdue_repeat,omitempty"`
}

// OverdueBucket is the repeat bucket of a switch: floor((now - expiresAt) / every). Zero when every <= 0 (no repeat) or the
// switch is not past its deadline.
func OverdueBucket(now, expiresAt time.Time, every time.Duration) int {
	if every <= 0 {
		return 0
	}
	d := now.Sub(expiresAt)
	if d < 0 {
		return 0
	}
	return int(d / every)
}

type overdueRef struct {
	tenantID, id string
	tenantWide   bool
}

// SweepOverdueReviews announces ENGAGED switches (per-entity and tenant-wide) whose review deadline is before now, at most
// limit per kind, and returns how many were newly announced. It never changes a switch.
func (s *Store) SweepOverdueReviews(ctx context.Context, now time.Time, limit int) (int, error) {
	if s == nil || s.pool == nil {
		return 0, errors.New("containment store has no database")
	}
	ctx, _ = events.EnsureRunCorrelation(ctx) // one system-originated correlation id per run, shared by every event
	now = now.Truncate(time.Microsecond)      // the database's precision, so the scan and the announcement agree on a bucket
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

// scanOverdue lists engaged switches past their deadline that have not been announced yet, across tenants (SELECT only).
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
	// Switches already announced are skipped here (their REVIEW_OVERDUE audit row exists), so a backlog of announced switches
	// can never starve a new one out of the bounded scan. The announcement re-checks through the unique index.
	for _, q := range []struct {
		sql  string
		wide bool
	}{
		{`SELECT tenant_id, switch_id FROM legal_containment_switches WHERE status='ENGAGED' AND expires_at < $1 AND NOT EXISTS (SELECT 1 FROM legal_containment_audit a WHERE a.tenant_id = legal_containment_switches.tenant_id AND a.switch_id = legal_containment_switches.switch_id AND a.action = 'REVIEW_OVERDUE'` + `%s` + `) ORDER BY expires_at, switch_id LIMIT $2`, false},
		{`SELECT tenant_id, tenant_switch_id FROM legal_tenant_containment WHERE status='ENGAGED' AND expires_at < $1 AND NOT EXISTS (SELECT 1 FROM legal_tenant_containment_audit a WHERE a.tenant_id = legal_tenant_containment.tenant_id AND a.tenant_switch_id = legal_tenant_containment.tenant_switch_id AND a.action = 'REVIEW_OVERDUE'` + `%s` + `) ORDER BY expires_at, tenant_switch_id LIMIT $2`, true},
	} {
		sqlText, args := q.sql, []any{now, limit}
		if s.overdueRepeat > 0 {
			// Only a row of the CURRENT bucket counts as already announced (a legacy row has no bucket: bucket 0).
			table := "legal_containment_switches"
			if q.wide {
				table = "legal_tenant_containment"
			}
			sqlText = fmt.Sprintf(q.sql, ` AND COALESCE((a.detail->>'bucket')::int, 0) = floor(extract(epoch FROM ($1::timestamptz - `+table+`.expires_at)) / $3::numeric)::int`)
			args = append(args, s.overdueRepeat.Seconds())
		} else {
			sqlText = fmt.Sprintf(q.sql, "")
		}
		rows, err := tx.Query(ctx, sqlText, args...)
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
// ENGAGED and past its deadline and not yet announced, writes the audit row and the event. It issues no UPDATE.
func (s *Store) announceOverdue(ctx context.Context, r overdueRef, now time.Time) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", r.tenantID); err != nil {
		return false, err
	}
	_, runID := events.EnsureRunCorrelation(ctx)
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
		bucket := OverdueBucket(now, sw.ExpiresAt, s.overdueRepeat)
		tag, err := tx.Exec(ctx, `INSERT INTO legal_tenant_containment_audit (tenant_switch_id, tenant_id, incident_ref, action, actor_id, correlation_id, from_status, to_status, row_version, detail)
			VALUES ($1,$2,$3,'REVIEW_OVERDUE',$4,$8,$5,$5,$6,$7) ON CONFLICT (tenant_id, tenant_switch_id, (COALESCE((detail->>'bucket')::int, 0))) WHERE action = 'REVIEW_OVERDUE' DO NOTHING`,
			sw.TenantSwitchID, sw.TenantID, sw.IncidentRef, a.ActorID, string(sw.Status), sw.RowVersion,
			overdueDetail(sw.ExpiresAt, bucket), a.CorrelationID)
		if err != nil {
			return false, err
		}
		if inserted = tag.RowsAffected() == 1; inserted {
			var payload interface{} = sw
			if s.overdueRepeat > 0 {
				payload = overdueTenantSwitch{TenantSwitch: sw, OverdueRepeat: &bucket}
			}
			if err := emitTenantPayload(ctx, tx, EventTenantReviewOverdue, sw, a, payload); err != nil {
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
		bucket := OverdueBucket(now, sw.ExpiresAt, s.overdueRepeat)
		tag, err := tx.Exec(ctx, `INSERT INTO legal_containment_audit (switch_id, tenant_id, action, actor_id, correlation_id, from_status, to_status, row_version, detail)
			VALUES ($1,$2,'REVIEW_OVERDUE',$3,$7,$4,$4,$5,$6) ON CONFLICT (tenant_id, switch_id, (COALESCE((detail->>'bucket')::int, 0))) WHERE action = 'REVIEW_OVERDUE' DO NOTHING`,
			sw.SwitchID, sw.TenantID, a.ActorID, string(sw.Status), sw.RowVersion,
			overdueDetail(sw.ExpiresAt, bucket), a.CorrelationID)
		if err != nil {
			return false, err
		}
		if inserted = tag.RowsAffected() == 1; inserted {
			var payload interface{} = sw
			if s.overdueRepeat > 0 {
				payload = overdueSwitch{Switch: sw, OverdueRepeat: &bucket}
			}
			if err := emitPayload(ctx, tx, EventReviewOverdue, sw, a, payload); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return inserted, nil
}

// overdueDetail is the audit detail of an announcement. Bucket 0 is exactly the legacy detail (no bucket key), which is what
// keeps a switch announced before the upgrade from being announced again in bucket 0.
func overdueDetail(expiresAt time.Time, bucket int) map[string]any {
	d := map[string]any{"expires_at": expiresAt.UTC().Format(time.RFC3339), "blocking": "true"}
	if bucket >= 1 {
		d["bucket"] = bucket
	}
	return d
}

// WithOverdueRepeatInterval enables the repeat of the review-overdue alert (Q7) at the given interval; zero (the default)
// announces each switch once. It returns the store for chaining.
func (s *Store) WithOverdueRepeatInterval(every time.Duration) *Store {
	s.overdueRepeat = every
	return s
}
