package store

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/middleware"
)

// PermitConditionWaiverStore is the LEG-10 condition waiver and renewal-schedule persistence. PgStore implements it;
// it is separate from PermitStore so existing PermitStore doubles are untouched.
type PermitConditionWaiverStore interface {
	// WaivePermitCondition records that the authority waived or removed a condition, against its evidence. Final.
	WaivePermitCondition(ctx context.Context, id, conditionID string, r domain.WaiveConditionRequest, today string, meta EventMeta) (*domain.PermitCondition, error)
	// ListRenewalSchedule lists the entity's ACTIVE permits with an expiry date, soonest first, with when each renewal
	// notice falls due. withinDays 0 = all.
	ListRenewalSchedule(ctx context.Context, legalEntityID, today string, withinDays int) ([]domain.RenewalScheduleItem, error)
}

var _ PermitConditionWaiverStore = (*PgStore)(nil)

func (s *PgStore) WaivePermitCondition(ctx context.Context, id, conditionID string, r domain.WaiveConditionRequest, today string, meta EventMeta) (*domain.PermitCondition, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockPermit(ctx, tx, id, today)
	if err != nil {
		return nil, err
	}
	c, err := scanCondition(tx.QueryRow(ctx, `SELECT `+conditionColumns+` FROM permit_conditions WHERE condition_id = $1 AND permit_id = $2 AND tenant_id = $3 FOR UPDATE`,
		conditionID, id, p.TenantID), today)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrPermitConditionNotFound
	}
	if err != nil {
		return nil, err
	}
	switch c.Status {
	case "MET":
		return nil, domain.ErrPermitConditionMet
	case "WAIVED":
		return nil, domain.ErrPermitConditionWaived
	}
	if p.Status.Final() {
		return nil, domain.ErrPermitWrongStatus
	}
	if _, err := tx.Exec(ctx, `UPDATE permit_conditions SET status = 'WAIVED', waived_on = $4::date, waived_by = $5, waive_reason = $6, waive_evidence_ref = $7
		WHERE condition_id = $1 AND permit_id = $2 AND tenant_id = $3`, conditionID, id, p.TenantID, r.WaivedOn, meta.ActorID, r.Reason, r.EvidenceRef); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO permit_evidence (evidence_id, tenant_id, permit_id, document_ref, description, added_by)
		VALUES ($1,$2,$3,$4,'Authority evidence recorded with the condition waiver',$5)`, "pre-"+uuid.NewString(), p.TenantID, p.PermitID, r.EvidenceRef, meta.ActorID); err != nil {
		return nil, err
	}
	done, err := scanCondition(tx.QueryRow(ctx, `SELECT `+conditionColumns+` FROM permit_conditions WHERE condition_id = $1 AND tenant_id = $2`, conditionID, p.TenantID), today)
	if err != nil {
		return nil, err
	}
	if err := permitEmit(ctx, tx, p, "permit.condition_waived", meta, map[string]interface{}{"condition_id": conditionID, "description": c.Description,
		"waived_on": r.WaivedOn, "reason": r.Reason, "evidence_ref": r.EvidenceRef}); err != nil {
		return nil, err
	}
	return done, tx.Commit(ctx)
}

// ListRenewalSchedule reads the stored expiry dates against the entity's lead-time profiles (the same resolution the
// date sweep uses: jurisdiction profile, else entity-wide profile, else the stated default). It is a schedule of
// dates held in the register, not the authority's word on validity.
func (s *PgStore) ListRenewalSchedule(ctx context.Context, legalEntityID, today string, withinDays int) ([]domain.RenewalScheduleItem, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
		SELECT p.permit_id, p.title, p.authority, p.jurisdiction_id, p.status, TO_CHAR(p.expires_on,'YYYY-MM-DD'),
		       (p.expires_on - $3::date), l.days, l.src, TO_CHAR(p.expires_on - l.days,'YYYY-MM-DD'),
		       p.renewal_applied_on IS NOT NULL, COALESCE(p.renewal_application_ref,'')
		  FROM permits p
		 CROSS JOIN LATERAL (SELECT COALESCE(j.d, e.d, $5::int) AS days,
		         CASE WHEN j.d IS NOT NULL THEN 'JURISDICTION_PROFILE' WHEN e.d IS NOT NULL THEN 'ENTITY_PROFILE' ELSE 'DEFAULT' END AS src
		       FROM (SELECT (SELECT lp.renewal_lead_days FROM permit_lead_profiles lp WHERE lp.tenant_id = p.tenant_id AND lp.legal_entity_id = p.legal_entity_id
		                AND lp.jurisdiction_id = p.jurisdiction_id ORDER BY lp.version DESC LIMIT 1) AS d) j,
		            (SELECT (SELECT lp.renewal_lead_days FROM permit_lead_profiles lp WHERE lp.tenant_id = p.tenant_id AND lp.legal_entity_id = p.legal_entity_id
		                AND lp.jurisdiction_id = '*' ORDER BY lp.version DESC LIMIT 1) AS d) e) l
		 WHERE p.tenant_id = $1 AND p.legal_entity_id = $2 AND p.status = 'ACTIVE' AND p.expires_on IS NOT NULL
		   AND ($4::int = 0 OR p.expires_on <= $3::date + $4::int)
		 ORDER BY p.expires_on, p.permit_id`, middleware.GetTenantID(ctx), legalEntityID, today, withinDays, domain.DefaultRenewalLeadDays)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.RenewalScheduleItem{}
	for rows.Next() {
		var i domain.RenewalScheduleItem
		if err := rows.Scan(&i.PermitID, &i.Title, &i.Authority, &i.JurisdictionID, &i.Status, &i.ExpiresOn, &i.DaysToExpiry, &i.LeadDays,
			&i.LeadSource, &i.NoticeFrom, &i.RenewalApplied, &i.RenewalApplicationRef); err != nil {
			return nil, err
		}
		i.DateBasis = "DATE_ONLY"
		out = append(out, i)
	}
	return out, rows.Err()
}
