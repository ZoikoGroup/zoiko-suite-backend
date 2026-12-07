package escalation

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.uber.org/zap"

	"zoiko.io/workforce-console-svc/internal/domain"
	"zoiko.io/workforce-console-svc/internal/leavesource"
)

type fakeStore struct {
	cands   []domain.Action
	horizon int
	added   []domain.Notification
	seen    map[string]bool
	err     error
}

func (f *fakeStore) EscalationCandidates(_ context.Context, _ string, h, _ int) ([]domain.Action, error) {
	f.horizon = h
	return f.cands, f.err
}
func (f *fakeStore) EnqueueNotification(_ context.Context, n domain.Notification) (bool, error) {
	if f.seen == nil {
		f.seen = map[string]bool{}
	}
	if f.seen[n.Key] {
		return false, nil
	}
	f.seen[n.Key] = true
	f.added = append(f.added, n)
	return true, nil
}

type fakeLeave struct {
	status map[string]string
	err    map[string]error
}

func (f fakeLeave) Status(_ context.Context, _, _, id string) (string, error) {
	if e := f.err[id]; e != nil {
		return "", e
	}
	return f.status[id], nil
}

func at(day string) *time.Time {
	t, _ := time.Parse("2006-01-02", day)
	return &t
}

func act(id, start string) domain.Action {
	return domain.Action{ActionID: "act-" + id, TenantID: "T1", LegalEntityID: "E1", SourceRef: "req-" + id, DueAt: at(start), Timezone: "UTC", ActionType: domain.TypeLeave}
}

// 2026-12-07 is a Monday.
func sweeper(f *fakeStore, l fakeLeave) *Sweeper {
	return &Sweeper{Store: f, Leave: l, TenantID: "T1", Recipient: "hr-contact", WorkingDays: 2, Log: zap.NewNop(),
		Now: func() time.Time { return time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC) }}
}

func TestEscalatesOnlyWhatIsUndecidedAndWithinTwoWorkingDays(t *testing.T) {
	f := &fakeStore{cands: []domain.Action{
		act("soon", "2026-12-09"),    // Wed: 2 working days: escalate
		act("far", "2026-12-14"),     // next Monday: 5 working days: not yet
		act("decided", "2026-12-08"), // already approved in the leave service
		act("started", "2026-12-06"), // already started and still undecided: escalate
		act("gone", "2026-12-08"),    // the leave service has no such request
	}}
	l := fakeLeave{status: map[string]string{
		"req-soon": "SUBMITTED", "req-far": "SUBMITTED", "req-decided": "APPROVED", "req-started": "SUBMITTED", "req-gone": leavesource.NotFound,
	}}
	res, err := sweeper(f, l).Sweep(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Escalated != 2 || res.Decided != 2 || res.Considered != 4 {
		t.Fatalf("%+v", res)
	}
	keys := map[string]bool{}
	for _, n := range f.added {
		keys[n.Key] = true
		if n.RecipientPrincipalID != "hr-contact" || n.Kind != domain.NotifyLeaveEscalation {
			t.Fatalf("%+v", n)
		}
	}
	if !keys["leave-escalation:act-soon"] || !keys["leave-escalation:act-started"] || len(keys) != 2 {
		t.Fatalf("%v", keys)
	}
}

func TestARepeatedSweepAddsNothing(t *testing.T) {
	f := &fakeStore{cands: []domain.Action{act("soon", "2026-12-09")}}
	l := fakeLeave{status: map[string]string{"req-soon": "SUBMITTED"}}
	s := sweeper(f, l)
	if r, _ := s.Sweep(context.Background()); r.Escalated != 1 {
		t.Fatalf("%+v", r)
	}
	if r, _ := s.Sweep(context.Background()); r.Escalated != 0 || len(f.added) != 1 {
		t.Fatalf("a repeated sweep must not escalate again: %+v %d", r, len(f.added))
	}
}

// Unknown is neither escalated nor dismissed: it is looked at again next sweep.
func TestUnreadableLeaveStatusIsNotEscalatedAndNotLost(t *testing.T) {
	f := &fakeStore{cands: []domain.Action{act("soon", "2026-12-09")}}
	l := fakeLeave{err: map[string]error{"req-soon": errors.New("leave down")}}
	res, err := sweeper(f, l).Sweep(context.Background())
	if err != nil || res.Unreadable != 1 || res.Escalated != 0 || len(f.added) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestStoreFailureIsAnError(t *testing.T) {
	if _, err := sweeper(&fakeStore{err: errors.New("db")}, fakeLeave{}).Sweep(context.Background()); err == nil {
		t.Fatal("expected an error")
	}
}

func TestTheCandidateHorizonCoversTheWorkingDayRule(t *testing.T) {
	f := &fakeStore{}
	_, _ = sweeper(f, fakeLeave{}).Sweep(context.Background())
	// Two working days can span up to four calendar days (Thursday to Monday).
	if f.horizon < 4 {
		t.Fatalf("horizon %d would miss real cases", f.horizon)
	}
}
