//go:build integration

package store_test

// CTO directive D7: the archive that must exist before any purge: minimum age, legal hold, digest verification,
// append-only, answered-from-archive on an old-key retry, tenant isolation. Nothing is ever deleted by the service.

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/store"
)

func hexN(n int) string { return fmt.Sprintf("%064x", n) }

// oldClaim inserts a completed claim that finished `age` ago (the service itself only writes "now").
func oldClaim(t *testing.T, tenant, route, key string, hashN int, age time.Duration) {
	t.Helper()
	done := time.Now().Add(-age)
	_, err := testPool.Exec(context.Background(), `INSERT INTO command_idempotency
		(tenant_id, principal_id, route_template, idempotency_key, request_hash, result_status, result_body, authz_checks, created_at, completed_at)
		VALUES ($1::uuid,'p1',$2,$3,$4,201,$5,'[]'::jsonb,$6,$6)`, tenant, route, key, hexN(hashN), `{"key":"`+key+`"}`, done)
	require.NoError(t, err)
}

func TestIdempotencyArchive_AgeHoldVerifyAndAppendOnly(t *testing.T) {
	ctx := context.Background()
	tenant, other := newTenant(), newTenant()
	day := 24 * time.Hour
	oldClaim(t, tenant, "/v1/a", "k-31d", 1, 31*day)
	oldClaim(t, tenant, "/v1/a", "k-29d", 2, 29*day)
	oldClaim(t, tenant, "/v1/b", "k-60d-b", 3, 60*day)
	oldClaim(t, other, "/v1/a", "k-other", 4, 90*day)
	cutoff := time.Now().Add(-30 * day)

	// The configured age may not undercut the 30-day minimum.
	_, err := testStore.ArchiveCompletedCommands(ctx, tenant, time.Now().Add(-29*day), 100)
	require.ErrorIs(t, err, store.ErrArchiveAgeTooShort)
	_, err = testStore.ArchiveCompletedCommands(ctx, tenant, cutoff, 0)
	require.Error(t, err)

	// A hold on route /v1/b keeps its claims out; the 29-day claim is too young; the tenant boundary holds.
	holdID, err := testStore.PlaceLegalHold(ctx, tenant, "/v1/b", "litigation 2026-17", "legal-1")
	require.NoError(t, err)
	_, err = testStore.PlaceLegalHold(ctx, tenant, "", "  ", "legal-1")
	require.ErrorIs(t, err, store.ErrLegalHoldReasonRequired)
	n, err := testStore.ArchiveCompletedCommands(ctx, tenant, cutoff, 100)
	require.NoError(t, err)
	require.Equal(t, 1, n, "only the 31-day claim on the unheld route")
	again, err := testStore.ArchiveCompletedCommands(ctx, tenant, cutoff, 100)
	require.NoError(t, err)
	require.Zero(t, again, "idempotent")

	// Releasing the hold lets the held claim be archived; the 29-day claim still waits.
	require.NoError(t, testStore.ReleaseLegalHold(ctx, tenant, holdID, "legal-1"))
	require.Error(t, testStore.ReleaseLegalHold(ctx, tenant, holdID, "legal-1"), "already released")
	n, err = testStore.ArchiveCompletedCommands(ctx, tenant, cutoff, 100)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	var archived int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM command_idempotency_archive WHERE tenant_id=$1`, tenant).Scan(&archived))
	require.Equal(t, 2, archived)
	var hot int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM command_idempotency WHERE tenant_id=$1`, tenant).Scan(&hot))
	require.Equal(t, 3, hot, "archival never deletes a hot claim")
	var otherArchived int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM command_idempotency_archive WHERE tenant_id=$1`, other).Scan(&otherArchived))
	require.Zero(t, otherArchived, "another tenant's claims are untouched")

	// The archive matches the hot table; tampering with a hot result is detected (triggers disabled to simulate it).
	bad, err := testStore.VerifyCommandArchive(ctx, tenant, 100)
	require.NoError(t, err)
	require.Empty(t, bad)
	exec := func(sql string, args ...any) error { _, err := testPool.Exec(ctx, sql, args...); return err }
	require.NoError(t, exec(`ALTER TABLE command_idempotency DISABLE TRIGGER USER`))
	require.NoError(t, exec(`UPDATE command_idempotency SET result_body='{"tampered":true}' WHERE tenant_id=$1 AND idempotency_key='k-31d'`, tenant))
	bad, err = testStore.VerifyCommandArchive(ctx, tenant, 100)
	require.NoError(t, exec(`ALTER TABLE command_idempotency ENABLE TRIGGER USER`))
	require.NoError(t, err)
	require.Equal(t, []string{"p1|/v1/a|k-31d"}, bad)

	// The archive is append-only: no delete, no edit of facts, no changing a payload; only a lawful expiry.
	require.Error(t, exec(`DELETE FROM command_idempotency_archive WHERE tenant_id=$1`, tenant))
	require.Error(t, exec(`UPDATE command_idempotency_archive SET request_hash=$2 WHERE tenant_id=$1`, tenant, hexN(9)))
	require.Error(t, exec(`UPDATE command_idempotency_archive SET result_body='{}' WHERE tenant_id=$1`, tenant))
	require.NoError(t, exec(`UPDATE command_idempotency_archive SET result_body=NULL WHERE tenant_id=$1 AND idempotency_key='k-60d-b'`, tenant))
	require.Error(t, exec(`DELETE FROM command_idempotency_legal_holds WHERE tenant_id=$1`, tenant))
	require.Error(t, exec(`UPDATE command_idempotency_legal_holds SET reason='x' WHERE tenant_id=$1`, tenant))

	st, err := testStore.IdempotencyStats(ctx, tenant)
	require.NoError(t, err)
	require.EqualValues(t, 3, st.HotClaims)
	require.EqualValues(t, 2, st.ArchivedClaims)
	require.NotNil(t, st.OldestUnarchived, "the 29-day claim is the archive lag")
	require.Zero(t, st.UnfinishedClaims)
	require.Zero(t, st.ActiveLegalHolds)
	require.Positive(t, st.HotResultBytes)
}

// An old-key retry whose hot row is gone is answered from the archive and never executed again.
func TestIdempotencyArchive_OldKeyRetryIsAnsweredFromTheArchive(t *testing.T) {
	ctx := context.Background()
	tenant := newTenant()
	oldClaim(t, tenant, "/v1/a", "k-old", 5, 40*24*time.Hour)
	oldClaim(t, tenant, "/v1/a", "k-expired", 6, 40*24*time.Hour)
	_, err := testStore.ArchiveCompletedCommands(ctx, tenant, time.Now().Add(-30*24*time.Hour), 100)
	require.NoError(t, err)
	exec := func(sql string, args ...any) error { _, err := testPool.Exec(ctx, sql, args...); return err }
	require.NoError(t, exec(`UPDATE command_idempotency_archive SET result_body=NULL WHERE tenant_id=$1 AND idempotency_key='k-expired'`, tenant))

	// Simulate a future, approved purge of the hot rows (the service never does this).
	require.NoError(t, exec(`ALTER TABLE command_idempotency DISABLE TRIGGER USER`))
	require.NoError(t, exec(`DELETE FROM command_idempotency WHERE tenant_id=$1`, tenant))
	require.NoError(t, exec(`ALTER TABLE command_idempotency ENABLE TRIGGER USER`))

	claim := func(key string, h int) domain.IdempotencyClaim {
		return domain.IdempotencyClaim{PrincipalID: "p1", RouteTemplate: "/v1/a", Key: key, RequestHash: hexN(h)}
	}
	on := store.New(testPool, zap.NewNop(), store.WithEventRegion("uk"), store.WithIdempotencyArchiveLookup(true))

	// Lookup finds the tombstone and its payload.
	rec, err := on.LookupCommand(ctx, tenant, claim("k-old", 5))
	require.NoError(t, err)
	require.NotNil(t, rec)
	require.True(t, rec.Archived)
	require.False(t, rec.BodyExpired)
	require.JSONEq(t, `{"key":"k-old"}`, string(rec.Body))
	require.Equal(t, []domain.AuthzCheck{}, rec.AuthzChecks)

	// A retry of the command replays the archived result instead of executing again.
	err = on.RecordCommandResult(ctx, tenant, claim("k-old", 5), 201, map[string]string{"would": "re-execute"})
	replay, isReplay := domain.AsReplay(err)
	require.True(t, isReplay, "got %v", err)
	require.Equal(t, 201, replay.Status)
	require.JSONEq(t, `{"key":"k-old"}`, string(replay.Body))

	// A different request under the key is a conflict; an expired payload is a defined non-reexecution answer.
	err = on.RecordCommandResult(ctx, tenant, claim("k-old", 99), 201, map[string]string{})
	require.True(t, errors.Is(err, domain.ErrIdempotencyKeyConflict), "got %v", err)
	err = on.RecordCommandResult(ctx, tenant, claim("k-expired", 6), 201, map[string]string{})
	require.True(t, errors.Is(err, domain.ErrIdempotencyResultExpired), "got %v", err)
	got, err := on.LookupCommand(ctx, tenant, claim("k-expired", 6))
	require.NoError(t, err)
	require.True(t, got.BodyExpired)

	// With the lookup off (the default) the archive is not consulted.
	off, err := testStore.LookupCommand(ctx, tenant, claim("k-old", 5))
	require.NoError(t, err)
	require.Nil(t, off)
	// Another tenant never sees it.
	foreign, err := on.LookupCommand(ctx, newTenant(), claim("k-old", 5))
	require.NoError(t, err)
	require.Nil(t, foreign)
}
