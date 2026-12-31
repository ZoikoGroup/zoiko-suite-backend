package store_test

import (
	"context"
	"errors"
	"testing"

	"zoiko.io/board-resolutions-svc/internal/domain"
	"zoiko.io/board-resolutions-svc/internal/store"
)

func newScheduled(t *testing.T, s *store.PgStore, tenant string) *domain.BoardMeeting {
	t.Helper()
	m := newMeeting("le-us", "secretary-1")
	if err := s.CreateMeeting(tenantCtx(tenant), m); err != nil {
		t.Fatalf("create meeting: %v", err)
	}
	return m
}

func TestMeetingTransition_FullPathWritesHistory(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	m := newScheduled(t, s, "tenant-a")

	steps := []struct {
		a    domain.MeetingAction
		req  domain.MeetingTransitionRequest
		want domain.MeetingStatus
	}{
		{domain.MeetingActionStart, domain.MeetingTransitionRequest{}, domain.MeetingStatusInProgress},
		{domain.MeetingActionAdjourn, domain.MeetingTransitionRequest{Reason: "lunch"}, domain.MeetingStatusAdjourned},
		{domain.MeetingActionResume, domain.MeetingTransitionRequest{}, domain.MeetingStatusInProgress},
		{domain.MeetingActionComplete, domain.MeetingTransitionRequest{MinutesSummary: "budget approved"}, domain.MeetingStatusCompleted},
	}
	for _, st := range steps {
		got, err := s.TransitionMeeting(ctx, m.MeetingID, st.a, "chair-1", st.req)
		if err != nil {
			t.Fatalf("%s: %v", st.a, err)
		}
		if got.Status != st.want {
			t.Fatalf("%s: status %s, want %s", st.a, got.Status, st.want)
		}
	}
	got, _ := s.GetMeeting(ctx, m.MeetingID)
	if got.MinutesSummary != "budget approved" {
		t.Fatalf("minutes not stored: %q", got.MinutesSummary)
	}
	hist, err := s.ListMeetingTransitions(ctx, m.MeetingID)
	if err != nil || len(hist) != 4 {
		t.Fatalf("history %v err %v, want 4 rows", hist, err)
	}
	if hist[0].FromStatus != domain.MeetingStatusScheduled || hist[3].ToStatus != domain.MeetingStatusCompleted || hist[1].Reason != "lunch" || hist[0].ActorID != "chair-1" {
		t.Fatalf("history content wrong: %+v", hist)
	}
}

func TestMeetingTransition_IllegalAndTerminalRefused(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	m := newScheduled(t, s, "tenant-a")

	if _, err := s.TransitionMeeting(ctx, m.MeetingID, domain.MeetingActionComplete, "p", domain.MeetingTransitionRequest{}); !errors.Is(err, domain.ErrMeetingTransitionNotAllowed) {
		t.Fatalf("complete before start: %v", err)
	}
	if _, err := s.TransitionMeeting(ctx, m.MeetingID, domain.MeetingActionCancel, "p", domain.MeetingTransitionRequest{}); !errors.Is(err, domain.ErrMeetingReasonRequired) {
		t.Fatalf("cancel without reason: %v", err)
	}
	if _, err := s.TransitionMeeting(ctx, m.MeetingID, domain.MeetingActionCancel, "p", domain.MeetingTransitionRequest{Reason: "chair away"}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	for _, a := range []domain.MeetingAction{domain.MeetingActionStart, domain.MeetingActionResume, domain.MeetingActionCancel} {
		if _, err := s.TransitionMeeting(ctx, m.MeetingID, a, "p", domain.MeetingTransitionRequest{Reason: "x"}); !errors.Is(err, domain.ErrMeetingTransitionNotAllowed) {
			t.Fatalf("%s on a cancelled meeting: %v", a, err)
		}
	}
	// the refused attempts wrote nothing
	hist, _ := s.ListMeetingTransitions(ctx, m.MeetingID)
	if len(hist) != 1 || hist[0].Reason != "chair away" {
		t.Fatalf("history after refusals: %+v", hist)
	}
}

func TestMeetingTransition_TenantScopedAndAppendOnly(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	m := newScheduled(t, s, "tenant-a")

	if _, err := s.TransitionMeeting(tenantCtx("tenant-b"), m.MeetingID, domain.MeetingActionStart, "p", domain.MeetingTransitionRequest{}); !errors.Is(err, domain.ErrMeetingNotFound) {
		t.Fatalf("cross-tenant start: %v", err)
	}
	if _, err := s.ListMeetingTransitions(tenantCtx("tenant-b"), m.MeetingID); !errors.Is(err, domain.ErrMeetingNotFound) {
		t.Fatalf("cross-tenant history: %v", err)
	}
	if _, err := s.TransitionMeeting(tenantCtx("tenant-a"), m.MeetingID, domain.MeetingActionStart, "p", domain.MeetingTransitionRequest{}); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(context.Background(), "SELECT set_config('app.tenant_id', 'tenant-a', true)"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `UPDATE board_meeting_transitions SET reason='x' WHERE meeting_id=$1`, m.MeetingID); err == nil {
		t.Fatal("history UPDATE was allowed")
	}

}

func TestMeetingTransition_ClosedMeetingTakesNoResolutions(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	m := newScheduled(t, s, "tenant-a")

	r := newResolution("le-us", "drafter-1")
	r.MeetingID = m.MeetingID
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatalf("resolution on a scheduled meeting: %v", err)
	}
	if _, err := s.TransitionMeeting(ctx, m.MeetingID, domain.MeetingActionCancel, "p", domain.MeetingTransitionRequest{Reason: "no quorum"}); err != nil {
		t.Fatal(err)
	}
	r2 := newResolution("le-us", "drafter-1")
	r2.MeetingID = m.MeetingID
	if err := s.CreateResolution(ctx, r2); !errors.Is(err, domain.ErrMeetingClosed) {
		t.Fatalf("resolution on a cancelled meeting: %v", err)
	}
}
