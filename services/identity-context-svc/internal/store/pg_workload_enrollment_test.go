// Integration tests for the workload enrolment lookup (TR-05d4a). Skipped unless TEST_DATABASE_URL is set, matching
// pg_store_test.go.
package store_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/identity-context-svc/internal/domain"
	"zoiko.io/identity-context-svc/internal/store"
)

func insertEnrolment(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id, tenantID, ptype, status, externalID string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		INSERT INTO principals (principal_id, tenant_id, principal_type, identity_provider_subject, email, display_name,
		                        status, external_id)
		VALUES ($1, $2, $3, $6, '', 'treasury', $4, $5)`, id, tenantID, ptype, status, externalID, "local:"+id); err != nil {
		t.Fatalf("insert enrolment: %v", err)
	}
}

// Each tenant's enrolment is its own subject; another tenant's is never returned, a tenant without one gets none, and
// the status is returned as recorded for the caller to judge.
func TestPgStore_FindWorkloadEnrollment_Integration(t *testing.T) {
	ctx := context.Background()
	pool := openTestPool(t)
	s := store.New(pool, zap.NewNop())

	const ext = "workload:treasury-svc"
	insertEnrolment(t, ctx, pool, "sa-1", "t-1", "SERVICE_ACCOUNT", "ACTIVE", ext)
	insertEnrolment(t, ctx, pool, "sa-2", "t-2", "SERVICE_ACCOUNT", "DISABLED", ext)
	insertEnrolment(t, ctx, pool, "sa-3", "t-1", "SERVICE_ACCOUNT", "ACTIVE", "workload:payments-svc")

	cases := []struct {
		tenant, ext, wantID string
		wantStatus          domain.PrincipalStatus
	}{
		{"t-1", ext, "sa-1", domain.PrincipalStatusActive},
		{"t-2", ext, "sa-2", domain.PrincipalStatusDisabled},
		{"t-3", ext, "", ""},
		{"t-1", "workload:unknown-svc", "", ""},
		{"t-2", "workload:payments-svc", "", ""},
	}
	for _, c := range cases {
		got, err := s.FindWorkloadEnrollment(ctx, c.ext, c.tenant)
		if err != nil {
			t.Fatalf("%s/%s: %v", c.tenant, c.ext, err)
		}
		if c.wantID == "" {
			if got != nil {
				t.Fatalf("%s/%s: expected no enrolment, got %+v", c.tenant, c.ext, got)
			}
			continue
		}
		if got == nil || got.PrincipalID != c.wantID || got.TenantID != c.tenant || got.Status != c.wantStatus ||
			got.PrincipalType != domain.PrincipalTypeServiceAccount {
			t.Fatalf("%s/%s: expected %s %s, got %+v", c.tenant, c.ext, c.wantID, c.wantStatus, got)
		}
	}

	// external_id is unique per tenant: a second enrolment of the same workload in a tenant is refused by the index.
	if _, err := pool.Exec(ctx, `
		INSERT INTO principals (principal_id, tenant_id, principal_type, identity_provider_subject, email, display_name,
		                        status, external_id)
		VALUES ('sa-4', 't-1', 'SERVICE_ACCOUNT', 'local:sa-4', '', 'treasury', 'ACTIVE', $1)`, ext); err == nil {
		t.Fatal("a second enrolment of the same workload in one tenant must be refused")
	}
}
