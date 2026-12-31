package store_test

import (
	"context"
	"testing"
	"time"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/middleware"
)

func TestOfficerLead_ProfilesAreVersionedAndAppendOnly(t *testing.T) {
	f := newOfficerFixture(t)
	v1, err := f.s.SetOfficerLeadProfile(f.ctx, domain.SetOfficerLeadRequest{LegalEntityID: "le-1", TermNoticeLeadDays: 60, Reason: "board calendar"}, "secretary")
	if err != nil || v1.Version != 1 {
		t.Fatalf("v1: %+v %v", v1, err)
	}
	v2, err := f.s.SetOfficerLeadProfile(f.ctx, domain.SetOfficerLeadRequest{LegalEntityID: "le-1", TermNoticeLeadDays: 30, Reason: "shortened"}, "secretary")
	if err != nil || v2.Version != 2 {
		t.Fatalf("v2: %+v %v", v2, err)
	}
	if cur, _ := f.s.ListOfficerLeadProfiles(f.ctx, "le-1", false); len(cur) != 1 || cur[0].TermNoticeLeadDays != 30 {
		t.Fatalf("current: %+v", cur)
	}
	if all, _ := f.s.ListOfficerLeadProfiles(f.ctx, "le-1", true); len(all) != 2 {
		t.Fatalf("history: %d", len(all))
	}
	other := middleware.WithTenant(context.Background(), "someone-else")
	if got, _ := f.s.ListOfficerLeadProfiles(other, "le-1", true); len(got) != 0 {
		t.Fatalf("another tenant sees the profiles: %+v", got)
	}
	if _, err := f.s.SetOfficerLeadProfile(f.ctx, domain.SetOfficerLeadRequest{LegalEntityID: "le-1", TermNoticeLeadDays: 30, Reason: "x"}, ""); err == nil {
		t.Fatal("a profile was set with no actor")
	}
}

func TestOfficerLead_RequestIsValidated(t *testing.T) {
	ok := domain.SetOfficerLeadRequest{LegalEntityID: "le-1", TermNoticeLeadDays: 30, Reason: "r"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*domain.SetOfficerLeadRequest){
		"no entity": func(r *domain.SetOfficerLeadRequest) { r.LegalEntityID = "" },
		"zero":      func(r *domain.SetOfficerLeadRequest) { r.TermNoticeLeadDays = 0 },
		"too long":  func(r *domain.SetOfficerLeadRequest) { r.TermNoticeLeadDays = 366 },
		"no reason": func(r *domain.SetOfficerLeadRequest) { r.Reason = " " },
	} {
		r := ok
		mut(&r)
		if r.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestOfficerLead_TermEndingIsAnnouncedOnlyWithAProfileOnceAndChangesNoStatus(t *testing.T) {
	f := newOfficerFixture(t)
	day := func(v string) time.Time { d, _ := time.Parse("2006-01-02", v); return d }
	bg := context.Background()

	a := f.appoint(t, f.propose(t, "alice", domain.OfficeDirector, "Director", "2026-01-01", "2026-06-30"))
	open := f.appoint(t, f.propose(t, "bob", domain.OfficeDirector, "Director", "2026-01-01", ""))
	far := f.appoint(t, f.propose(t, "carol", domain.OfficeDirector, "Director", "2026-01-01", "2027-06-30"))

	// no profile: no early notice, however close the end date is
	if due, err := f.s.ListTermsEnding(bg, day("2026-06-25"), 100); err != nil || len(due) != 0 {
		t.Fatalf("a notice without a profile: %+v %v", due, err)
	}

	if _, err := f.s.SetOfficerLeadProfile(f.ctx, domain.SetOfficerLeadRequest{LegalEntityID: "le-1", TermNoticeLeadDays: 30, Reason: "policy"}, "secretary"); err != nil {
		t.Fatal(err)
	}
	if due, _ := f.s.ListTermsEnding(bg, day("2026-05-15"), 100); len(due) != 0 {
		t.Fatalf("announced 46 days out with a 30-day lead: %+v", due)
	}
	due, err := f.s.ListTermsEnding(bg, day("2026-06-10"), 100)
	if err != nil || len(due) != 1 || due[0].AppointmentID != a.AppointmentID {
		t.Fatalf("20 days out: %+v %v; want only %s (not open-ended %s or distant %s)", due, err, a.AppointmentID, open.AppointmentID, far.AppointmentID)
	}
	got, lead, err := f.s.TermEndingAppointment(bg, due[0], day("2026-06-10"))
	if err != nil || got == nil || lead != 30 {
		t.Fatalf("still due: %v lead=%d %v", got, lead, err)
	}
	if ok, err := f.s.RecordTermEndingNotice(bg, due[0], day("2026-06-10")); err != nil || !ok {
		t.Fatalf("record: %v %v", ok, err)
	}
	if ok, _ := f.s.RecordTermEndingNotice(bg, due[0], day("2026-06-10")); ok {
		t.Fatal("the notice was recorded twice")
	}
	if due, _ := f.s.ListTermsEnding(bg, day("2026-06-11"), 100); len(due) != 0 {
		t.Fatalf("an announced appointment is still due: %+v", due)
	}
	if after, _ := f.s.GetAppointment(f.ctx, a.AppointmentID); after.Status != domain.OfficerAppointed {
		t.Fatalf("the sweep changed the stored status to %s", after.Status)
	}
	// after the end date the expired notice is still its own, separate one
	if due, _ := f.s.ListTermsDue(bg, day("2026-07-05"), 100); len(due) != 1 {
		t.Fatalf("the term-expired notice was lost: %+v", due)
	}
	// resigned before the sweep got to it: no longer due
	late := f.appoint(t, f.propose(t, "erin", domain.OfficeDirector, "Director", "2026-01-01", "2026-06-30"))
	if _, err := f.s.RecordResignation(f.ctx, late.AppointmentID, "secretary", domain.RecordResignationRequest{ResignedOn: "2026-03-01", EvidenceRef: "letter"}); err != nil {
		t.Fatal(err)
	}
	for _, d := range mustEnding(t, f, day("2026-06-12")) {
		if d.AppointmentID == late.AppointmentID {
			t.Fatal("a resigned officer is due a term-ending notice")
		}
	}
}

func mustEnding(t *testing.T, f *officerFixture, now time.Time) []struct{ AppointmentID string } {
	t.Helper()
	due, err := f.s.ListTermsEnding(context.Background(), now, 100)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]struct{ AppointmentID string }, 0, len(due))
	for _, d := range due {
		out = append(out, struct{ AppointmentID string }{d.AppointmentID})
	}
	return out
}
