package store_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/identity-context-svc/internal/store"
)

// Each principal row says whether the person holds a second factor, so the
// console offers "Reset second factor" only when there is one to reset.
//
// Found live on 10 Dec 2026: after Priya Test's factor was reset, the drawer
// still offered the reset, and running it again only answered that nothing
// was retired.
func TestIC2_PrincipalsPageSaysWhetherASecondFactorIsHeld(t *testing.T) {
	ctx := context.Background()
	pool := openTestPool(t)
	s := store.New(pool, zap.NewNop())
	insertPrincipal(t, ctx, pool, "p-1", "t-1", "alice", "ACTIVE")

	held := func() *bool {
		t.Helper()
		rows, err := s.ListPrincipalsPage(ctx, "t-1", store.PrincipalListFilter{}, 0, 10)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		return rows[0].HasSecondFactor
	}
	require.NotNil(t, held(), "the list always says")
	require.False(t, *held(), "no factor yet")

	_, err := pool.Exec(ctx, `INSERT INTO principal_credentials (credential_id, principal_id, tenant_id, credential_type, status, secret_ciphertext, secret_key_id, activated_at)
		VALUES ('cred-totp-1', 'p-1', 't-1', 'TOTP', 'ACTIVE', 'sealed', 'k1', NOW())`)
	require.NoError(t, err)
	require.True(t, *held(), "an active TOTP factor is a second factor")

	_, err = pool.Exec(ctx, `UPDATE principal_credentials SET status = 'RETIRED', retired_at = NOW(), retired_reason = 'admin_reset:TEST'
		WHERE credential_id = 'cred-totp-1'`)
	require.NoError(t, err)
	require.False(t, *held(), "a retired factor is not")
}
