package store

import (
	"context"
	"fmt"
	"time"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/events"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

// IPSweepActor is recorded as the actor of every notice the IP date sweep writes.
const IPSweepActor = "system:ip-date-sweep"

const (
	eventIPRenewalDue = "ip.renewal_due"
	eventIPExpired    = "ip.expired"
)

type ipDueNotice struct{ tenantID, assetID, kind string }

// SweepIPDates emits up to limit notices and returns how many it wrote.
//
//   - ip.renewal_due: a REGISTERED asset whose expiry date is within its lead time: the legal entity's profile for
//     the asset's jurisdiction, else the entity-wide profile, else DefaultIPRenewalLeadDays (the notice says which).
//     Once per expiry date.
//   - ip.expired: a REGISTERED asset whose expiry date has passed, with basis DATE_ONLY. Once per expiry date. It is
//     a calculation, not the office's decision, and does not change the asset's status; recording the office's own
//     expiry (RecordIPExpiry) is a separate, final event.
//
// An asset renewed to a later date is announced again for the new date.
func (s *PgStore) SweepIPDates(ctx context.Context, now time.Time, limit int) (int, error) {
	ctx = events.WithSweepRun(ctx) // one system-originated correlation id for every event of this run
	today := now.UTC().Format("2006-01-02")
	var due []ipDueNotice
	if err := func() error {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin ip sweep scan: %w", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, "SELECT set_config('app.ip_sweep', 'true', true)"); err != nil {
			return fmt.Errorf("set ip sweep context: %w", err)
		}
		rows, err := tx.Query(ctx, `
			SELECT tenant_id, asset_id, kind FROM (
			  SELECT a.tenant_id, a.asset_id, a.expires_on, 'renewal_due' AS kind FROM ip_assets a
			   CROSS JOIN LATERAL (SELECT COALESCE(
			       (SELECT lp.renewal_lead_days FROM ip_lead_profiles lp WHERE lp.tenant_id = a.tenant_id AND lp.legal_entity_id = a.legal_entity_id
			         AND lp.jurisdiction_id = a.jurisdiction ORDER BY lp.version DESC LIMIT 1),
			       (SELECT lp.renewal_lead_days FROM ip_lead_profiles lp WHERE lp.tenant_id = a.tenant_id AND lp.legal_entity_id = a.legal_entity_id
			         AND lp.jurisdiction_id = '*' ORDER BY lp.version DESC LIMIT 1),
			       $2::int) AS days) l
			   WHERE a.status = 'REGISTERED' AND a.expires_on BETWEEN $1::date AND $1::date + l.days
			     AND NOT EXISTS (SELECT 1 FROM ip_events e WHERE e.tenant_id = a.tenant_id AND e.asset_id = a.asset_id
			           AND e.event_type = 'ip.renewal_due' AND e.detail->>'expires_on' = TO_CHAR(a.expires_on,'YYYY-MM-DD'))
			  UNION ALL
			  SELECT a.tenant_id, a.asset_id, a.expires_on, 'expired' FROM ip_assets a
			   WHERE a.status = 'REGISTERED' AND a.expires_on < $1::date
			     AND NOT EXISTS (SELECT 1 FROM ip_events e WHERE e.tenant_id = a.tenant_id AND e.asset_id = a.asset_id
			           AND e.event_type = 'ip.expired' AND e.detail->>'basis' = 'DATE_ONLY'
			           AND e.detail->>'expires_on' = TO_CHAR(a.expires_on,'YYYY-MM-DD'))
			) d ORDER BY expires_on LIMIT $3`, today, domain.DefaultIPRenewalLeadDays, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d ipDueNotice
			if err := rows.Scan(&d.tenantID, &d.assetID, &d.kind); err != nil {
				return err
			}
			due = append(due, d)
		}
		return rows.Err()
	}(); err != nil {
		return 0, fmt.Errorf("scan ip assets due a notice: %w", err)
	}

	written := 0
	for _, d := range due {
		ok, err := s.ipNoticeOne(middleware.WithTenant(ctx, d.tenantID), d, today)
		if err != nil {
			return written, fmt.Errorf("notice for ip asset %s: %w", d.assetID, err)
		}
		if ok {
			written++
		}
	}
	return written, nil
}

// ipNoticeOne writes one notice in its own tenant's transaction, re-checking the asset under FOR UPDATE so a renewal,
// a recorded expiry or an assignment that landed after the scan wins. It returns false when nothing is due.
func (s *PgStore) ipNoticeOne(ctx context.Context, d ipDueNotice, today string) (bool, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockIPAsset(ctx, tx, d.assetID, today)
	if err != nil {
		if err == domain.ErrIPAssetNotFound {
			return false, nil
		}
		return false, err
	}
	lead, leadSource, err := ipLeadFor(ctx, tx, a.TenantID, a.LegalEntityID, a.Jurisdiction)
	if err != nil {
		return false, err
	}
	day, _ := time.Parse("2006-01-02", today)
	horizon := day.AddDate(0, 0, lead).Format("2006-01-02")
	var event string
	switch {
	case d.kind == "renewal_due" && a.Status == domain.IPRegistered && a.ExpiresOn >= today && a.ExpiresOn <= horizon:
		event = eventIPRenewalDue
	case d.kind == "expired" && a.Status == domain.IPRegistered && a.ExpiresOn != "" && a.ExpiresOn < today:
		event = eventIPExpired
	default:
		return false, nil
	}
	var seen bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ip_events WHERE asset_id = $1 AND tenant_id = $2 AND event_type = $3
		AND detail->>'expires_on' = $4 AND ($3 <> 'ip.expired' OR detail->>'basis' = 'DATE_ONLY'))`,
		a.AssetID, a.TenantID, event, a.ExpiresOn).Scan(&seen); err != nil {
		return false, err
	}
	if seen {
		return false, nil
	}
	detail := map[string]interface{}{"expires_on": a.ExpiresOn}
	if event == eventIPRenewalDue {
		detail["days_to_expiry"] = *a.DaysToExpiry
		detail["lead_days"] = lead
		detail["lead_source"] = leadSource
	} else {
		detail["basis"] = "DATE_ONLY"
	}
	if err := ipEmit(ctx, tx, a, event, Audit{ActorID: IPSweepActor, CorrelationID: events.SweepCorrelationFrom(ctx)}, detail); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}
