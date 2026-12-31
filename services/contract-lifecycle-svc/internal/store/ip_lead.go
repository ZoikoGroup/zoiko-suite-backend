package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

var errActorRequired = errors.New("actor is required")

// IPLeadStore reads and sets the IP renewal lead-time profiles.
type IPLeadStore interface {
	SetIPLeadProfile(ctx context.Context, r domain.SetIPLeadProfileRequest, actor string) (*domain.IPLeadProfile, error)
	ListIPLeadProfiles(ctx context.Context, legalEntityID string, history bool) ([]domain.IPLeadProfile, error)
}

const ipLeadColumns = `profile_id, tenant_id, legal_entity_id, jurisdiction_id, version, renewal_lead_days, reason, jurisdiction_check, set_by, set_at`

func scanIPLead(r pgx.Row) (*domain.IPLeadProfile, error) {
	var l domain.IPLeadProfile
	if err := r.Scan(&l.ProfileID, &l.TenantID, &l.LegalEntityID, &l.JurisdictionID, &l.Version, &l.RenewalLeadDays, &l.Reason,
		&l.JurisdictionCheck, &l.SetBy, &l.SetAt); err != nil {
		return nil, err
	}
	return &l, nil
}

// SetIPLeadProfile appends the next version of the profile for (entity, jurisdiction).
func (s *PgStore) SetIPLeadProfile(ctx context.Context, r domain.SetIPLeadProfileRequest, actor string) (*domain.IPLeadProfile, error) {
	if actor == "" {
		return nil, errActorRequired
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
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(version),0)+1 FROM ip_lead_profiles
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND jurisdiction_id = $3`, tenant, r.LegalEntityID, r.JurisdictionID).Scan(&next); err != nil {
		return nil, err
	}
	got, err := scanIPLead(tx.QueryRow(ctx, `INSERT INTO ip_lead_profiles
		(profile_id, tenant_id, legal_entity_id, jurisdiction_id, version, renewal_lead_days, reason, jurisdiction_check, set_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING `+ipLeadColumns,
		"plp-"+uuid.NewString(), tenant, r.LegalEntityID, r.JurisdictionID, next, r.RenewalLeadDays, r.Reason, checkOrNotChecked(r.JurisdictionCheck), actor))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return got, nil
}

// ListIPLeadProfiles returns the current version of each profile of the entity, or every version when history is set.
func (s *PgStore) ListIPLeadProfiles(ctx context.Context, legalEntityID string, history bool) ([]domain.IPLeadProfile, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := `SELECT ` + ipLeadColumns + ` FROM ip_lead_profiles p WHERE tenant_id = $1 AND legal_entity_id = $2`
	if !history {
		q += ` AND version = (SELECT MAX(version) FROM ip_lead_profiles m WHERE m.tenant_id = p.tenant_id
			AND m.legal_entity_id = p.legal_entity_id AND m.jurisdiction_id = p.jurisdiction_id)`
	}
	q += ` ORDER BY jurisdiction_id, version DESC`
	rows, err := tx.Query(ctx, q, middleware.GetTenantID(ctx), legalEntityID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.IPLeadProfile{}
	for rows.Next() {
		l, err := scanIPLead(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

// ipLeadFor is the lead in force for an asset of (entity, jurisdiction): the jurisdiction's own profile, else the
// entity-wide one, else the service default. source says which.
func ipLeadFor(ctx context.Context, tx pgx.Tx, tenantID, entityID, jurisdictionID string) (days int, source string, err error) {
	err = tx.QueryRow(ctx, `SELECT renewal_lead_days FROM ip_lead_profiles
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND jurisdiction_id IN ($3, '*')
		ORDER BY (jurisdiction_id = $3) DESC, version DESC LIMIT 1`, tenantID, entityID, jurisdictionID).Scan(&days)
	if err == pgx.ErrNoRows {
		return domain.DefaultIPRenewalLeadDays, domain.IPLeadSourceServiceDefault, nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("read lead profile: %w", err)
	}
	return days, domain.IPLeadSourceProfile, nil
}
