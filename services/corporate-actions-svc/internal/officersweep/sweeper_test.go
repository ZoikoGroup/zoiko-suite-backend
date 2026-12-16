package officersweep

import (
	"context"
	"errors"
	"testing"
	"time"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/events"
	"zoiko.io/corporate-actions-svc/internal/store"
)

type fakeStore struct {
	due   []store.TermDue
	log   *[]string
	noted map[string]bool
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
func (f *fakeStore) RecordTermNotice(_ context.Context, d store.TermDue, _ time.Time) (bool, error) {
	*f.log = append(*f.log, "record:"+d.AppointmentID)
	f.noted[d.AppointmentID] = true
	return true, nil
}

type fakePub struct {
	log *[]string
	err error
}

func (p *fakePub) Publish(_ context.Context, params events.PublishParams) error {
	if p.err != nil {
		return p.err
	}
	*p.log = append(*p.log, "publish:"+params.EventType+":"+params.ActionID)
	return nil
}

func TestSweep_PublishesBeforeItRecordsAndStopsOnAFailedPublish(t *testing.T) {
	var log []string
	st := &fakeStore{due: []store.TermDue{{TenantID: "t", AppointmentID: "o1"}}, log: &log, noted: map[string]bool{}}
	pub := &fakePub{log: &log}
	s := New(st, pub, nil)
	if n := s.SweepOnce(context.Background()); n != 1 {
		t.Fatalf("announced %d, want 1", n)
	}
	want := []string{"publish:office_appointment.term_expired:o1", "record:o1"}
	if len(log) != 2 || log[0] != want[0] || log[1] != want[1] {
		t.Fatalf("order %v, want publish then record", log)
	}
	if n := s.SweepOnce(context.Background()); n != 0 {
		t.Fatalf("an announced appointment was announced again: %d", n)
	}

	var log2 []string
	st2 := &fakeStore{due: []store.TermDue{{TenantID: "t", AppointmentID: "o2"}}, log: &log2, noted: map[string]bool{}}
	failing := New(st2, &fakePub{log: &log2, err: errors.New("broker down")}, nil)
	if n := failing.SweepOnce(context.Background()); n != 0 || len(log2) != 0 {
		t.Fatalf("a failed publish was recorded as announced: n=%d log=%v", n, log2)
	}
}
