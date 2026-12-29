package store_test

import (
	"context"
	"encoding/json"
	"os"
	"sort"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/authorization-svc/internal/domain"
	"zoiko.io/authorization-svc/internal/store"
)

// 14 Dec 2026 (000050): identity-context-svc's SCIM provisioning acts as svc-identity-context, and
// access-control-svc forwards that caller to POST /v1/admin/role-assignments, which requires
// iam.assignment.grant (and DELETE, for deprovisioning, iam.assignment.revoke). 000045 granted only
// ROLE_MANAGE, so every mapped role was refused with 403 and never applied.
func provisioningOperatorActions(t *testing.T, ctx context.Context, s *store.PgStore, tenant string) ([]string, int64) {
	t.Helper()
	pool := getTestPool(t)
	defer pool.Close()
	var raw []byte
	var version int64
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT pb.permitted_actions, pb.version FROM permission_bundles pb
		JOIN roles r ON r.role_id = pb.role_id
		WHERE r.tenant_id = $1 AND r.role_code = 'IDENTITY_PROVISIONING_OPERATOR'`, tenant).Scan(&raw, &version); err != nil {
		t.Fatalf("operator bundle in %s: %v", tenant, err)
	}
	var actions []string
	if err := json.Unmarshal(raw, &actions); err != nil {
		t.Fatal(err)
	}
	sort.Strings(actions)
	return actions, version
}

func TestProvisioningOperatorMayGrantAndRevokeAssignments(t *testing.T) {
	pool := getTestPool(t)
	defer pool.Close()
	setupTestDB(t, pool)
	ctx := context.Background()
	s := store.New(pool, zap.NewNop())

	// a tenant created now is provisioned by the roles trigger with the full grant
	const tenant = "50505050-5050-4050-8050-505050505050"
	if _, _, err := s.CreateRole(ctx, domain.CreateRoleParams{TenantID: tenant, RoleCode: "FIRST_ROLE", RoleName: "first",
		RoleScopeType: "TENANT", CreatedByPrincipalID: "admin-1"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"ROLE_MANAGE", "iam.assignment.grant", "iam.assignment.revoke"}
	if got, _ := provisioningOperatorActions(t, ctx, s, tenant); !equal(got, want) {
		t.Fatalf("new tenant: %v, want %v", got, want)
	}

	// a tenant provisioned before 000050 holds ROLE_MANAGE only; re-running 000050 upgrades it once
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE permission_bundles pb SET permitted_actions = '["ROLE_MANAGE"]'::jsonb, version = pb.version + 1
		  FROM roles r WHERE r.role_id = pb.role_id AND r.tenant_id = $1::uuid AND r.role_code = 'IDENTITY_PROVISIONING_OPERATOR'`, tenant); err != nil {
		t.Fatalf("simulate a pre-000050 tenant: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	_, before := provisioningOperatorActions(t, ctx, s, tenant)
	sql, err := os.ReadFile("../../deployments/migrations/000050_identity_provisioning_assignment_grant.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(sql)); err != nil {
		t.Fatalf("000050: %v", err)
	}
	got, after := provisioningOperatorActions(t, ctx, s, tenant)
	if !equal(got, want) || after != before+1 {
		t.Fatalf("existing tenant: %v v%d (was v%d), want %v and one new version", got, after, before, want)
	}
	// idempotent: a second run changes nothing
	if _, err := pool.Exec(ctx, string(sql)); err != nil {
		t.Fatal(err)
	}
	if _, again := provisioningOperatorActions(t, ctx, s, tenant); again != after {
		t.Fatalf("a re-run must not bump the version: v%d -> v%d", after, again)
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
