//go:build integration

package store_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/payment-status-svc/internal/domain"
	"zoiko.io/payment-status-svc/internal/middleware"
)

func TestPgStore_LookupSettlementAliases(t *testing.T) {
	tenantA, tenantB := uuid.NewString(), uuid.NewString()
	ctxA := middleware.WithTenant(context.Background(), tenantA)
	ctxB := middleware.WithTenant(context.Background(), tenantB)

	p := recordFinalityPayment(t, ctxA, tenantA, "src-alias-1")

	// Not settled: no alias.
	got, err := testStore.LookupSettlementAliases(ctxA, p.LegalEntityID, "bank-settlement-1")
	require.NoError(t, err)
	require.Empty(t, got)

	_, _, _, err = testStore.ConfirmSettlement(ctxA, p.PaymentID, confirmSettlementRequest(), "reviewer-1", "idem-alias-"+uuid.NewString(), "corr-alias")
	require.NoError(t, err)

	for _, ref := range []string{"bank-settlement-1", "provider-settlement-1"} {
		got, err = testStore.LookupSettlementAliases(ctxA, p.LegalEntityID, ref)
		require.NoError(t, err)
		require.Len(t, got, 1, ref)
		require.Equal(t, p.PaymentID, got[0].PaymentID)
		require.Equal(t, "src-alias-1", got[0].SourceReference)
		require.Len(t, got[0].EvidenceHash, 64)
	}

	// Edge cases: other tenant, other legal entity, unknown reference, malformed entity id.
	got, err = testStore.LookupSettlementAliases(ctxB, p.LegalEntityID, "bank-settlement-1")
	require.NoError(t, err)
	require.Empty(t, got, "another tenant must never resolve the alias")
	got, err = testStore.LookupSettlementAliases(ctxA, uuid.NewString(), "bank-settlement-1")
	require.NoError(t, err)
	require.Empty(t, got)
	got, err = testStore.LookupSettlementAliases(ctxA, p.LegalEntityID, "unknown")
	require.NoError(t, err)
	require.Empty(t, got)
	got, err = testStore.LookupSettlementAliases(ctxA, "not-a-uuid", "bank-settlement-1")
	require.NoError(t, err)
	require.Empty(t, got)

	// An open conflict withdraws the alias.
	_, err = testPool.Exec(context.Background(), `UPDATE payment_execution_states SET has_open_conflict = true WHERE payment_id = $1`, p.PaymentID)
	require.NoError(t, err)
	got, err = testStore.LookupSettlementAliases(ctxA, p.LegalEntityID, "bank-settlement-1")
	require.NoError(t, err)
	require.Empty(t, got, "a conflicted payment must not resolve")
}

func TestPgStore_LookupSettlementAliases_RejectionNeverResolves(t *testing.T) {
	tenant := uuid.NewString()
	ctx := middleware.WithTenant(context.Background(), tenant)
	p := recordFinalityPayment(t, ctx, tenant, "src-alias-rej")
	_, _, _, err := testStore.RecordRejection(ctx, p.PaymentID, recordRejectionRequest(), "reviewer-1", "idem-alias-rej-"+uuid.NewString(), "corr-rej")
	require.NoError(t, err)
	got, err := testStore.LookupSettlementAliases(ctx, p.LegalEntityID, "bank-rejection-1")
	require.NoError(t, err)
	require.Empty(t, got)
	_ = domain.StatusRejected
}
