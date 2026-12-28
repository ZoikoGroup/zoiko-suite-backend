package containment

// Review-due-soon alert (directive ZS-LEG-DEC-083 F6) for per-entity AND tenant-wide switches, beside the review-overdue sweep.
//
// A switch's expires_at is a REVIEW deadline, never a release (D13). When an ENGAGED switch's deadline falls inside the
// configured window (now <= expires_at < now+window) this sweep emits one review-due-soon event and one audit row, and nothing
// else: it never writes to a switch, never changes its status or row_version, never restores or extends it.
//
// A switch is announced once: the audit row REVIEW_DUE_SOON is inserted first, guarded by a partial unique index (migration
// 000022), and the event is written only when that insert was new, in the same transaction. A switch already past its
// deadline when first seen is not announced here: the review-overdue alert covers it.
//
// There is deliberately no "restore failed" alert: the restore flow has no failed or rejected outcome to announce (a refused
// restore is a synchronous 4xx and leaves the switch ENGAGED and unchanged), and no state is invented for one.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/filing-tracker-svc/internal/events"
)

// Review-due-soon event types (legacy names; mapped to canonical types in internal/events).
const (
	EventReviewDueSoon       = "containment.switch.review_due_soon"
	EventTenantReviewDueSoon = "tenant_containment.review_due_soon"
)

// SweepDueSoonReviews announces ENGAGED switches (per-entity and tenant-wide) whose review deadline is within window of now
// and not yet past, at most limit per kind, and returns how many were newly announced. It never changes a switch.
func (s *Store) SweepDueSoonReviews(ctx context.Context, now time.Time, window time.Duration, limit int) (int, error) {
	if s == nil || s.pool == nil {
		return 0, errors.New("containment store has no database")
	}
	if window <= 0 {
		return 0, errors.New("review-due-soon window must be positive")
	}
	ctx, _ = events.EnsureRunCorrelation(ctx) // one system-originated correlation id per run, shared by every event
	refs, err := s.scanDueSoon(ctx, now, window, limit)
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

// scanDueSoon lists engaged switches inside the window that have not been announced yet, across tenants (SELECT only, through
// the scan policies of migration 000021).
func (s *Store) scanDueSoon(ctx context.Context, now time.Time, window time.Duration, limit int) ([]overdueRef, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.containment_overdue_scan', 'true', true)"); err != nil {
		return nil, err
	}
	until := now.Add(window)
	var out []overdueRef
	for _, q := range []struct {
		sql  string
		wide bool
	}{
		{`SELECT tenant_id, switch_id FROM legal_containment_switches WHERE status='ENGAGED' AND expires_at >= $1 AND expires_at < $2 AND NOT EXISTS (SELECT 1 FROM legal_containment_audit a WHERE a.tenant_id = legal_containment_switches.tenant_id AND a.switch_id = legal_containment_switches.switch_id AND a.action = 'REVIEW_DUE_SOON') ORDER BY expires_at, switch_id LIMIT $3`, false},
		{`SELECT tenant_id, tenant_switch_id FROM legal_tenant_containment WHERE status='ENGAGED' AND expires_at >= $1 AND expires_at < $2 AND NOT EXISTS (SELECT 1 FROM legal_tenant_containment_audit a WHERE a.tenant_id = legal_tenant_containment.tenant_id AND a.tenant_switch_id = legal_tenant_containment.tenant_switch_id AND a.action = 'REVIEW_DUE_SOON') ORDER BY expires_at, tenant_switch_id LIMIT $3`, true},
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
// ENGAGED and inside the window and not yet announced, writes the audit row and the event. It issues no UPDATE.
func (s *Store) announceDueSoon(ctx context.Context, r overdueRef, now time.Time, window time.Duration) (bool, error) {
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
	inWindow := func(exp time.Time) bool { return !exp.Before(now) && exp.Before(now.Add(window)) }
	var inserted bool
	if r.tenantWide {
		sw, err := scanTenantSwitch(tx.QueryRow(ctx, `SELECT `+tenantColumns+` FROM legal_tenant_containment WHERE tenant_switch_id=$1 AND tenant_id=$2 FOR SHARE`, r.id, r.tenantID))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		if sw.Status != StatusEngaged || !inWindow(sw.ExpiresAt) {
			return false, nil
		}
		tag, err := tx.Exec(ctx, `INSERT INTO legal_tenant_containment_audit (tenant_switch_id, tenant_id, incident_ref, action, actor_id, correlation_id, from_status, to_status, row_version, detail)
			VALUES ($1,$2,$3,'REVIEW_DUE_SOON',$4,$8,$5,$5,$6,$7) ON CONFLICT (tenant_id, tenant_switch_id) WHERE action = 'REVIEW_DUE_SOON' DO NOTHING`,
			sw.TenantSwitchID, sw.TenantID, sw.IncidentRef, a.ActorID, string(sw.Status), sw.RowVersion,
			map[string]string{"expires_at": sw.ExpiresAt.UTC().Format(time.RFC3339), "window": window.String(), "blocking": "true"}, a.CorrelationID)
		if err != nil {
			return false, err
		}
		if inserted = tag.RowsAffected() == 1; inserted {
			if err := emitTenant(ctx, tx, EventTenantReviewDueSoon, sw, a); err != nil {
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
		if sw.Status != StatusEngaged || !inWindow(sw.ExpiresAt) {
			return false, nil
		}
		tag, err := tx.Exec(ctx, `INSERT INTO legal_containment_audit (switch_id, tenant_id, action, actor_id, correlation_id, from_status, to_status, row_version, detail)
			VALUES ($1,$2,'REVIEW_DUE_SOON',$3,$7,$4,$4,$5,$6) ON CONFLICT (tenant_id, switch_id) WHERE action = 'REVIEW_DUE_SOON' DO NOTHING`,
			sw.SwitchID, sw.TenantID, a.ActorID, string(sw.Status), sw.RowVersion,
			map[string]string{"expires_at": sw.ExpiresAt.UTC().Format(time.RFC3339), "window": window.String(), "blocking": "true"}, a.CorrelationID)
		if err != nil {
			return false, err
		}
		if inserted = tag.RowsAffected() == 1; inserted {
			if err := emit(ctx, tx, EventReviewDueSoon, sw, a); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return inserted, nil
}
