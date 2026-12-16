package officersweep

import (
	"context"
	"errors"
	"testing"
	"time"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

type endingStore struct {
	fakeStore
	ending []store.TermDue
	seen   map[string]bool
}

func (e *endingStore) ListTermsEnding(context.Context, time.Time, int) ([]store.TermDue, error) {
	var out []store.TermDue
	for _, d := range e.ending {
		if !e.seen[d.AppointmentID] {
			out = append(out, d)
		}
	}
	return out, nil
}
func (e *endingStore) TermEndingAppointment(_ context.Context, d store.TermDue, _ time.Time) (*domain.OfficerAppointment, int, error) {
	return &domain.OfficerAppointment{AppointmentID: d.AppointmentID, TenantID: d.TenantID, TermEnd: "2026-06-30"}, 30, nil
}
func (e *endingStore) RecordTermEndingNotice(_ context.Context, d store.TermDue, _ time.Time) (bool, error) {
	*e.log = append(*e.log, "record-ending:"+d.AppointmentID)
	e.seen[d.AppointmentID] = true
	return true, nil
}

func TestSweep_TermEndingPublishesItsOwnEventBeforeItRecords(t *testing.T) {
	var log []string
	st := &endingStore{fakeStore: fakeStore{log: &log, noted: map[string]bool{}}, ending: []store.TermDue{{TenantID: "t", AppointmentID: "o1"}}, seen: map[string]bool{}}
	s := New(st, &fakePub{log: &log}, nil)
	if n := s.SweepOnce(context.Background()); n != 1 {
		t.Fatalf("announced %d, want 1", n)
	}
	if len(log) != 2 || log[0] != "publish:office_appointment.term_ending:o1" || log[1] != "record-ending:o1" {
		t.Fatalf("order %v, want the term_ending event then its record", log)
	}
	if n := s.SweepOnce(context.Background()); n != 0 {
		t.Fatalf("repeated: %d", n)
	}

	var log2 []string
	st2 := &endingStore{fakeStore: fakeStore{log: &log2, noted: map[string]bool{}}, ending: []store.TermDue{{TenantID: "t", AppointmentID: "o2"}}, seen: map[string]bool{}}
	if n := New(st2, &fakePub{log: &log2, err: errors.New("broker down")}, nil).SweepOnce(context.Background()); n != 0 || len(log2) != 0 {
		t.Fatalf("a failed publish was recorded: n=%d %v", n, log2)
	}
}
