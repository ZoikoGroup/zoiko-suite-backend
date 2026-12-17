package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/jackc/pgx/v5"

	"zoiko.io/board-resolutions-svc/internal/domain"
	"zoiko.io/board-resolutions-svc/internal/store"
)

func withExpected(ctx context.Context, v int64) context.Context {
	return domain.WithExpectedVersion(ctx, v)
}

func requireConflict(t *testing.T, err error, expected, current int64) {
	t.Helper()
	var vc *domain.VersionConflictError
	if !errors.As(err, &vc) || vc.Expected != expected || vc.Current != current {
		t.Fatalf("want version conflict expected=%d current=%d, got %v", expected, current, err)
	}
}

func TestRowVersion_Resolution_StartsAtOne_AndEveryUpdateBumpsIt(t *testing.T) {
	s := store.NewPgStore(openTestPool(t))
	ctx := tenantCtx("tenant-a")
	r := newResolution("le-us", "drafter-1")
	r.Status = domain.ResolutionStatusDraft
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetResolution(ctx, r.ResolutionID)
	if got.RowVersion != 1 || r.RowVersion != 1 {
		t.Fatalf("new resolution row_version = %d / %d, want 1", got.RowVersion, r.RowVersion)
	}
	p, err := s.ProposeResolution(ctx, r.ResolutionID, "drafter-1")
	if err != nil || p.RowVersion != 2 {
		t.Fatalf("propose: %v row_version %v, want 2", err, p)
	}
	// Amend changes text_version AND row_version; the two are independent counters.
	a, _, err := s.AmendResolutionText(ctx, r.ResolutionID, "drafter-1", domain.AmendTextRequest{Content: "new text", Reason: "fix"})
	if err != nil || a.RowVersion != 3 || a.Lifecycle.TextVersion != 2 {
		t.Fatalf("amend: %v %+v", err, a)
	}
	o, err := s.OpenVoting(ctx, r.ResolutionID, []string{"d1", "d2"}, 2, "")
	if err != nil || o.RowVersion != 4 {
		t.Fatalf("open voting: %v %+v", err, o)
	}
	fromDB, _ := s.GetResolution(ctx, r.ResolutionID)
	if fromDB.RowVersion != 4 {
		t.Fatalf("stored row_version %d, want 4", fromDB.RowVersion)
	}
}

func TestRowVersion_Resolution_MatchMismatchAbsent(t *testing.T) {
	s := store.NewPgStore(openTestPool(t))
	ctx := tenantCtx("tenant-a")
	r := newResolution("le-us", "drafter-1")
	r.Status = domain.ResolutionStatusDraft
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatal(err)
	}

	// mismatch: refused, nothing changed (status, row_version)
	_, err := s.ProposeResolution(withExpected(ctx, 5), r.ResolutionID, "drafter-1")
	requireConflict(t, err, 5, 1)
	got, _ := s.GetResolution(ctx, r.ResolutionID)
	if got.Status != domain.ResolutionStatusDraft || got.RowVersion != 1 {
		t.Fatalf("a refused command changed the row: %+v", got)
	}
	// mismatch is reported before the state check: expected wrong AND wrong state still says version_conflict
	if _, err := s.ArchiveResolution(withExpected(ctx, 9), r.ResolutionID, "x", domain.ArchiveRequest{Reason: "r"}); err == nil {
		t.Fatal("archive of a draft succeeded")
	} else {
		requireConflict(t, err, 9, 1)
	}

	// match
	p, err := s.ProposeResolution(withExpected(ctx, 1), r.ResolutionID, "drafter-1")
	if err != nil || p.RowVersion != 2 {
		t.Fatalf("matching propose: %v %+v", err, p)
	}
	// the stale caller is now refused
	_, _, err = s.AmendResolutionText(withExpected(ctx, 1), r.ResolutionID, "drafter-1", domain.AmendTextRequest{Content: "x", Reason: "r"})
	requireConflict(t, err, 1, 2)

	// absent: exactly as before
	if _, _, err := s.AmendResolutionText(ctx, r.ResolutionID, "drafter-1", domain.AmendTextRequest{Content: "x", Reason: "r"}); err != nil {
		t.Fatalf("absent expected version must not be checked: %v", err)
	}
}

