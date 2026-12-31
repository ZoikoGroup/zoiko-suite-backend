package store

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/middleware"
)

// PermitLeadStore reads and sets the renewal lead-time profiles.
type PermitLeadStore interface {
	SetPermitLeadProfile(ctx context.Context, r domain.SetLeadProfileRequest, actor string) (*domain.LeadProfile, error)
	ListPermitLeadProfiles(ctx context.Context, legalEntityID string, history bool) ([]domain.LeadProfile, error)
}

const leadColumns = `profile_id, tenant_id, legal_entity_id, jurisdiction_id, version, renewal_lead_days, reason, jurisdiction_check, set_by, set_at`

func scanLead(r pgx.Row) (*domain.LeadProfile, error) {
	var l domain.LeadProfile
	if err := r.Scan(&l.ProfileID, &l.TenantID, &l.LegalEntityID, &l.JurisdictionID, &l.Version, &l.RenewalLeadDays, &l.Reason,
		&l.JurisdictionCheck, &l.SetBy, &l.SetAt); err != nil {
		return nil, err
	}
	return &l, nil
}

// SetPermitLeadProfile appends the next version of the profile for (entity, jurisdiction).
func (s *PgStore) SetPermitLeadProfile(ctx context.Context, r domain.SetLeadProfileRequest, actor string) (*domain.LeadProfile, error) {
	if actor == "" {
		return nil, domain.ErrActorRequired
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenant := middleware.GetTenantID(ctx)
	// Serialise concurrent changes of one profile so the version numbers stay gapless.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, tenant+"|"+r.LegalEntityID+"|"+r.JurisdictionID); err != nil {
		return nil, err
	}
	var next int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(version),0)+1 FROM permit_lead_profiles
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND jurisdiction_id = $3`, tenant, r.LegalEntityID, r.JurisdictionID).Scan(&next); err != nil {
		return nil, err
	}
	got, err := scanLead(tx.QueryRow(ctx, `INSERT INTO permit_lead_profiles
		(profile_id, tenant_id, legal_entity_id, jurisdiction_id, version, renewal_lead_days, reason, jurisdiction_check, set_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING `+leadColumns,
		"plp-"+uuid.NewString(), tenant, r.LegalEntityID, r.JurisdictionID, next, r.RenewalLeadDays, r.Reason, leadCheckOrDefault(r.JurisdictionCheck), actor))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return got, nil
}

// ListPermitLeadProfiles returns the current version of each profile of the entity, or every version when history is set.
func (s *PgStore) ListPermitLeadProfiles(ctx context.Context, legalEntityID string, history bool) ([]domain.LeadProfile, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := `SELECT ` + leadColumns + ` FROM permit_lead_profiles p WHERE tenant_id = $1 AND legal_entity_id = $2`
	if !history {
		q += ` AND version = (SELECT MAX(version) FROM permit_lead_profiles m WHERE m.tenant_id = p.tenant_id
			AND m.legal_entity_id = p.legal_entity_id AND m.jurisdiction_id = p.jurisdiction_id)`
	}
	q += ` ORDER BY jurisdiction_id, version DESC`
	rows, err := tx.Query(ctx, q, middleware.GetTenantID(ctx), legalEntityID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.LeadProfile{}
	for rows.Next() {
		l, err := scanLead(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

// leadFor is the lead in force for a permit of (entity, jurisdiction): the jurisdiction's own profile, else the
// entity-wide one, else the service default. source says which.
func leadFor(ctx context.Context, tx pgx.Tx, tenantID, entityID, jurisdictionID string) (days int, source string, err error) {
	err = tx.QueryRow(ctx, `SELECT renewal_lead_days FROM permit_lead_profiles
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND jurisdiction_id IN ($3, '*')
		ORDER BY (jurisdiction_id = $3) DESC, version DESC LIMIT 1`, tenantID, entityID, jurisdictionID).Scan(&days)
	if err == pgx.ErrNoRows {
		return domain.DefaultRenewalLeadDays, domain.LeadSourceServiceDefault, nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("read lead profile: %w", err)
	}
	return days, domain.LeadSourceProfile, nil
}

// leadCheckOrDefault is the stored jurisdiction check: what the handler recorded, else NOT_CHECKED.
func leadCheckOrDefault(c string) string {
	if c == "" {
		return domain.JurisdictionNotChecked
	}
	return c
}
