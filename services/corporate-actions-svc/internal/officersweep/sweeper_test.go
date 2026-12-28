package officersweep

import (
	"context"
	"errors"
	"testing"
	"time"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// fakeStore stands in for the Postgres store. Like it, RecordTermNotice writes the events the caller attached to ctx
// together with the notice, and writes none when it records nothing.
type fakeStore struct {
	due    []store.TermDue
	log    *[]string
	noted  map[string]bool
	failOn string // appointment whose record fails
}

func (f *fakeStore) ListTermsDue(context.Context, time.Time, int) ([]store.TermDue, error) {
	var out []store.TermDue
	for _, d := range f.due {
		if !f.noted[d.AppointmentID] {
			out = append(out, d)
		}
	}
	return out, nil
}
func (f *fakeStore) TermDueAppointment(_ context.Context, d store.TermDue, _ time.Time) (*domain.OfficerAppointment, error) {
	return &domain.OfficerAppointment{AppointmentID: d.AppointmentID, TenantID: d.TenantID, TermEnd: "2026-06-30"}, nil
}
func (f *fakeStore) ListTermsEnding(context.Context, time.Time, int) ([]store.TermDue, error) {
	return nil, nil
}
func (f *fakeStore) TermEndingAppointment(context.Context, store.TermDue, time.Time) (*domain.OfficerAppointment, int, error) {
	return nil, 0, nil
}
func (f *fakeStore) RecordTermEndingNotice(context.Context, store.TermDue, time.Time) (bool, error) {
	return false, nil
}
func (f *fakeStore) RecordTermNotice(ctx context.Context, d store.TermDue, _ time.Time) (bool, error) {
	if f.failOn == d.AppointmentID {
		return false, errors.New("database down")
	}
	for _, e := range store.Drafts(ctx, nil) {
		*f.log = append(*f.log, "event:"+e.EventType+":"+e.AggregateID)
	}
	*f.log = append(*f.log, "record:"+d.AppointmentID)
	f.noted[d.AppointmentID] = true
	return true, nil
}

func TestSweep_AttachesItsEventToTheRecordAndAnnouncesOnce(t *testing.T) {
	var log []string
	st := &fakeStore{due: []store.TermDue{{TenantID: "t", AppointmentID: "o1"}}, log: &log, noted: map[string]bool{}}
	s := New(st, nil)
	if n := s.SweepOnce(context.Background()); n != 1 {
		t.Fatalf("announced %d, want 1", n)
	}
	want := []string{"event:office_appointment.term_expired:o1", "record:o1"}
	if len(log) != 2 || log[0] != want[0] || log[1] != want[1] {
		t.Fatalf("log %v, want the event written with its record", log)
	}
	if n := s.SweepOnce(context.Background()); n != 0 {
		t.Fatalf("an announced appointment was announced again: %d", n)
	}
}

// A record that fails is not counted as announced, and its event is not written: the store writes both or neither.
func TestSweep_AFailedRecordIsNotAnnounced(t *testing.T) {
	var log []string
	st := &fakeStore{due: []store.TermDue{{TenantID: "t", AppointmentID: "o2"}}, log: &log, noted: map[string]bool{}, failOn: "o2"}
	if n := New(st, nil).SweepOnce(context.Background()); n != 0 || len(log) != 0 {
		t.Fatalf("a failed record was counted as announced: n=%d log=%v", n, log)
	}
}

// Every event of one run carries that run's own system correlation id; the next run gets a different one.
func TestSweep_EventsOfOneRunShareASystemCorrelationID_RunsDiffer(t *testing.T) {
	var log []string
	st := &fakeStore{due: []store.TermDue{{TenantID: "t", AppointmentID: "o1"}, {TenantID: "t", AppointmentID: "o2"}}, log: &log, noted: map[string]bool{}}
	ctxs := &corrStore{fakeStore: st}
	s := New(ctxs, nil)
	s.SweepOnce(context.Background())
	if len(ctxs.ids) != 2 || ctxs.ids[0] == "" || ctxs.ids[0] != ctxs.ids[1] {
		t.Fatalf("one run must share one non-empty id: %v", ctxs.ids)
	}
	first := ctxs.ids[0]
	st.noted = map[string]bool{}
	ctxs.ids = nil
	s.SweepOnce(context.Background())
	if len(ctxs.ids) != 2 || ctxs.ids[0] == first {
		t.Fatalf("a new run must have a new id: %v (first %s)", ctxs.ids, first)
	}
}

type corrStore struct {
	*fakeStore
	ids []string
}

func (c *corrStore) RecordTermNotice(ctx context.Context, d store.TermDue, now time.Time) (bool, error) {
	for _, e := range store.Drafts(ctx, nil) {
		if e.ActorID != store.OfficerSweepActor {
			continue
		}
		c.ids = append(c.ids, e.CorrelationID)
	}
	return c.fakeStore.RecordTermNotice(ctx, d, now)
}