func TestRowVersion_Resolution_CloseSupersedeExecuteArchiveAndMinutes_AreGuarded(t *testing.T) {
	s := store.NewPgStore(openTestPool(t))
	ctx := tenantCtx("tenant-a")
	r := newResolution("le-us", "drafter-1")
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatal(err)
	}
	o, err := s.OpenVoting(withExpected(ctx, 1), r.ResolutionID, []string{"d1", "d2"}, 2, "")
	if err != nil || o.RowVersion != 2 {
		t.Fatalf("open: %v %+v", err, o)
	}
	for _, d := range []string{"d1", "d2"} {
		if _, err := s.CastVote(ctx, r.ResolutionID, d, domain.VoteFor, d, false); err != nil {
			t.Fatal(err)
		}
	}
	cur, _ := s.GetResolution(ctx, r.ResolutionID) // quorum_met_at update bumped it
	if cur.RowVersion <= 2 {
		t.Fatalf("a quorum-reaching vote should have bumped row_version, got %d", cur.RowVersion)
	}
	_, err = s.CloseVoting(withExpected(ctx, 2), r.ResolutionID, "chair-1", &domain.CloseVotingRequest{})
	requireConflict(t, err, 2, cur.RowVersion)
	c, err := s.CloseVoting(withExpected(ctx, cur.RowVersion), r.ResolutionID, "chair-1", &domain.CloseVotingRequest{})
	if err != nil || c.Status != domain.ResolutionStatusPassed || c.RowVersion != cur.RowVersion+1 {
		t.Fatalf("close: %v %+v", err, c)
	}
	v := c.RowVersion
	_, err = s.ApproveMinutes(withExpected(ctx, v+1), r.ResolutionID, "sec-1", domain.ApproveMinutesRequest{MinutesDocumentVaultID: "doc"})
	requireConflict(t, err, v+1, v)
	_, err = s.ExecuteResolution(withExpected(ctx, v-1), r.ResolutionID, "signer", domain.ExecuteResolutionRequest{ExecutionDocumentVaultID: "doc"})
	requireConflict(t, err, v-1, v)
	m, err := s.ApproveMinutes(withExpected(ctx, v), r.ResolutionID, "sec-1", domain.ApproveMinutesRequest{MinutesDocumentVaultID: "doc"})
	if err != nil || m.RowVersion != v+1 {
		t.Fatalf("minutes: %v %+v", err, m)
	}
	e, err := s.ExecuteResolution(withExpected(ctx, v+1), r.ResolutionID, "signer", domain.ExecuteResolutionRequest{ExecutionDocumentVaultID: "doc"})
	if err != nil || e.RowVersion != v+2 {
		t.Fatalf("execute: %v %+v", err, e)
	}
	_, err = s.ArchiveResolution(withExpected(ctx, v), r.ResolutionID, "x", domain.ArchiveRequest{Reason: "done"})
	requireConflict(t, err, v, v+2)
	a, err := s.ArchiveResolution(withExpected(ctx, v+2), r.ResolutionID, "x", domain.ArchiveRequest{Reason: "done"})
	if err != nil || a.RowVersion != v+3 {
		t.Fatalf("archive: %v %+v", err, a)
	}

	// supersede guard on a second resolution
	other := passedResolution(t, s, ctx)
	cur2, _ := s.GetResolution(ctx, other.ResolutionID)
	_, err = s.SupersedeResolution(withExpected(ctx, cur2.RowVersion+3), other.ResolutionID, &domain.SupersedeResolutionRequest{SupersededBy: "nope"})
	requireConflict(t, err, cur2.RowVersion+3, cur2.RowVersion)
}

