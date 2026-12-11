package store_test

// A password lock that holds until an administrator lifts it (11 Dec 2026).

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/identity-context-svc/internal/domain"
	"zoiko.io/identity-context-svc/internal/store"
)

// A zero lock duration means "until unlocked": the lock is written as
// domain.LockedUntilUnlocked, which no clock reaches.
func TestPgStore_RecordAuthFailure_ZeroDurationLocksUntilUnlocked(t *testing.T) {
	ctx := context.Background()
	pool := openTestPool(t)
	s := store.New(pool, zap.NewNop())
	seedCredential(t, ctx, pool, s, "p-1", "t-1", "idp|alice")
	_, cred, err := s.FindActiveCredentialByEmail(ctx, "idp|alice@zoiko.io", "t-1")
	require.NoError(t, err)

	for i := 1; i <= 2; i++ {
		_, _, err := s.RecordAuthFailure(ctx, cred.CredentialID, "p-1", "t-1", "corr", 2, 0)
		require.NoError(t, err)
	}
	_, after, err := s.FindActiveCredentialByEmail(ctx, "idp|alice@zoiko.io", "t-1")
	require.NoError(t, err)
	require.NotNil(t, after.LockedUntil)
	require.True(t, after.LockedUntil.Equal(domain.LockedUntilUnlocked), "got %v", after.LockedUntil)
}

func TestPgStore_UnlockPasswordCredential_ClearsTheLockAndRecordsIt(t *testing.T) {
	ctx := context.Background()
	pool := openTestPool(t)
	s := store.New(pool, zap.NewNop())
	seedCredential(t, ctx, pool, s, "p-1", "t-1", "idp|alice")
	_, cred, err := s.FindActiveCredentialByEmail(ctx, "idp|alice@zoiko.io", "t-1")
	require.NoError(t, err)

	unlocked, err := s.UnlockPasswordCredential(ctx, "p-1", "t-1", "admin_unlock:TEST:by:p-admin", "corr-u0")
	require.NoError(t, err)
	require.False(t, unlocked, "nothing is locked yet")

	for i := 0; i < 2; i++ {
		_, _, err := s.RecordAuthFailure(ctx, cred.CredentialID, "p-1", "t-1", "corr", 2, 0)
		require.NoError(t, err)
	}
	unlocked, err = s.UnlockPasswordCredential(ctx, "p-1", "t-1", "admin_unlock:TEST:by:p-admin", "corr-u1")
	require.NoError(t, err)
	require.True(t, unlocked)

	_, after, err := s.FindActiveCredentialByEmail(ctx, "idp|alice@zoiko.io", "t-1")
	require.NoError(t, err)
	require.Nil(t, after.LockedUntil)
	require.Zero(t, after.FailedAttemptCount, "the run of wrong passwords starts again")

	var n int
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM access_decision_log
		WHERE principal_id = 'p-1' AND action_type = 'PASSWORD_UNLOCK' AND decision_outcome = 'ALLOWED'
		  AND decision_basis = 'admin_unlock:TEST:by:p-admin'`).Scan(&n))
	require.Equal(t, 1, n, "only the real unlock is recorded")
}

// An expired timed lock is not a lock, so there is nothing to unlock.
func TestPgStore_UnlockPasswordCredential_IgnoresAnExpiredLock(t *testing.T) {
	ctx := context.Background()
	pool := openTestPool(t)
	s := store.New(pool, zap.NewNop())
	seedCredential(t, ctx, pool, s, "p-1", "t-1", "idp|alice")
	_, err := pool.Exec(ctx, `UPDATE principal_credentials SET locked_until = NOW() - INTERVAL '1 minute', failed_attempt_count = 5
		WHERE principal_id = 'p-1' AND credential_type = 'PASSWORD' AND status = 'ACTIVE'`)
	require.NoError(t, err)
	unlocked, err := s.UnlockPasswordCredential(ctx, "p-1", "t-1", "admin_unlock:TEST:by:p-admin", "corr")
	require.NoError(t, err)
	require.False(t, unlocked)
}

func TestIC2_PrincipalsPageSaysWhetherThePasswordIsLocked(t *testing.T) {
	ctx := context.Background()
	pool := openTestPool(t)
	s := store.New(pool, zap.NewNop())
	seedCredential(t, ctx, pool, s, "p-1", "t-1", "idp|alice")

	locked := func() *bool {
		t.Helper()
		rows, err := s.ListPrincipalsPage(ctx, "t-1", store.PrincipalListFilter{}, 0, 10)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		return rows[0].PasswordLocked
	}
	require.NotNil(t, locked(), "the list always says")
	require.False(t, *locked())

	_, err := pool.Exec(ctx, `UPDATE principal_credentials SET locked_until = $1, failed_attempt_count = 5
		WHERE principal_id = 'p-1' AND credential_type = 'PASSWORD' AND status = 'ACTIVE'`, domain.LockedUntilUnlocked)
	require.NoError(t, err)
	require.True(t, *locked())

	_, err = pool.Exec(ctx, `UPDATE principal_credentials SET locked_until = NOW() - INTERVAL '1 minute'
		WHERE principal_id = 'p-1' AND credential_type = 'PASSWORD'`)
	require.NoError(t, err)
	require.False(t, *locked(), "an expired timed lock is not a lock")
}
