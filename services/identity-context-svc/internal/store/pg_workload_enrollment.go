package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"zoiko.io/identity-context-svc/internal/domain"
)

// FindWorkloadEnrollment is the tenant's subject whose external_id is externalID, whatever its status, or (nil, nil)
// when the tenant has none (TR-05d4a: a tenant enrols a platform workload by creating a SERVICE_ACCOUNT subject with
// external_id "workload:<client_id>"; the caller decides what the type and status mean). external_id is unique per
// tenant (000014 idx_principals_tenant_external_id), so there is at most one. Scoped by RLS and by tenant_id.
func (s *PgStore) FindWorkloadEnrollment(ctx context.Context, externalID, tenantID string) (*domain.Principal, error) {
	const query = `
		SELECT principal_id, tenant_id, principal_type, identity_provider_subject,
		       email, display_name, status, created_at, data_classification, record_version
		FROM principals
		WHERE external_id = $1
		  AND tenant_id = $2
	`
	var p *domain.Principal
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		p, scanErr = s.scanOnePrincipal(tx.QueryRow(ctx, query, externalID, tenantID))
		return scanErr
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return p, err
}
