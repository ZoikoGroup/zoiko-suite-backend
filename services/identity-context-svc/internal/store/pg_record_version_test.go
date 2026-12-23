package store_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"zoiko.io/identity-context-svc/internal/domain"
)

// Every change to a principal advances record_version. The console sends the
// version back as If-Match (PUT /v1/principals/{id}/status checks it), so a
// change that leaves it alone lets a second administrator's stale write
// through.
//
// Found live on 10 Dec 2026: suspending and then restoring Priya Test from the
// Identity Context console left the record at v1, because the lifecycle path
// (SetPrincipalLifecycle) never bumped the version. The older status writer in
// pg_store.go did.
func TestPgStore_PrincipalChangesAdvanceTheRecordVersion_Integration(t *testing.T) {
	ctx, admin, s := oauthStores(t)
	version := func() int64 {
		t.Helper()
		p, err := s.FindByID(ctx, "p-1", "t-1")
		require.NoError(t, err)
		require.NotNil(t, p)
		return p.RecordVersion
	}
	v := version()

	changed, err := s.SetPrincipalLifecycle(ctx, "t-1", "p-1", domain.PrincipalStatusSuspended, "admin-1", "SECURITY_CONCERN", "corr-suspend")
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, v+1, version(), "a suspend advances the version")

	changed, err = s.SetPrincipalLifecycle(ctx, "t-1", "p-1", domain.PrincipalStatusSuspended, "admin-1", "SECURITY_CONCERN", "corr-suspend-2")
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, v+1, version(), "a status that changes nothing leaves the version alone")

	changed, err = s.SetPrincipalLifecycle(ctx, "t-1", "p-1", domain.PrincipalStatusActive, "admin-1", "ACCESS_REINSTATED", "corr-restore")
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, v+2, version(), "a restore advances the version")

	require.NoError(t, s.UpdatePrincipalProfile(ctx, "t-1", "p-1", "alice.renamed@example.com", "Alice Renamed", ""))
	require.Equal(t, v+3, version(), "a profile change advances the version")

	// Activation: an administrator may hold the pending record open (Suspend is
	// offered on it) while the person activates.
	_, err = admin.Exec(ctx, `UPDATE principals SET status = 'PENDING_ACTIVATION' WHERE principal_id = 'p-1'`)
	require.NoError(t, err)
	pending := version()
	tx, err := admin.Begin(ctx)
	require.NoError(t, err)
	require.NoError(t, s.ActivatePrincipalTx(ctx, tx, "t-1", "p-1"))
	require.NoError(t, tx.Commit(ctx))
	require.Equal(t, pending+1, version(), "an activation advances the version")
}
