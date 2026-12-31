package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/events"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

// IPReviewSweepActor is recorded as the actor of every review flag the IP review sweep writes.
const IPReviewSweepActor = "system:ip-review-sweep"

const (
	eventIPTerritoryReview   = "ip.territory_review_flagged"
	eventIPEncumbranceReview = "ip.encumbrance_review_flagged"
)

type ipReviewFlag struct {
	tenantID, assetID, eventType, reason, reviewKey, subjectKind, subjectID string
	detail                                                                  map[string]interface{}
}

// ipReviewCandidates is every flag the register data calls for that has not been written yet. $1 is today, $2 the
// default renewal lead (days), $3 limits the query to one asset (” = all), $4 is the row limit. The scan (across
// tenants, under app.ip_sweep) and the re-check under the asset lock (one tenant, one asset) are this same query, so
// they cannot disagree about what is due.
const ipReviewCandidates = `
SELECT tenant_id, asset_id, event_type, reason, review_key, subject_kind, subject_id, detail FROM (
  -- a territory the office lapsed or refused
  SELECT a.tenant_id, a.asset_id, 'ip.territory_review_flagged' AS event_type, 'TERRITORY_' || t.status AS reason,
         'TERRITORY_' || t.status || ':' || t.territory_id AS review_key, 'TERRITORY' AS subject_kind, t.territory_id AS subject_id,
         jsonb_build_object('territory', t.territory, 'territory_status', t.status, 'status_on', COALESCE(TO_CHAR(t.status_on,'YYYY-MM-DD'),'')) AS detail,
         a.created_at AS ord
    FROM ip_assets a JOIN ip_asset_territories t ON t.tenant_id = a.tenant_id AND t.asset_id = a.asset_id
   WHERE a.status IN ('PENDING','REGISTERED') AND t.status IN ('LAPSED','REFUSED') AND ($3 = '' OR a.asset_id = $3)
  UNION ALL
  -- a registered right with no territory on record at all
  SELECT a.tenant_id, a.asset_id, 'ip.territory_review_flagged', 'TERRITORY_NOT_RECORDED', 'TERRITORY_NOT_RECORDED', 'ASSET', a.asset_id,
         jsonb_build_object('jurisdiction', a.jurisdiction), a.created_at
    FROM ip_assets a
   WHERE a.status = 'REGISTERED' AND ($3 = '' OR a.asset_id = $3)
     AND NOT EXISTS (SELECT 1 FROM ip_asset_territories t WHERE t.tenant_id = a.tenant_id AND t.asset_id = a.asset_id)
  UNION ALL
  -- territories are on record but none is granted: a coverage gap. Announced again when the set of territories changes.
  SELECT a.tenant_id, a.asset_id, 'ip.territory_review_flagged', 'NO_GRANTED_COVERAGE', 'NO_GRANTED_COVERAGE:' || f.fp, 'ASSET', a.asset_id,
         jsonb_build_object('territories', f.n), a.created_at
    FROM ip_assets a
   CROSS JOIN LATERAL (SELECT count(*) AS n, md5(string_agg(t.territory_id || ':' || t.status, ',' ORDER BY t.territory_id)) AS fp
                         FROM ip_asset_territories t WHERE t.tenant_id = a.tenant_id AND t.asset_id = a.asset_id) f
   WHERE a.status = 'REGISTERED' AND f.n > 0 AND ($3 = '' OR a.asset_id = $3)
     AND NOT EXISTS (SELECT 1 FROM ip_asset_territories t WHERE t.tenant_id = a.tenant_id AND t.asset_id = a.asset_id AND t.status = 'GRANTED')
  UNION ALL
  -- a live licence for a territory the asset's own territory list does not show as granted
  SELECT a.tenant_id, a.asset_id, 'ip.territory_review_flagged', 'LICENCE_TERRITORY_NOT_GRANTED', 'LICENCE_TERRITORY_NOT_GRANTED:' || l.licence_id, 'LICENCE', l.licence_id,
         jsonb_build_object('territory', l.territory, 'direction', l.direction), a.created_at
    FROM ip_assets a JOIN ip_licences l ON l.tenant_id = a.tenant_id AND l.asset_id = a.asset_id
   WHERE a.status = 'REGISTERED' AND ($3 = '' OR a.asset_id = $3)
     AND l.terminated_on IS NULL AND (l.ends_on IS NULL OR l.ends_on >= $1::date) AND l.territory ~ '^[A-Z]{2}$'
     AND EXISTS (SELECT 1 FROM ip_asset_territories t WHERE t.tenant_id = a.tenant_id AND t.asset_id = a.asset_id)
     AND NOT EXISTS (SELECT 1 FROM ip_asset_territories t WHERE t.tenant_id = a.tenant_id AND t.asset_id = a.asset_id
                       AND t.territory = l.territory AND t.status = 'GRANTED')
  UNION ALL
  -- an active encumbrance on a right that has ended (by the office, or by its expiry date)
  SELECT a.tenant_id, a.asset_id, 'ip.encumbrance_review_flagged', 'ENCUMBRANCE_ON_ENDED_ASSET', 'ENCUMBRANCE_ON_ENDED_ASSET:' || e.encumbrance_id, 'ENCUMBRANCE', e.encumbrance_id,
         jsonb_build_object('kind', e.kind, 'holder_name', e.holder_name, 'asset_status', a.status), a.created_at
    FROM ip_assets a JOIN ip_encumbrances e ON e.tenant_id = a.tenant_id AND e.asset_id = a.asset_id
   WHERE e.status = 'ACTIVE' AND ($3 = '' OR a.asset_id = $3)
     AND (a.status IN ('EXPIRED','CANCELLED','ABANDONED','ASSIGNED_OUT') OR (a.status = 'REGISTERED' AND a.expires_on < $1::date))
  UNION ALL
  -- an active encumbrance on a right that is inside its renewal window
  SELECT a.tenant_id, a.asset_id, 'ip.encumbrance_review_flagged', 'ENCUMBRANCE_RENEWAL_WINDOW',
         'ENCUMBRANCE_RENEWAL_WINDOW:' || e.encumbrance_id || ':' || TO_CHAR(a.expires_on,'YYYY-MM-DD'), 'ENCUMBRANCE', e.encumbrance_id,
         jsonb_build_object('kind', e.kind, 'holder_name', e.holder_name, 'expires_on', TO_CHAR(a.expires_on,'YYYY-MM-DD'), 'lead_days', l.days), a.created_at
    FROM ip_assets a JOIN ip_encumbrances e ON e.tenant_id = a.tenant_id AND e.asset_id = a.asset_id
   CROSS JOIN LATERAL (SELECT COALESCE(
       (SELECT lp.renewal_lead_days FROM ip_lead_profiles lp WHERE lp.tenant_id = a.tenant_id AND lp.legal_entity_id = a.legal_entity_id
         AND lp.jurisdiction_id = a.jurisdiction ORDER BY lp.version DESC LIMIT 1),
       (SELECT lp.renewal_lead_days FROM ip_lead_profiles lp WHERE lp.tenant_id = a.tenant_id AND lp.legal_entity_id = a.legal_entity_id
         AND lp.jurisdiction_id = '*' ORDER BY lp.version DESC LIMIT 1),
       $2::int) AS days) l
   WHERE e.status = 'ACTIVE' AND a.status = 'REGISTERED' AND ($3 = '' OR a.asset_id = $3)
     AND a.expires_on BETWEEN $1::date AND $1::date + l.days
  UNION ALL
  -- an active encumbrance on a live right, on each anniversary of its grant
  SELECT a.tenant_id, a.asset_id, 'ip.encumbrance_review_flagged', 'ENCUMBRANCE_PERIODIC_REVIEW',
         'ENCUMBRANCE_PERIODIC_REVIEW:' || e.encumbrance_id || ':' || y.n, 'ENCUMBRANCE', e.encumbrance_id,
         jsonb_build_object('kind', e.kind, 'holder_name', e.holder_name, 'granted_on', TO_CHAR(e.granted_on,'YYYY-MM-DD'), 'years_active', y.n), a.created_at
    FROM ip_assets a JOIN ip_encumbrances e ON e.tenant_id = a.tenant_id AND e.asset_id = a.asset_id
   CROSS JOIN LATERAL (SELECT (EXTRACT(YEAR FROM age($1::date, e.granted_on)))::int AS n) y
   WHERE e.status = 'ACTIVE' AND ($3 = '' OR a.asset_id = $3) AND y.n >= 1
     AND NOT EXISTS (SELECT 1 FROM ip_review_schedules rs WHERE rs.tenant_id = a.tenant_id AND rs.asset_id = a.asset_id AND rs.cadence_basis = 'POLICY') -- Q15: a tenant policy replaces the fixed annual default
     AND (a.status IN ('UNREGISTERED','PENDING') OR (a.status = 'REGISTERED' AND (a.expires_on IS NULL OR a.expires_on >= $1::date)))
  UNION ALL
  -- a licence past its end date that nobody closed on the register
  SELECT a.tenant_id, a.asset_id, 'ip.encumbrance_review_flagged', 'LICENCE_PAST_END_DATE', 'LICENCE_PAST_END_DATE:' || l.licence_id, 'LICENCE', l.licence_id,
         jsonb_build_object('direction', l.direction, 'territory', l.territory, 'ends_on', TO_CHAR(l.ends_on,'YYYY-MM-DD')), a.created_at
    FROM ip_assets a JOIN ip_licences l ON l.tenant_id = a.tenant_id AND l.asset_id = a.asset_id
   WHERE l.terminated_on IS NULL AND l.ends_on < $1::date AND ($3 = '' OR a.asset_id = $3)
  UNION ALL
  -- a live licence on a right that has ended
  SELECT a.tenant_id, a.asset_id, 'ip.encumbrance_review_flagged', 'LICENCE_ON_ENDED_ASSET', 'LICENCE_ON_ENDED_ASSET:' || l.licence_id, 'LICENCE', l.licence_id,
         jsonb_build_object('direction', l.direction, 'territory', l.territory, 'asset_status', a.status), a.created_at
    FROM ip_assets a JOIN ip_licences l ON l.tenant_id = a.tenant_id AND l.asset_id = a.asset_id
   WHERE l.terminated_on IS NULL AND (l.ends_on IS NULL OR l.ends_on >= $1::date) AND ($3 = '' OR a.asset_id = $3)
     AND (a.status IN ('EXPIRED','CANCELLED','ABANDONED','ASSIGNED_OUT') OR (a.status = 'REGISTERED' AND a.expires_on < $1::date))
  UNION ALL
  -- Q15: an internal review (cadence from an approved policy, or the labelled internal default) has come due. One
  -- reminder per review cycle. It is a reminder of a separate kind, never a renewal, licensing or office deadline.
  SELECT a.tenant_id, a.asset_id, 'ip.review_due', 'REVIEW_DUE', 'REVIEW_DUE:' || s.review_cycle, 'ASSET', a.asset_id,
         jsonb_build_object('kind', 'INTERNAL_REVIEW_REMINDER', 'internal_only', true, 'statutory', false,
                            'next_review_on', TO_CHAR(s.next_review_on,'YYYY-MM-DD'), 'review_cycle', s.review_cycle,
                            'cadence_basis', s.cadence_basis, 'policy_id', s.policy_id, 'policy_version', s.policy_version,
                            'cadence_unit', s.cadence_unit, 'cadence_value', s.cadence_value), a.created_at
    FROM ip_assets a JOIN ip_review_schedules s ON s.tenant_id = a.tenant_id AND s.asset_id = a.asset_id
   WHERE s.next_review_on <= $1::date AND ($3 = '' OR a.asset_id = $3) AND a.status IN ('UNREGISTERED','PENDING','REGISTERED')
  UNION ALL
  -- Q5(b): there is no verified anchor to count from, so the schedule has no date and a review is required now. This is the
  -- work item; no due date is made up for it. One per review cycle and reason.
  SELECT a.tenant_id, a.asset_id, 'ip.review_required', s.review_required_reason, 'REVIEW_REQUIRED:' || s.review_cycle || ':' || s.review_required_reason, 'ASSET', a.asset_id,
         jsonb_build_object('kind', 'INTERNAL_REVIEW_REMINDER', 'internal_only', true, 'statutory', false, 'review_required', true,
                            'review_cycle', s.review_cycle, 'anchor_kind', s.anchor_kind, 'cadence_basis', s.cadence_basis,
                            'policy_id', s.policy_id, 'policy_version', s.policy_version, 'pack_requirement', s.pack_requirement), a.created_at
    FROM ip_assets a JOIN ip_review_schedules s ON s.tenant_id = a.tenant_id AND s.asset_id = a.asset_id
   WHERE s.review_required AND ($3 = '' OR a.asset_id = $3) AND a.status IN ('UNREGISTERED','PENDING','REGISTERED')
) c
WHERE NOT EXISTS (SELECT 1 FROM ip_events ev WHERE ev.tenant_id = c.tenant_id AND ev.asset_id = c.asset_id
                    AND ev.event_type = c.event_type AND ev.detail->>'review_key' = c.review_key)
ORDER BY ord, asset_id, review_key LIMIT $4`

