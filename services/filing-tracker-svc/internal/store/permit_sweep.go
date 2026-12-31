package store

import (
	"context"
	"fmt"
	"time"

	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/events"
	"zoiko.io/filing-tracker-svc/internal/middleware"
)

// PermitSweepActor is recorded as the actor of every notice the sweep writes.
const PermitSweepActor = "system:permit-date-sweep"

const (
	eventRenewalDue = "permit.renewal_due"
	eventExpired    = "permit.expired"
)

type dueNotice struct{ tenantID, permitID, kind string }

// SweepPermitDates emits up to limit notices and returns how many it wrote.
//
//   - permit.renewal_due: an ACTIVE permit with no renewal application lodged whose expiry date is within its
//     lead time: the legal entity's profile for the permit's jurisdiction, else the entity-wide profile, else
//     DefaultRenewalLeadDays (the notice says which). Once per expiry date.
//   - permit.expired: an ACTIVE or SUSPENDED permit whose expiry date has passed, with basis DATE_ONLY. Once per
//     expiry date. It is a calculation, not the authority's decision, and it does not change the permit's status;
//     recording the authority's own expiry (RecordPermitExpiry) is a separate, final event.
//
// A permit renewed to a later date is announced again for the new date.
func (s *PgStore) SweepPermitDates(ctx context.Context, now time.Time, limit int) (int, error) {
	today := now.UTC().Format("2006-01-02")
	ctx, _ = events.EnsureRunCorrelation(ctx) // one system-originated correlation id per run, shared by every notice
	var due []dueNotice
	if err := func() error {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin permit sweep scan: %w", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, "SELECT set_config('app.permit_sweep', 'true', true)"); err != nil {
			return fmt.Errorf("set permit sweep context: %w", err)
		}
		rows, err := tx.Query(ctx, `
			SELECT tenant_id, permit_id, kind FROM (
			  SELECT p.tenant_id, p.permit_id, p.expires_on, 'renewal_due' AS kind FROM permits p
			   CROSS JOIN LATERAL (SELECT COALESCE(
			       (SELECT lp.renewal_lead_days FROM permit_lead_profiles lp WHERE lp.tenant_id = p.tenant_id AND lp.legal_entity_id = p.legal_entity_id
			         AND lp.jurisdiction_id = p.jurisdiction_id ORDER BY lp.version DESC LIMIT 1),
			       (SELECT lp.renewal_lead_days FROM permit_lead_profiles lp WHERE lp.tenant_id = p.tenant_id AND lp.legal_entity_id = p.legal_entity_id
			         AND lp.jurisdiction_id = '*' ORDER BY lp.version DESC LIMIT 1),
			       $2::int) AS days) l
			   WHERE p.status = 'ACTIVE' AND p.renewal_applied_on IS NULL AND p.expires_on BETWEEN $1::date AND $1::date + l.days
			     AND NOT EXISTS (SELECT 1 FROM permit_events e WHERE e.tenant_id = p.tenant_id AND e.permit_id = p.permit_id
			           AND e.event_type = 'permit.renewal_due' AND e.detail->>'expires_on' = TO_CHAR(p.expires_on,'YYYY-MM-DD'))
			  UNION ALL
			  SELECT p.tenant_id, p.permit_id, p.expires_on, 'expired' FROM permits p
			   WHERE p.status IN ('ACTIVE','SUSPENDED') AND p.expires_on < $1::date
			     AND NOT EXISTS (SELECT 1 FROM permit_events e WHERE e.tenant_id = p.tenant_id AND e.permit_id = p.permit_id
			           AND e.event_type = 'permit.expired' AND e.detail->>'basis' = 'DATE_ONLY'
			           AND e.detail->>'expires_on' = TO_CHAR(p.expires_on,'YYYY-MM-DD'))
			) d ORDER BY expires_on LIMIT $3`, today, domain.DefaultRenewalLeadDays, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d dueNotice
			if err := rows.Scan(&d.tenantID, &d.permitID, &d.kind); err != nil {
				return err
			}
			due = append(due, d)
		}
		return rows.Err()
	}(); err != nil {
		return 0, fmt.Errorf("scan permits due a notice: %w", err)
	}

	written := 0
	for _, d := range due {
		ok, err := s.noticeOne(middleware.WithTenant(ctx, d.tenantID), d, today)
		if err != nil {
			return written, fmt.Errorf("notice for permit %s: %w", d.permitID, err)
		}
		if ok {
			written++
		}
	}
	return written, nil
}

// noticeOne writes one notice in its own tenant's transaction. It re-checks the permit under FOR UPDATE, so a renewal,
// a recorded expiry or a status change that landed after the scan wins, and returns false when nothing is due.
func (s *PgStore) noticeOne(ctx context.Context, d dueNotice, today string) (bool, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockPermit(ctx, tx, d.permitID, today)
	if err != nil {
		if err == domain.ErrPermitNotFound {
			return false, nil
		}
		return false, err
	}
	lead, leadSource, err := leadFor(ctx, tx, p.TenantID, p.LegalEntityID, p.JurisdictionID)
	if err != nil {
		return false, err
	}
	horizon := parseDay(today).AddDate(0, 0, lead).Format("2006-01-02")
	var event string
	switch {
	case d.kind == "renewal_due" && p.Status == domain.PermitActive && p.RenewalAppliedOn == "" && p.ExpiresOn >= today && p.ExpiresOn <= horizon:
		event = eventRenewalDue
	case d.kind == "expired" && (p.Status == domain.PermitActive || p.Status == domain.PermitSuspended) && p.ExpiresOn != "" && p.ExpiresOn < today:
		event = eventExpired
	default:
		return false, nil
	}
	var seen bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM permit_events WHERE permit_id = $1 AND tenant_id = $2 AND event_type = $3
		AND detail->>'expires_on' = $4 AND ($3 <> 'permit.expired' OR detail->>'basis' = 'DATE_ONLY'))`,
		p.PermitID, p.TenantID, event, p.ExpiresOn).Scan(&seen); err != nil {
		return false, err
	}
	if seen {
		return false, nil
	}
	// A permit in AUTHORITY_CONFLICT keeps its deadlines and alerts; the notice says the facts are contested.
	detail := map[string]interface{}{"expires_on": p.ExpiresOn, "authority_conflict": p.ConflictStatus == domain.ConflictAuthority}
	if event == eventRenewalDue {
		detail["days_to_expiry"] = *p.DaysToExpiry
		detail["lead_days"] = lead
		detail["lead_source"] = leadSource
	} else {
		detail["basis"] = "DATE_ONLY"
	}
	_, runID := events.EnsureRunCorrelation(ctx)
	if err := permitEmit(ctx, tx, p, event, EventMeta{ActorID: PermitSweepActor, CorrelationID: runID}, detail); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// now2 parses a YYYY-MM-DD day the sweep already formatted; it cannot fail on that input.
func parseDay(day string) time.Time {
	t, _ := time.Parse("2006-01-02", day)
	return t
}
