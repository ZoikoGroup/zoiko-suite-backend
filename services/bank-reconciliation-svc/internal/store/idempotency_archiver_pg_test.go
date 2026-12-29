//go:build integration

package store_test

// D7: the scheduled archiver's pass against the real store: it copies completed claims aged past the minimum, honours legal holds,
// verifies and reports figures, and never deletes.

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/idemarchive"
	"zoiko.io/bank-reconciliation-svc/internal/store"
)

func TestArchiver_PassCopiesVerifiesAndNeverDeletes(t *testing.T) {
	ctx := context.Background()
	tenant, other := newTenant(), newTenant()
	day := 24 * time.Hour
	for i, age := range []time.Duration{31 * day, 45 * day, 60 * day, 5 * day} {
		oldClaim(t, tenant, "/v1/a", "k"+string(rune('a'+i)), 10+i, age)
	}
	oldClaim(t, other, "/v1/a", "k-other", 99, 90*day)

	// a configured age below the minimum is clamped UP, so the 5-day claim is never archived; batches of 2 loop to the end
	r := idemarchive.Pass(ctx, testStore, tenant, time.Hour, 2, time.Now())
	require.NoError(t, r.Err)
	require.Equal(t, 3, r.Archived)
	require.Empty(t, r.Differences)
	require.EqualValues(t, 4, r.Stats.HotClaims, "nothing is deleted")
	require.EqualValues(t, 3, r.Stats.ArchivedClaims)
	require.EqualValues(t, 0, r.Stats.UnfinishedClaims)
	require.NotNil(t, r.Stats.OldestUnarchived, "the young claim is the remaining lag")

	var n int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM command_idempotency_archive WHERE tenant_id = $1`, other).Scan(&n))
	require.Zero(t, n, "another tenant is untouched")

	// a second pass is a no-op
	require.Zero(t, idemarchive.Pass(ctx, testStore, tenant, time.Hour, 2, time.Now()).Archived)
}

func TestArchiver_AHoldKeepsClaimsOutAndReleaseLetsThemIn(t *testing.T) {
	ctx := context.Background()
	tenant := newTenant()
	oldClaim(t, tenant, "/v1/a", "k1", 1, 40*24*time.Hour)
	hold, err := testStore.PlaceLegalHold(ctx, tenant, "", "litigation", "legal-1")
	require.NoError(t, err)
	r := idemarchive.Pass(ctx, testStore, tenant, 0, 10, time.Now())
	require.NoError(t, r.Err)
	require.Zero(t, r.Archived, "a tenant-wide hold stops archival")
	require.EqualValues(t, 1, r.Stats.ActiveLegalHolds)

	require.NoError(t, testStore.ReleaseLegalHold(ctx, tenant, hold, "legal-1"))
	require.ErrorIs(t, testStore.ReleaseLegalHold(ctx, tenant, hold, "legal-1"), store.ErrLegalHoldNotFound)
	require.ErrorIs(t, testStore.ReleaseLegalHold(ctx, newTenant(), hold, "legal-1"), store.ErrLegalHoldNotFound, "another tenant cannot release it")
	require.Equal(t, 1, idemarchive.Pass(ctx, testStore, tenant, 0, 10, time.Now()).Archived)
}

func TestArchiver_ReportsATamperedHotClaim(t *testing.T) {
	ctx := context.Background()
	tenant := newTenant()
	oldClaim(t, tenant, "/v1/a", "k1", 1, 40*24*time.Hour)
	require.Equal(t, 1, idemarchive.Pass(ctx, testStore, tenant, 0, 10, time.Now()).Archived)
	// the hot row is altered behind the service's back (a superuser; the table's own guard is bypassed for the test)
	_, err := testPool.Exec(ctx, `ALTER TABLE command_idempotency DISABLE TRIGGER USER`)
	require.NoError(t, err)
	defer func() { _, _ = testPool.Exec(ctx, `ALTER TABLE command_idempotency ENABLE TRIGGER USER`) }()
	_, err = testPool.Exec(ctx, `UPDATE command_idempotency SET result_body = '{"tampered":true}' WHERE tenant_id = $1`, tenant)
	require.NoError(t, err)
	r := idemarchive.Pass(ctx, testStore, tenant, 0, 10, time.Now())
	require.NoError(t, r.Err)
	require.Len(t, r.Differences, 1, "the archive disagrees with the hot claim and says so")
}
