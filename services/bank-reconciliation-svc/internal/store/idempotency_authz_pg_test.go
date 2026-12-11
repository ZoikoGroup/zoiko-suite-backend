//go:build integration

package store_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// CTO directive D7: a claim stores the authorization checks the command passed, and a lookup returns them.
func TestIdempotency_ClaimStoresAuthorizationChecks(t *testing.T) {
	ctx := context.Background()
	tenant := newTenant()
	rec := &domain.AuthzRecorder{}
	rec.Record(domain.AuthzCheck{LegalEntityID: "le-1", Action: "BANKREC_RUN"})
	rec.Record(domain.AuthzCheck{LegalEntityID: "le-1", Action: "BANKREC_RUN"}) // duplicate: stored once
	rec.Record(domain.AuthzCheck{LegalEntityID: "le-1", Action: "BANKREC_READ"})
	claim := domain.IdempotencyClaim{PrincipalID: "p1", RouteTemplate: "/v1/x/{id}", Key: "k-1", Authz: rec,
		RequestHash: "0000000000000000000000000000000000000000000000000000000000000001"}
	require.NoError(t, testStore.RecordCommandResult(ctx, tenant, claim, 201, map[string]string{"ok": "yes"}))

	got, err := testStore.LookupCommand(ctx, tenant, claim)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, []domain.AuthzCheck{{LegalEntityID: "le-1", Action: "BANKREC_RUN"}, {LegalEntityID: "le-1", Action: "BANKREC_READ"}}, got.AuthzChecks)

	// A claim written with no recorder stores an empty (not NULL) list: nothing to recheck, but recorded as such.
	bare := domain.IdempotencyClaim{PrincipalID: "p1", RouteTemplate: "/v1/x/{id}", Key: "k-2",
		RequestHash: "0000000000000000000000000000000000000000000000000000000000000002"}
	require.NoError(t, testStore.RecordCommandResult(ctx, tenant, bare, 201, map[string]string{"ok": "yes"}))
	got, err = testStore.LookupCommand(ctx, tenant, bare)
	require.NoError(t, err)
	require.NotNil(t, got.AuthzChecks)
	require.Empty(t, got.AuthzChecks)

	// A claim from before migration 000040 (NULL) comes back as nil: not re-checkable.
	_, err = testPool.Exec(ctx, `INSERT INTO command_idempotency (tenant_id, principal_id, route_template, idempotency_key, request_hash, result_status, result_body, completed_at)
		VALUES ($1::uuid,'p1','/v1/x/{id}','k-legacy','0000000000000000000000000000000000000000000000000000000000000003',201,'{}',now())`, tenant)
	require.NoError(t, err)
	legacy, err := testStore.LookupCommand(ctx, tenant, domain.IdempotencyClaim{PrincipalID: "p1", RouteTemplate: "/v1/x/{id}", Key: "k-legacy"})
	require.NoError(t, err)
	require.NotNil(t, legacy)
	require.Nil(t, legacy.AuthzChecks)
}
