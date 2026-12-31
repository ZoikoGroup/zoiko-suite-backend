package officersweep

import (
	"context"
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
func (e *endingStore) RecordTermEndingNotice(ctx context.Context, d store.TermDue, _ time.Time) (bool, error) {
	for _, ev := range store.Drafts(ctx, nil) {
		*e.log = append(*e.log, "event:"+ev.EventType+":"+ev.AggregateID)
		if p, ok := ev.Payload.(map[string]interface{}); !ok || p["lead_days"] != 30 || p["lead_source"] != "PROFILE" {
			*e.log = append(*e.log, "bad-payload")
		}
	}
	*e.log = append(*e.log, "record-ending:"+d.AppointmentID)
	e.seen[d.AppointmentID] = true
	return true, nil
}

func TestSweep_TermEndingRaisesItsOwnEventWithItsRecord(t *testing.T) {
	var log []string
	st := &endingStore{fakeStore: fakeStore{log: &log, noted: map[string]bool{}}, ending: []store.TermDue{{TenantID: "t", AppointmentID: "o1"}}, seen: map[string]bool{}}
	s := New(st, nil)
	if n := s.SweepOnce(context.Background()); n != 1 {
		t.Fatalf("announced %d, want 1", n)
	}
	if len(log) != 2 || log[0] != "event:office_appointment.term_ending:o1" || log[1] != "record-ending:o1" {
		t.Fatalf("log %v, want the term_ending event (with its lead) written with its record", log)
	}
	if n := s.SweepOnce(context.Background()); n != 0 {
		t.Fatalf("repeated: %d", n)
	}
}
