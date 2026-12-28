package containment

// Review-overdue signal (directive ZS-LEG-DEC-083 F6) for per-entity AND tenant-wide switches.
//
// A switch's expires_at is a REVIEW deadline, never a release (D13). When an ENGAGED switch passes it, this sweep emits one
// review-overdue event (and one audit row) so operators are alerted, and nothing else: it never writes to a switch, never
// changes its status or row_version, never restores or extends it. The switch keeps blocking until an evidenced restore.
//
// A switch is announced once: the audit row REVIEW_OVERDUE is inserted first, guarded by a partial unique index (migration
// 000021), and the event is written to the outbox only when that insert was new, in the same transaction. Every pass is
// therefore idempotent. The cross-tenant scan is SELECT-only and names itself with app.containment_overdue_scan (000021);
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
		{`SELECT tenant_id, switch_id FROM legal_containment_switches WHERE status='ENGAGED' AND expires_at < $1 AND NOT EXISTS (SELECT 1 FROM legal_containment_audit a WHERE a.tenant_id = legal_containment_switches.tenant_id AND a.switch_id = legal_containment_switches.switch_id AND a.action = 'REVIEW_OVERDUE') ORDER BY expires_at, switch_id LIMIT $2`, false},
		{`SELECT tenant_id, tenant_switch_id FROM legal_tenant_containment WHERE status='ENGAGED' AND expires_at < $1 AND NOT EXISTS (SELECT 1 FROM legal_tenant_containment_audit a WHERE a.tenant_id = legal_tenant_containment.tenant_id AND a.tenant_switch_id = legal_tenant_containment.tenant_switch_id AND a.action = 'REVIEW_OVERDUE') ORDER BY expires_at, tenant_switch_id LIMIT $2`, true},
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
		tag, err := tx.Exec(ctx, `INSERT INTO legal_tenant_containment_audit (tenant_switch_id, tenant_id, incident_ref, action, actor_id, correlation_id, from_status, to_status, row_version, detail)
			VALUES ($1,$2,$3,'REVIEW_OVERDUE',$4,$8,$5,$5,$6,$7) ON CONFLICT (tenant_id, tenant_switch_id) WHERE action = 'REVIEW_OVERDUE' DO NOTHING`,
			sw.TenantSwitchID, sw.TenantID, sw.IncidentRef, a.ActorID, string(sw.Status), sw.RowVersion,
			map[string]string{"expires_at": sw.ExpiresAt.UTC().Format(time.RFC3339), "blocking": "true"}, a.CorrelationID)
		if err != nil {
			return false, err
		}
		if inserted = tag.RowsAffected() == 1; inserted {
			if err := emitTenant(ctx, tx, EventTenantReviewOverdue, sw, a); err != nil {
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
		tag, err := tx.Exec(ctx, `INSERT INTO legal_containment_audit (switch_id, tenant_id, action, actor_id, correlation_id, from_status, to_status, row_version, detail)
			VALUES ($1,$2,'REVIEW_OVERDUE',$3,$7,$4,$4,$5,$6) ON CONFLICT (tenant_id, switch_id) WHERE action = 'REVIEW_OVERDUE' DO NOTHING`,
			sw.SwitchID, sw.TenantID, a.ActorID, string(sw.Status), sw.RowVersion,
			map[string]string{"expires_at": sw.ExpiresAt.UTC().Format(time.RFC3339), "blocking": "true"}, a.CorrelationID)
		if err != nil {
			return false, err
		}
		if inserted = tag.RowsAffected() == 1; inserted {
			if err := emit(ctx, tx, EventReviewOverdue, sw, a); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return inserted, nil
}
