package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/board-resolutions-svc/internal/domain"
	"zoiko.io/board-resolutions-svc/internal/store"
)

func registerSnap(asOf string, voters ...string) *domain.RosterSnapshot {
	var entries []domain.RosterEntry
	for _, v := range voters {
		entries = append(entries, domain.RosterEntry{VoterID: v, Capacity: domain.CapacityDirector, SourceRef: "appt-" + v})
	}
	return &domain.RosterSnapshot{
		Status: domain.RosterStatusRegister, Include: []string{domain.RosterIncludeDirectors}, AsOf: asOf, FetchedBy: "syncer-1",
		SourceHash: strings.Repeat("a", 64), SourceVersion: `DIRECTORS="v1"`, RosterHash: domain.HashEntries(entries), Entries: entries,
	}
}

func proposedResolution(t *testing.T, s *store.PgStore, ctx context.Context, entity string) *domain.BoardResolution {
	t.Helper()
	r := newResolution(entity, "drafter-1")
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestPgStore_RosterSnapshot_RecordAndOpenVotingRegisterSourced(t *testing.T) {
	s := store.NewPgStore(openTestPool(t))
	ctx := tenantCtx("tenant-a")
	r := proposedResolution(t, s, ctx, "le-us")

	snap := registerSnap("2026-06-30", "p-1", "p-2", "p-3")
	if err := s.RecordRosterSnapshot(ctx, r.ResolutionID, snap); err != nil {
		t.Fatal(err)
	}
	if snap.SnapshotID == "" || snap.LegalEntityID != "le-us" || snap.IdentityMapping != domain.IdentityMappingUnverified || snap.FetchedAt.IsZero() {
		t.Fatalf("store did not stamp the snapshot: %+v", snap)
	}
	list, err := s.ListRosterSnapshots(ctx, r.ResolutionID)
	if err != nil || len(list) != 1 || len(list[0].Entries) != 3 || list[0].RosterHash != snap.RosterHash || list[0].AsOf != "2026-06-30" {
		t.Fatalf("list: %v %+v", err, list)
	}

	res, err := s.OpenVotingFromSnapshot(ctx, r.ResolutionID, snap.SnapshotID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if res.Lifecycle.RosterVerification != domain.MarkerRegisterSourced || res.Lifecycle.RosterSnapshotID == nil || *res.Lifecycle.RosterSnapshotID != snap.SnapshotID ||
		res.Lifecycle.RosterAsOf == nil || *res.Lifecycle.RosterAsOf != "2026-06-30" {
		t.Fatalf("resolution not labelled register-sourced: %+v", res.Lifecycle)
	}
	roster, _ := s.GetVoterRoster(ctx, r.ResolutionID)
	if len(roster) != 3 {
		t.Fatalf("roster: %+v", roster)
	}
	got, _ := s.GetResolution(ctx, r.ResolutionID)
	if got.Lifecycle.RosterVerification != domain.MarkerRegisterSourced || got.Lifecycle.RosterSnapshotID == nil {
		t.Fatalf("reload lost provenance: %+v", got.Lifecycle)
	}
	q, _ := s.GetQuorumEvidence(ctx, r.ResolutionID)
	if q.RosterBasis != domain.MarkerRegisterSourced {
		t.Fatalf("quorum basis: %q", q.RosterBasis)
	}
	if _, err := s.CastVote(ctx, r.ResolutionID, "p-1", domain.VoteFor, "p-1", false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CastVote(ctx, r.ResolutionID, "stranger", domain.VoteFor, "stranger", false); !errors.Is(err, domain.ErrNotEligibleVoter) {
		t.Fatalf("a non-register voter voted: %v", err)
	}
	ev, err := s.GetResolutionEvidence(ctx, r.ResolutionID)
	if err != nil || ev.Verification.VoterPopulation != domain.MarkerRegisterSourced {
		t.Fatalf("evidence marker: %v %+v", err, ev)
	}

	// Syncing after voting opened is refused.
	if err := s.RecordRosterSnapshot(ctx, r.ResolutionID, registerSnap("2026-06-30", "p-9")); !errors.Is(err, domain.ErrRosterSyncNotAllowed) {
		t.Fatalf("sync after open: %v", err)
	}
}

func TestPgStore_AssertedRoster_StaysUnverified(t *testing.T) {
	s := store.NewPgStore(openTestPool(t))
	ctx := tenantCtx("tenant-a")
	r := proposedResolution(t, s, ctx, "le-us")
	res, err := s.OpenVoting(ctx, r.ResolutionID, []string{"d1", "d2"}, 1, "2026-06-30")
	if err != nil || res.Lifecycle.RosterVerification != domain.MarkerUnverified || res.Lifecycle.RosterSnapshotID != nil {
		t.Fatalf("asserted roster must stay UNVERIFIED with no snapshot: %v %+v", err, res.Lifecycle)
	}
	ev, _ := s.GetResolutionEvidence(ctx, r.ResolutionID)
	if ev.Verification.VoterPopulation != domain.MarkerUnverified {
		t.Fatalf("evidence marker: %q", ev.Verification.VoterPopulation)
	}
}

func TestPgStore_NotCheckedSnapshot_CannotOpenVoting(t *testing.T) {
	s := store.NewPgStore(openTestPool(t))
	ctx := tenantCtx("tenant-a")
	r := proposedResolution(t, s, ctx, "le-us")
	failed := &domain.RosterSnapshot{Status: domain.RosterStatusNotChecked, Include: []string{"DIRECTORS"}, AsOf: "2026-06-30",
		FetchedBy: "syncer-1", FailureReason: "register unavailable"}
	if err := s.RecordRosterSnapshot(ctx, r.ResolutionID, failed); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OpenVotingFromSnapshot(ctx, r.ResolutionID, failed.SnapshotID, 1); !errors.Is(err, domain.ErrRosterSnapshotUnusable) {
		t.Fatalf("NOT_CHECKED snapshot opened voting: %v", err)
	}
	got, _ := s.GetResolution(ctx, r.ResolutionID)
	if got.Status != domain.ResolutionStatusProposed {
		t.Fatalf("resolution must stay PROPOSED, got %s", got.Status)
	}
	// A NOT_CHECKED row with entries, or a REGISTER row with no hashes, is refused by the schema itself.
	bad := &domain.RosterSnapshot{Status: domain.RosterStatusRegister, Include: []string{"DIRECTORS"}, AsOf: "2026-06-30", FetchedBy: "x"}
	if err := s.RecordRosterSnapshot(ctx, r.ResolutionID, bad); err == nil {
		t.Fatal("a REGISTER snapshot without provenance hashes was stored")
	}
}

func TestPgStore_Snapshot_Unusable_WrongEntityMissingStaleAndWrongTenant(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctxA := tenantCtx("tenant-a")
	r := proposedResolution(t, s, ctxA, "le-us")
	other := proposedResolution(t, s, ctxA, "le-uk")

	snap := registerSnap("2026-06-30", "p-1")
	if err := s.RecordRosterSnapshot(ctxA, r.ResolutionID, snap); err != nil {
		t.Fatal(err)
	}

	// Another resolution cannot borrow it (not found for that resolution, even for the same tenant).
	if _, err := s.OpenVotingFromSnapshot(ctxA, other.ResolutionID, snap.SnapshotID, 1); !errors.Is(err, domain.ErrRosterSnapshotNotFound) {
		t.Fatalf("cross-resolution use: %v", err)
	}
	// Malformed and unknown ids.
	for _, id := range []string{"not-a-uuid", "00000000-0000-0000-0000-000000000000"} {
		if _, err := s.OpenVotingFromSnapshot(ctxA, r.ResolutionID, id, 1); !errors.Is(err, domain.ErrRosterSnapshotNotFound) {
			t.Fatalf("id %q: %v", id, err)
		}
	}
	// Another tenant sees neither the resolution nor the snapshot.
	ctxB := tenantCtx("tenant-b")
	if _, err := s.ListRosterSnapshots(ctxB, r.ResolutionID); !errors.Is(err, domain.ErrResolutionNotFound) {
		t.Fatalf("tenant isolation (list): %v", err)
	}
	rlsProbe(t, pool, "tenant-b", 0)
	rlsProbe(t, pool, "tenant-a", 1)

	// Stale: fetched_at is immutable (append-only), so age the row by writing a stale one directly.
	scopedWrite(t, pool, "tenant-a", func(tx pgx.Tx) {
		old := time.Now().Add(-domain.MaxRosterSnapshotAge - time.Hour)
		if _, err := tx.Exec(context.Background(), `
			INSERT INTO board_resolution_roster_snapshots (snapshot_id, tenant_id, resolution_id, legal_entity_id, status, include_sources,
			  as_of, fetched_at, fetched_by, source_hash, roster_hash, entries)
			VALUES ('11111111-1111-1111-1111-111111111111','tenant-a',$1,'le-us','REGISTER','{DIRECTORS}','2026-06-30',$2,'x','h','h',
			  '[{"voter_id":"p-1","capacity":"DIRECTOR"}]')`, r.ResolutionID, old); err != nil {
			t.Fatal(err)
		}
	})
	if _, err := s.OpenVotingFromSnapshot(ctxA, r.ResolutionID, "11111111-1111-1111-1111-111111111111", 1); !errors.Is(err, domain.ErrRosterSnapshotUnusable) {
		t.Fatalf("stale snapshot: %v", err)
	}
	// A snapshot recorded against a different entity than the resolution's is unusable.
	scopedWrite(t, pool, "tenant-a", func(tx pgx.Tx) {
		if _, err := tx.Exec(context.Background(), `
			INSERT INTO board_resolution_roster_snapshots (snapshot_id, tenant_id, resolution_id, legal_entity_id, status, include_sources,
			  as_of, fetched_by, source_hash, roster_hash, entries)
			VALUES ('22222222-2222-2222-2222-222222222222','tenant-a',$1,'le-OTHER','REGISTER','{DIRECTORS}','2026-06-30','x','h','h',
			  '[{"voter_id":"p-1","capacity":"DIRECTOR"}]')`, r.ResolutionID); err != nil {
			t.Fatal(err)
		}
	})
	if _, err := s.OpenVotingFromSnapshot(ctxA, r.ResolutionID, "22222222-2222-2222-2222-222222222222", 1); !errors.Is(err, domain.ErrRosterSnapshotUnusable) {
		t.Fatalf("wrong-entity snapshot: %v", err)
	}
	// Threshold above the register roster is refused and the resolution stays PROPOSED.
	if _, err := s.OpenVotingFromSnapshot(ctxA, r.ResolutionID, snap.SnapshotID, 5); !errors.Is(err, domain.ErrInvalidQuorumThreshold) {
		t.Fatalf("threshold: %v", err)
	}
	got, _ := s.GetResolution(ctxA, r.ResolutionID)
	if got.Status != domain.ResolutionStatusProposed {
		t.Fatalf("failed open must not transition: %s", got.Status)
	}
}

func TestPgStore_RosterSnapshots_AreAppendOnly(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	r := proposedResolution(t, s, ctx, "le-us")
	snap := registerSnap("2026-06-30", "p-1")
	if err := s.RecordRosterSnapshot(ctx, r.ResolutionID, snap); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`UPDATE board_resolution_roster_snapshots SET entries = '[]'`,
		`DELETE FROM board_resolution_roster_snapshots`,
	} {
		var execErr error
		func() {
			tx, err := pool.Begin(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			_, _ = tx.Exec(context.Background(), "SELECT set_config('app.tenant_id', 'tenant-a', true)")
			_, execErr = tx.Exec(context.Background(), stmt)
		}()
		if execErr == nil || !strings.Contains(execErr.Error(), "append-only") {
			t.Fatalf("%s was not refused as append-only: %v", stmt, execErr)
		}
	}
}

// rlsProbe counts the snapshots visible to an ordinary (non-superuser, non-owner) role under the given tenant scope.
// The suite's own connection is a superuser, which bypasses row-level security whatever FORCE says, so the policy is
// exercised through SET LOCAL ROLE on a role that is subject to it.
func rlsProbe(t *testing.T, pool *pgxpool.Pool, tenantID string, want int) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, stmt := range []string{
		`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname='board_rls_probe_test') THEN CREATE ROLE board_rls_probe_test NOLOGIN; END IF; END $$`,
		`GRANT SELECT ON board_resolution_roster_snapshots TO board_rls_probe_test`,
		`SET LOCAL ROLE board_rls_probe_test`,
	} {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM board_resolution_roster_snapshots`).Scan(&n); err != nil || n != want {
		t.Fatalf("tenant %s sees %d snapshots under RLS, want %d (%v)", tenantID, n, want, err)
	}
}