func TestRowVersion_Meeting_TransitionGuard(t *testing.T) {
	s := store.NewPgStore(openTestPool(t))
	ctx := tenantCtx("tenant-a")
	m := newMeeting("le-us", "sec-1")
	if err := s.CreateMeeting(ctx, m); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetMeeting(ctx, m.MeetingID); got.RowVersion != 1 || m.RowVersion != 1 {
		t.Fatalf("new meeting row_version %d", got.RowVersion)
	}
	_, err := s.TransitionMeeting(withExpected(ctx, 2), m.MeetingID, domain.MeetingActionStart, "sec-1", domain.MeetingTransitionRequest{})
	requireConflict(t, err, 2, 1)
	got, _ := s.GetMeeting(ctx, m.MeetingID)
	if got.Status != domain.MeetingStatusScheduled || got.RowVersion != 1 {
		t.Fatalf("refused transition changed the meeting: %+v", got)
	}
	ts, _ := s.ListMeetingTransitions(ctx, m.MeetingID)
	if len(ts) != 0 {
		t.Fatalf("refused transition wrote history: %v", ts)
	}
	started, err := s.TransitionMeeting(withExpected(ctx, 1), m.MeetingID, domain.MeetingActionStart, "sec-1", domain.MeetingTransitionRequest{})
	if err != nil || started.RowVersion != 2 {
		t.Fatalf("matching transition: %v %+v", err, started)
	}
	adj, err := s.TransitionMeeting(ctx, m.MeetingID, domain.MeetingActionAdjourn, "sec-1", domain.MeetingTransitionRequest{})
	if err != nil || adj.RowVersion != 3 {
		t.Fatalf("absent expected version: %v %+v", err, adj)
	}
	list, _ := s.ListMeetings(ctx, domain.MeetingFilter{Limit: 10})
	if len(list) != 1 || list[0].RowVersion != 3 {
		t.Fatalf("list does not carry row_version: %+v", list)
	}
}

func TestRowVersion_Migration_DownUpRoundTrip_KeepsRLSAndImmutability(t *testing.T) {
	pool := openTestPool(t)
	ctx := context.Background()
	_, filename, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(filename), "../../deployments/migrations")
	run := func(name string) {
		sql, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	colCount := func() int {
		var n int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE column_name='row_version' AND table_name IN ('board_meetings','board_resolutions')`).Scan(&n)
		return n
	}
	trigCount := func() int {
		var n int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname IN ('trg_board_meetings_row_version','trg_board_resolutions_row_version') AND NOT tgisinternal`).Scan(&n)
		return n
	}
	if colCount() != 2 || trigCount() != 2 {
		t.Fatalf("after up: columns %d triggers %d", colCount(), trigCount())
	}
	run("000007_row_version.down.sql")
	if colCount() != 0 || trigCount() != 0 {
		t.Fatalf("after down: columns %d triggers %d", colCount(), trigCount())
	}
	var existing int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname IN ('trg_board_resolutions_text_lock','trg_board_meeting_transitions_guard','trg_board_resolution_text_versions_guard') AND NOT tgisinternal`).Scan(&existing)
	if existing != 3 {
		t.Fatalf("down removed other triggers: %d of 3 left", existing)
	}
	run("000007_row_version.down.sql") // idempotent
	run("000007_row_version.up.sql")
	run("000007_row_version.up.sql") // idempotent
	if colCount() != 2 || trigCount() != 2 {
		t.Fatalf("after re-up: columns %d triggers %d", colCount(), trigCount())
	}

	// RLS is still forced on both aggregates, and tenants still cannot see each other's rows.
	for _, tbl := range []string{"board_meetings", "board_resolutions"} {
		var on, force bool
		if err := pool.QueryRow(ctx, `SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE relname=$1`, tbl).Scan(&on, &force); err != nil || !on || !force {
			t.Fatalf("%s RLS enabled=%v forced=%v err=%v", tbl, on, force, err)
		}
	}
	s := store.NewPgStore(pool)
	r := newResolution("le-us", "drafter-1")
	if err := s.CreateResolution(tenantCtx("tenant-a"), r); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetResolution(tenantCtx("tenant-b"), r.ResolutionID); !errors.Is(err, domain.ErrResolutionNotFound) {
		t.Fatalf("tenant-b read tenant-a's resolution: %v", err)
	}
	// the text-lock trigger still bites, and the append-only guard still bites
	scoped(t, pool, "tenant-a", func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `DELETE FROM board_resolution_text_versions WHERE resolution_id=$1`, r.ResolutionID); err == nil {
			t.Fatal("append-only guard on text versions no longer fires")
		}
	})
}
