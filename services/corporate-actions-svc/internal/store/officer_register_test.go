package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

type officerFixture struct {
	s    *store.PgStore
	ctx  context.Context
	pool *pgxpool.Pool
}

func newOfficerFixture(t *testing.T) *officerFixture {
	t.Helper()
	pool := openTestPool(t)
	return &officerFixture{s: store.NewPgStore(pool), ctx: tenantCtx("tenant-a"), pool: pool}
}

func (f *officerFixture) propose(t *testing.T, person string, cat domain.OfficeCategory, title, start, end string) *domain.OfficerAppointment {
	t.Helper()
	a := &domain.OfficerAppointment{LegalEntityID: "le-1", PersonID: person, OfficeCategory: cat, OfficeTitle: title,
		TermStart: start, TermEnd: end, ResolutionID: "res-1", CreatedBy: "secretary"}
	if err := f.s.ProposeAppointment(f.ctx, a); err != nil {
		t.Fatal(err)
	}
	return a
}

// appoint takes a proposal all the way to APPOINTED.
func (f *officerFixture) appoint(t *testing.T, a *domain.OfficerAppointment) *domain.OfficerAppointment {
	t.Helper()
	if _, err := f.s.ApproveAppointment(f.ctx, a.AppointmentID, "approver", ""); err != nil {
		t.Fatal(err)
	}
	got, err := f.s.RecordAppointment(f.ctx, a.AppointmentID, "secretary", "consent-1")
	if err != nil {
		t.Fatalf("record appointment: %v", err)
	}
	return got
}

func TestOfficerRegister_LifecycleAndGuards(t *testing.T) {
	f := newOfficerFixture(t)
	a := f.propose(t, "alice", domain.OfficeDirector, "Director", "2026-01-01", "")

	if _, err := f.s.RecordAppointment(f.ctx, a.AppointmentID, "secretary", "c"); !errors.Is(err, domain.ErrOfficerWrongStatus) {
		t.Fatalf("record before approval: %v", err)
	}
	if _, err := f.s.ApproveAppointment(f.ctx, a.AppointmentID, "secretary", ""); !errors.Is(err, domain.ErrSelfApprovalNotAllowed) {
		t.Fatalf("self approval: %v", err)
	}
	got := f.appoint(t, a)
	if got.Status != domain.OfficerAppointed || got.ConsentRef != "consent-1" || got.ApprovedBy != "approver" || got.EffectiveStatus != "ACTIVE" {
		t.Fatalf("appointed: %+v", got)
	}
	if _, err := f.s.ApproveAppointment(f.ctx, a.AppointmentID, "other", ""); !errors.Is(err, domain.ErrOfficerWrongStatus) {
		t.Fatalf("approve twice: %v", err)
	}
	// A director with no governance basis cannot be approved; an officer can.
	bare := &domain.OfficerAppointment{LegalEntityID: "le-1", PersonID: "bob", OfficeCategory: domain.OfficeDirector,
		OfficeTitle: "Director", TermStart: "2026-01-01", CreatedBy: "secretary"}
	if err := f.s.ProposeAppointment(f.ctx, bare); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ApproveAppointment(f.ctx, bare.AppointmentID, "approver", ""); !errors.Is(err, domain.ErrOfficerBasisMissing) {
		t.Fatalf("director without a resolution: %v", err)
	}
	if _, err := f.s.ApproveAppointment(f.ctx, bare.AppointmentID, "approver", "res-9"); err != nil {
		t.Fatalf("director with a resolution supplied at approval: %v", err)
	}
	officer := &domain.OfficerAppointment{LegalEntityID: "le-1", PersonID: "carol", OfficeCategory: domain.OfficeOfficer,
		OfficeTitle: "Company Secretary", TermStart: "2026-01-01", CreatedBy: "secretary"}
	_ = f.s.ProposeAppointment(f.ctx, officer)
	if _, err := f.s.ApproveAppointment(f.ctx, officer.AppointmentID, "approver", ""); err != nil {
		t.Fatalf("officer needs no resolution: %v", err)
	}
}