// SweepIPReviews writes up to limit review flags and returns how many it wrote.
//
//   - ip.territory_review_flagged: a PENDING or REGISTERED asset has a LAPSED or REFUSED territory; a REGISTERED asset
//     has no territory on record, or has territories but none GRANTED; or a live licence names a territory the asset's
//     list does not show as GRANTED.
//   - ip.encumbrance_review_flagged: an ACTIVE encumbrance sits on a right that has ended or is inside its renewal
//     window, or reaches an anniversary of its grant; or a licence is past its end date without being terminated, or
//     is live on a right that has ended.
//
// Each flag is written once per review_key (the reason plus the thing it is about), so a second pass repeats nothing.
// It reads register data only: it asks no office or register, decides nothing and changes no status.
func (s *PgStore) SweepIPReviews(ctx context.Context, now time.Time, limit int) (int, error) {
	ctx = events.WithSweepRun(ctx) // one system-originated correlation id for every event of this run
	today := now.UTC().Format("2006-01-02")
	var due []ipReviewFlag
	if err := func() error {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin ip review scan: %w", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, "SELECT set_config('app.ip_sweep', 'true', true)"); err != nil {
			return fmt.Errorf("set ip sweep context: %w", err)
		}
		var err2 error
		due, err2 = queryIPReviewFlags(ctx, tx, today, "", limit)
		return err2
	}(); err != nil {
		return 0, fmt.Errorf("scan ip assets for review flags: %w", err)
	}
	written := 0
	for _, d := range due {
		ok, err := s.ipReviewOne(middleware.WithTenant(ctx, d.tenantID), d, today)
		if err != nil {
			return written, fmt.Errorf("review flag for ip asset %s: %w", d.assetID, err)
		}
		if ok {
			written++
		}
	}
	return written, nil
}

