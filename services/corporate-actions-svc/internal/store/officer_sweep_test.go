package store_test

import (
	"context"
	"testing"
	"time"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

func TestOfficerSweep_AnnouncesAnEndedTermOnceAndChangesNoStatus(t *testing.T) {
	f := newOfficerFixture(t)
	day := func(v string) time.Time { d, _ := time.Parse("2006-01-02", v); return d }

	ended := f.appoint(t, f.propose(t, "alice", domain.OfficeDirector, "Director", "2026-01-01", "2026-06-30"))
	open := f.appoint(t, f.propose(t, "bob", domain.OfficeDirector, "Director", "2026-01-01", ""))
	future := f.appoint(t, f.propose(t, "carol", domain.OfficeDirector, "Director", "2026-01-01", "2027-06-30"))
	proposed := f.propose(t, "dave", domain.OfficeDirector, "Director", "2026-01-01", "2026-06-30")

	due, err := f.s.ListTermsDue(context.Background(), day("2026-06-29"), 100)
	if err != nil || len(due) != 0 {
		t.Fatalf("before the term ends: %v %v", due, err)
	}
	due, err = f.s.ListTermsDue(context.Background(), day("2026-07-05"), 100)
	if err != nil || len(due) != 1 || due[0].AppointmentID != ended.AppointmentID {
		t.Fatalf("after the term ends: %+v %v; want only %s (not open-ended %s, future %s, unappointed %s)",
			due, err, ended.AppointmentID, open.AppointmentID, future.AppointmentID, proposed.AppointmentID)
	}
	if a, err := f.s.TermDueAppointment(context.Background(), due[0], day("2026-07-05")); err != nil || a == nil {
		t.Fatalf("still due: %v %v", a, err)
	}
	ok, err := f.s.RecordTermNotice(context.Background(), due[0], day("2026-07-05"))
	if err != nil || !ok {
		t.Fatalf("record notice: %v %v", ok, err)
	}
	if ok, _ := f.s.RecordTermNotice(context.Background(), due[0], day("2026-07-05")); ok {
		t.Fatalf("the notice was recorded twice")
	}
	if due, _ := f.s.ListTermsDue(context.Background(), day("2026-07-06"), 100); len(due) != 0 {
		t.Fatalf("an announced appointment is still due: %+v", due)
	}
	if got, _ := f.s.GetAppointment(f.ctx, ended.AppointmentID); got.Status != domain.OfficerAppointed {
		t.Fatalf("the sweep changed the stored status to %s", got.Status)
	}
	// resigned before the sweep got to it: no longer due
	late := f.appoint(t, f.propose(t, "erin", domain.OfficeDirector, "Director", "2026-01-01", "2026-06-30"))
	if _, err := f.s.RecordResignation(f.ctx, late.AppointmentID, "secretary", domain.RecordResignationRequest{ResignedOn: "2026-03-01", EvidenceRef: "letter"}); err != nil {
		t.Fatal(err)
	}
	if due, _ := f.s.ListTermsDue(context.Background(), day("2026-07-06"), 100); len(due) != 0 {
		t.Fatalf("a resigned officer is due a term notice: %+v", due)
	}
	_ = store.OfficerSweepActor
}