func TestOfficerRegister_NoOverlappingSameOffice(t *testing.T) {
	f := newOfficerFixture(t)
	first := f.appoint(t, f.propose(t, "alice", domain.OfficeDirector, "Director", "2026-01-01", "2026-12-31"))
	_ = first
	clash := f.propose(t, "alice", domain.OfficeDirector, "Director", "2026-06-01", "")
	_, _ = f.s.ApproveAppointment(f.ctx, clash.AppointmentID, "approver", "")
	if _, err := f.s.RecordAppointment(f.ctx, clash.AppointmentID, "secretary", "c"); !errors.Is(err, domain.ErrOfficerOverlap) {
		t.Fatalf("overlapping appointment: %v, want ErrOfficerOverlap", err)
	}
	// Starting the day after is fine, as is the same person in a different office.
	next := f.propose(t, "alice", domain.OfficeDirector, "Director", "2027-01-01", "")
	f.appoint(t, next)
	other := f.propose(t, "alice", domain.OfficeOfficer, "Chair", "2026-06-01", "")
	f.appoint(t, other)
}

func TestOfficerRegister_ResignationAndRemovalKeepTenure(t *testing.T) {
	f := newOfficerFixture(t)
	a := f.appoint(t, f.propose(t, "alice", domain.OfficeDirector, "Director", "2026-01-01", "2026-12-31"))

	if _, err := f.s.RecordResignation(f.ctx, a.AppointmentID, "secretary", domain.RecordResignationRequest{ResignedOn: "2025-12-31", EvidenceRef: "n"}); !errors.Is(err, domain.ErrOfficerDate) {
		t.Fatalf("resignation before the start: %v", err)
	}
	if _, err := f.s.RecordResignation(f.ctx, a.AppointmentID, "secretary", domain.RecordResignationRequest{ResignedOn: "2027-01-01", EvidenceRef: "n"}); !errors.Is(err, domain.ErrOfficerDate) {
		t.Fatalf("resignation after the term ended: %v", err)
	}
	got, err := f.s.RecordResignation(f.ctx, a.AppointmentID, "secretary", domain.RecordResignationRequest{ResignedOn: "2026-03-31", Reason: "moving on", EvidenceRef: "letter-1"})
	if err != nil || got.Status != domain.OfficerResigned || got.EndedOn != "2026-03-31" || got.EndBasis != "RESIGNATION" {
		t.Fatalf("resign: %+v err=%v", got, err)
	}
	if _, err := f.s.RemoveOfficer(f.ctx, a.AppointmentID, "secretary", domain.RemoveOfficerRequest{RemovedOn: "2026-04-01", Reason: "x", ResolutionID: "r"}); !errors.Is(err, domain.ErrOfficerWrongStatus) {
		t.Fatalf("remove after resignation: %v", err)
	}

	// As of dates: held up to and including the resignation date, never after, and the record is still there.
	for date, want := range map[string]int{"2025-12-31": 0, "2026-03-31": 1, "2026-04-01": 0} {
		held, err := f.s.ListHeldAsOf(f.ctx, "le-1", "DIRECTOR", date)
		if err != nil || len(held) != want {
			t.Fatalf("held on %s: %d (err=%v), want %d", date, len(held), err, want)
		}
	}
	ev, err := f.s.GetEvidence(f.ctx, a.AppointmentID)
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, e := range ev.Events {
		types = append(types, e.EventType)
	}
	if len(types) != 4 || types[0] != "PROPOSED" || types[1] != "APPROVED" || types[2] != "APPOINTED" || types[3] != "RESIGNED" {
		t.Fatalf("history: %v", types)
	}
	if ev.RegistryAdapter != "NOT_CONNECTED" {
		t.Fatalf("registry adapter marker: %q", ev.RegistryAdapter)
	}

	b := f.appoint(t, f.propose(t, "bob", domain.OfficeDirector, "Director", "2026-01-01", ""))
	rm, err := f.s.RemoveOfficer(f.ctx, b.AppointmentID, "secretary", domain.RemoveOfficerRequest{RemovedOn: "2026-05-01", Reason: "conduct", ResolutionID: "res-7"})
	if err != nil || rm.Status != domain.OfficerRemoved || rm.EndResolutionID != "res-7" {
		t.Fatalf("remove: %+v err=%v", rm, err)
	}
}