// ipReviewOne writes one flag in its tenant's transaction, re-running the candidate query for that asset under its
// lock so a release, a recorded status or a renewal that landed after the scan wins.
func (s *PgStore) ipReviewOne(ctx context.Context, d ipReviewFlag, today string) (bool, error) {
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
	still, err := queryIPReviewFlags(ctx, tx, today, a.AssetID, 1000)
	if err != nil {
		return false, err
	}
	var cur *ipReviewFlag
	for i := range still {
		if still[i].eventType == d.eventType && still[i].reviewKey == d.reviewKey {
			cur = &still[i]
			break
		}
	}
	if cur == nil {
		return false, nil
	}
	detail := map[string]interface{}{}
	for k, v := range cur.detail {
		detail[k] = v
	}
	detail["reason"], detail["review_key"] = cur.reason, cur.reviewKey
	detail["subject_kind"], detail["subject_id"] = cur.subjectKind, cur.subjectID
	detail["review_required"], detail["basis"] = true, domain.IPReviewBasis
	detail["office_status_checked"] = false
	if err := ipEmit(ctx, tx, a, cur.eventType, Audit{ActorID: IPReviewSweepActor, CorrelationID: events.SweepCorrelationFrom(ctx)}, detail); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

func queryIPReviewFlags(ctx context.Context, q pgx.Tx, today, assetID string, limit int) ([]ipReviewFlag, error) {
	rows, err := q.Query(ctx, ipReviewCandidates, today, domain.DefaultIPRenewalLeadDays, assetID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ipReviewFlag
	for rows.Next() {
		var f ipReviewFlag
		var raw []byte
		if err := rows.Scan(&f.tenantID, &f.assetID, &f.eventType, &f.reason, &f.reviewKey, &f.subjectKind, &f.subjectID, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &f.detail); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ipScheduleWorkQuery finds assets whose review schedule needs creating or re-evaluating: no schedule yet, a schedule under a
// policy that has since been retired, or a policy or pack constraint approved, certified, retired or taking effect after the
// schedule was last evaluated. Stamping evaluated_at (even when nothing changes) is what takes an asset off this list.
const ipScheduleWorkQuery = `
SELECT a.tenant_id, a.asset_id FROM ip_assets a
 WHERE a.status IN ('UNREGISTERED','PENDING','REGISTERED')
   AND (NOT EXISTS (SELECT 1 FROM ip_review_schedules s WHERE s.tenant_id = a.tenant_id AND s.asset_id = a.asset_id)
        OR EXISTS (SELECT 1 FROM ip_review_schedules s WHERE s.tenant_id = a.tenant_id AND s.asset_id = a.asset_id AND (
             EXISTS (SELECT 1 FROM ip_review_policies p WHERE p.tenant_id = s.tenant_id AND (
                    (p.status = 'RETIRED' AND p.policy_id = s.policy_id)
                 OR (p.status = 'APPROVED' AND (p.approved_at > s.evaluated_at OR (p.effective_from <= $1::date AND p.effective_from > s.evaluated_at::date)))))
          OR EXISTS (SELECT 1 FROM ip_review_pack_constraints c WHERE c.tenant_id = s.tenant_id AND (
                    (c.status = 'CERTIFIED' AND (c.certified_at > s.evaluated_at OR (c.effective_from <= $1::date AND c.effective_from > s.evaluated_at::date)))
                 OR (c.status = 'RETIRED' AND c.retired_at > s.evaluated_at))))))
 AND ($3 = '' OR a.tenant_id = $3)
 ORDER BY a.created_at, a.asset_id LIMIT $2`

// SweepIPReviewSchedules creates and re-evaluates review schedules automatically (CTO Q5(d)): for assets with no schedule,
// and after a policy or pack constraint is activated, retired or comes into effect. It is idempotent and race-safe: each asset
// is evaluated under its row lock, an unchanged schedule is only stamped, and concurrent sweeps cannot create two schedules
// (one row per asset, and the loser of a race finds the winner's row). It returns how many assets it evaluated.
func (s *PgStore) SweepIPReviewSchedules(ctx context.Context, now time.Time, limit int) (int, error) {
	return s.SweepIPReviewSchedulesFor(ctx, now, limit, "")
}

// SweepIPReviewSchedulesFor is SweepIPReviewSchedules limited to one tenant ("" = every tenant, as the sweeper runs it).
func (s *PgStore) SweepIPReviewSchedulesFor(ctx context.Context, now time.Time, limit int, tenantID string) (int, error) {
	ctx = events.WithSweepRun(ctx) // one system-originated correlation id for every event of this run
	today := now.UTC().Format("2006-01-02")
	type target struct{ tenant, asset string }
	var work []target
	if err := func() error {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin ip review schedule scan: %w", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, "SELECT set_config('app.ip_sweep', 'true', true)"); err != nil {
			return fmt.Errorf("set ip sweep context: %w", err)
		}
		rows, err := tx.Query(ctx, ipScheduleWorkQuery, today, limit, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var t target
			if err := rows.Scan(&t.tenant, &t.asset); err != nil {
				return err
			}
			work = append(work, t)
		}
		return rows.Err()
	}(); err != nil {
		return 0, fmt.Errorf("scan ip assets for review schedules: %w", err)
	}
	done := 0
	var firstErr error
	for _, w := range work {
		err := s.recomputeOneAsset(middleware.WithTenant(ctx, w.tenant), w.asset, today, Audit{ActorID: IPReviewSweepActor, CorrelationID: events.SweepCorrelationFrom(ctx)},
			recomputeOpts{kind: domain.ChangeAutoRecompute, reason: "automatic review schedule maintenance"})
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("review schedule of ip asset %s: %w", w.asset, err)
			}
			continue
		}
		done++
	}
	return done, firstErr
}