func TestOfficerRegister_FilingDoesNotChangeTheOffice(t *testing.T) {
	f := newOfficerFixture(t)
	a := f.propose(t, "alice", domain.OfficeDirector, "Director", "2026-01-01", "")
	if _, err := f.s.RecordFiling(f.ctx, a.AppointmentID, "secretary", domain.RecordFilingRequest{FilingType: "APPOINTMENT", ReceiptRef: "R1", FiledOn: "2026-02-01"}); !errors.Is(err, domain.ErrOfficerWrongStatus) {
		t.Fatalf("filing before the appointment is recorded: %v", err)
	}
	f.appoint(t, a)
	// Filed three months late: the office still took effect on its own date.
	if _, err := f.s.RecordFiling(f.ctx, a.AppointmentID, "secretary", domain.RecordFilingRequest{FilingType: "CESSATION", ReceiptRef: "R0", FiledOn: "2026-05-01"}); !errors.Is(err, domain.ErrOfficerWrongStatus) {
		t.Fatalf("cessation filing while still in office: %v", err)
	}
	fl, err := f.s.RecordFiling(f.ctx, a.AppointmentID, "secretary", domain.RecordFilingRequest{FilingType: "APPOINTMENT", ReceiptRef: "R1", FiledOn: "2026-04-01"})
	if err != nil || fl.ReceiptRef != "R1" {
		t.Fatalf("filing: %+v err=%v", fl, err)
	}
	got, _ := f.s.GetAppointment(f.ctx, a.AppointmentID)
	if got.TermStart != "2026-01-01" || got.Status != domain.OfficerAppointed {
		t.Fatalf("a filing changed the office: %+v", got)
	}
	held, _ := f.s.ListHeldAsOf(f.ctx, "le-1", "", "2026-01-15")
	if len(held) != 1 {
		t.Fatalf("office not in force on its start date despite the late filing: %d", len(held))
	}
	ev, _ := f.s.GetEvidence(f.ctx, a.AppointmentID)
	if len(ev.Filings) != 1 {
		t.Fatalf("filings: %+v", ev.Filings)
	}
}

func TestOfficerRegister_HistoryIsProtectedAndTenantScoped(t *testing.T) {
	f := newOfficerFixture(t)
	a := f.appoint(t, f.propose(t, "alice", domain.OfficeDirector, "Director", "2026-01-01", ""))
	if _, err := f.s.RecordFiling(f.ctx, a.AppointmentID, "secretary", domain.RecordFilingRequest{FilingType: "APPOINTMENT", ReceiptRef: "R1", FiledOn: "2026-02-01"}); err != nil {
		t.Fatal(err)
	}
	pool := openPoolDirect(t)
	ctx := context.Background()
	for _, q := range []string{
		`DELETE FROM officer_appointments`,
		`UPDATE officer_appointments SET person_id = 'mallory'`,
		`UPDATE officer_appointments SET term_start = '2020-01-01'`,
		`DELETE FROM officer_appointment_events`,
		`UPDATE officer_appointment_events SET actor_id = 'mallory'`,
		`DELETE FROM officer_filings`,
		`UPDATE officer_filings SET receipt_ref = 'x'`,
	} {
		if _, err := pool.Exec(ctx, q); err == nil {
			t.Errorf("the database accepted: %s", q)
		}
	}
	other := tenantCtx("tenant-b")
	if _, err := f.s.GetAppointment(other, a.AppointmentID); !errors.Is(err, domain.ErrOfficerNotFound) {
		t.Fatalf("appointment visible to another tenant: %v", err)
	}
	if _, err := f.s.ApproveAppointment(other, a.AppointmentID, "x", ""); !errors.Is(err, domain.ErrOfficerNotFound) {
		t.Fatalf("another tenant acted on the appointment: %v", err)
	}
	if held, _ := f.s.ListHeldAsOf(other, "le-1", "", "2026-06-01"); len(held) != 0 {
		t.Fatalf("another tenant sees the board: %d", len(held))
	}
}

func TestOfficerEvidenceBundle_IncludesAttachmentsWithVerificationStatus(t *testing.T) {
	f := newOfficerFixture(t)
	a := f.appoint(t, f.propose(t, "alice", domain.OfficeDirector, "Director", "2026-01-01", ""))
	other := f.appoint(t, f.propose(t, "bob", domain.OfficeDirector, "Director", "2026-01-01", ""))

	ev, err := f.s.GetEvidence(f.ctx, a.AppointmentID)
	if err != nil || ev.Attachments == nil || len(ev.Attachments) != 0 {
		t.Fatalf("no attachments yet must be an empty array: %+v err=%v", ev.Attachments, err)
	}

	digest := strings.Repeat("cd", 32)
	verified := &domain.RegisterEvidence{SubjectType: domain.EvidenceSubjectOfficer, SubjectID: a.AppointmentID, EvidenceType: "CONSENT",
		DocumentRef: "vault://doc/consent", DigestSHA256: digest, DocumentCheck: domain.CheckVerified, RecordedBy: "secretary"}
	notChecked := &domain.RegisterEvidence{SubjectType: domain.EvidenceSubjectOfficer, SubjectID: a.AppointmentID, EvidenceType: "IDENTITY",
		DocumentRef: "vault://doc/id", DigestSHA256: digest, DocumentCheck: domain.CheckNotChecked, DocumentCheckReason: domain.ReasonNotConfigured, RecordedBy: "secretary"}
	foreign := &domain.RegisterEvidence{SubjectType: domain.EvidenceSubjectOfficer, SubjectID: other.AppointmentID, EvidenceType: "CONSENT",
		DocumentRef: "vault://doc/other", DigestSHA256: digest, DocumentCheck: domain.CheckNotChecked, DocumentCheckReason: domain.ReasonNotConfigured, RecordedBy: "secretary"}
	for _, e := range []*domain.RegisterEvidence{verified, notChecked, foreign} {
		if err := f.s.AttachEvidence(f.ctx, e); err != nil {
			t.Fatal(err)
		}
	}

	ev, err = f.s.GetEvidence(f.ctx, a.AppointmentID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.Attachments) != 2 {
		t.Fatalf("only this appointment's attachments belong in its bundle: %+v", ev.Attachments)
	}
	got := map[string]domain.RegisterEvidence{}
	for _, e := range ev.Attachments {
		got[e.DocumentRef] = e
	}
	if v := got["vault://doc/consent"]; v.DocumentCheck != domain.CheckVerified || v.EvidenceID != verified.EvidenceID {
		t.Fatalf("verified attachment: %+v", v)
	}
	if n := got["vault://doc/id"]; n.DocumentCheck != domain.CheckNotChecked || n.DocumentCheckReason != domain.ReasonNotConfigured {
		t.Fatalf("not-checked attachment must carry its status and reason as stored: %+v", n)
	}
	// Existing fields are untouched.
	if ev.Appointment.AppointmentID != a.AppointmentID || len(ev.Events) == 0 || ev.RegistryAdapter != "NOT_CONNECTED" || ev.Filings == nil {
		t.Fatalf("the existing bundle changed: %+v", ev)
	}
	// Another tenant sees neither the appointment nor its attachments.
	if _, err := f.s.GetEvidence(tenantCtx("tenant-b"), a.AppointmentID); !errors.Is(err, domain.ErrOfficerNotFound) {
		t.Fatalf("other tenant: %v", err)
	}
}
