package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/boardresolutions"
	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

type fakeOfficers struct {
	store.OfficerRegisterStore
	proposed   *domain.OfficerAppointment
	appt       *domain.OfficerAppointment
	approveE   error
	removeE    error
	approveRes string
	evidence   *domain.AppointmentEvidence
}

func (f *fakeOfficers) ProposeAppointment(_ context.Context, a *domain.OfficerAppointment) error {
	a.AppointmentID = "ofc-1"
	f.proposed = a
	return nil
}
func (f *fakeOfficers) GetAppointment(_ context.Context, _ string) (*domain.OfficerAppointment, error) {
	if f.appt == nil {
		return nil, domain.ErrOfficerNotFound
	}
	return f.appt, nil
}
func (f *fakeOfficers) ApproveAppointment(_ context.Context, _, _, res string) (*domain.OfficerAppointment, error) {
	f.approveRes = res
	return f.appt, f.approveE
}
func (f *fakeOfficers) RemoveOfficer(_ context.Context, _, _ string, _ domain.RemoveOfficerRequest) (*domain.OfficerAppointment, error) {
	return f.appt, f.removeE
}
func (f *fakeOfficers) ListHeldAsOf(_ context.Context, _, cat, _ string) ([]domain.OfficerAppointment, error) {
	if cat != "DIRECTOR" {
		return nil, nil
	}
	return []domain.OfficerAppointment{{AppointmentID: "ofc-1", OfficeCategory: domain.OfficeDirector}}, nil
}

func officerRouter(fo *fakeOfficers, az *recordingAuthz, rv ResolutionVerifier) http.Handler {
	base := New(newStubStore(), az, &stubEvidenceReq{}, rv, zap.NewNop())
	r := chi.NewRouter()
	RegisterOfficerRegisterRoutes(r, NewOfficerRegister(base, fo))
	return r
}

func validProposal() map[string]interface{} {
	return map[string]interface{}{"legal_entity_id": "le-1", "person_id": "alice", "office_category": "DIRECTOR",
		"office_title": "Director", "term_start": "2026-01-01", "resolution_id": "res-1"}
}

func TestProposeAppointment_ValidatesAuthorisesAndVerifiesTheResolution(t *testing.T) {
	fo := &fakeOfficers{}
	az := &recordingAuthz{}
	rv := &stubResolutions{}
	h := officerRouter(fo, az, rv)
	if rr := do(h, "POST", "/v1/officers", validProposal()); rr.Code != http.StatusCreated {
		t.Fatalf("valid: %d %s", rr.Code, rr.Body)
	}
	if fo.proposed.CreatedBy != "principal-test-01" || len(rv.called) != 1 || az.asked[0] != "OFFICER_APPOINTMENT_PROPOSE" {
		t.Fatalf("created_by=%q resolutions=%v actions=%v", fo.proposed.CreatedBy, rv.called, az.asked)
	}
	bad := validProposal()
	bad["office_category"] = "MANAGER"
	if rr := do(h, "POST", "/v1/officers", bad); rr.Code != http.StatusBadRequest {
		t.Fatalf("bad category: %d", rr.Code)
	}
	// An unpassed resolution refuses the proposal; an unreachable resolutions service fails closed.
	fo2 := &fakeOfficers{}
	h2 := officerRouter(fo2, &recordingAuthz{}, &stubResolutions{err: boardresolutions.ErrResolutionNotPassed})
	if rr := do(h2, "POST", "/v1/officers", validProposal()); rr.Code != http.StatusUnprocessableEntity || fo2.proposed != nil {
		t.Fatalf("unpassed resolution: %d proposed=%v", rr.Code, fo2.proposed)
	}
	h3 := officerRouter(&fakeOfficers{}, &recordingAuthz{deny: map[string]bool{"OFFICER_APPOINTMENT_PROPOSE": true}}, &stubResolutions{})
	if rr := do(h3, "POST", "/v1/officers", validProposal()); rr.Code != http.StatusForbidden {
		t.Fatalf("denied: %d", rr.Code)
	}
}

func TestOfficerSteps_ErrorMappingAndRequiredEvidence(t *testing.T) {
	appt := &domain.OfficerAppointment{AppointmentID: "ofc-1", LegalEntityID: "le-1", ResolutionID: "res-1", OfficeCategory: domain.OfficeDirector}
	fo := &fakeOfficers{appt: appt, approveE: domain.ErrSelfApprovalNotAllowed}
	az := &recordingAuthz{}
	rv := &stubResolutions{}
	h := officerRouter(fo, az, rv)

	if rr := do(h, "POST", "/v1/officers/ofc-1/approve", nil); rr.Code != http.StatusForbidden {
		t.Fatalf("self approval: %d", rr.Code)
	}
	if len(rv.called) != 1 || rv.called[0] != "res-1" {
		t.Fatalf("approval must re-verify the resolution on record: %v", rv.called)
	}
	fo.approveE = domain.ErrOfficerBasisMissing
	if rr := do(h, "POST", "/v1/officers/ofc-1/approve", map[string]string{"resolution_id": "res-2"}); rr.Code != http.StatusUnprocessableEntity || fo.approveRes != "res-2" {
		t.Fatalf("missing basis: %d resolution passed to store=%q", rr.Code, fo.approveRes)
	}
	if rr := do(h, "POST", "/v1/officers/ofc-1/appoint", map[string]string{}); rr.Code != http.StatusBadRequest {
		t.Fatalf("appoint without consent: %d", rr.Code)
	}
	if rr := do(h, "POST", "/v1/officers/ofc-1/resign", map[string]string{"resigned_on": "2026-03-01"}); rr.Code != http.StatusBadRequest {
		t.Fatalf("resign without evidence: %d", rr.Code)
	}
	removal := map[string]string{"removed_on": "2026-03-01", "reason": "conduct", "resolution_id": "res-3"}
	fo.removeE = domain.ErrOfficerDate
	if rr := do(h, "POST", "/v1/officers/ofc-1/remove", removal); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("removal date outside the term: %d", rr.Code)
	}
	fo.removeE = domain.ErrOfficerWrongStatus
	if rr := do(h, "POST", "/v1/officers/ofc-1/remove", removal); rr.Code != http.StatusConflict {
		t.Fatalf("removal in the wrong status: %d", rr.Code)
	}
	rv.err = boardresolutions.ErrResolutionNotPassed
	fo.removeE = nil
	if rr := do(h, "POST", "/v1/officers/ofc-1/remove", removal); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("removal under an unpassed resolution: %d", rr.Code)
	}
	if rr := do(h, "POST", "/v1/officers/ofc-1/filings", map[string]string{"filing_type": "APPOINTMENT"}); rr.Code != http.StatusBadRequest {
		t.Fatalf("filing without a receipt: %d", rr.Code)
	}
	fo.appt = nil
	if rr := do(h, "POST", "/v1/officers/missing/approve", nil); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown appointment: %d", rr.Code)
	}
	for _, want := range []string{"OFFICER_APPOINTMENT_APPROVE", "OFFICER_APPOINTMENT_APPROVE"} {
		found := false
		for _, a := range az.asked {
			found = found || a == want
		}
		if !found {
			t.Fatalf("%s never checked: %v", want, az.asked)
		}
	}
}

func TestOfficerReads_NeedEntityAndAuthority(t *testing.T) {
	fo := &fakeOfficers{}
	az := &recordingAuthz{}
	h := officerRouter(fo, az, &stubResolutions{})
	for _, p := range []string{"/v1/officers", "/v1/board"} {
		if rr := do(h, "GET", p, nil); rr.Code != http.StatusBadRequest {
			t.Fatalf("%s without legal_entity_id: %d", p, rr.Code)
		}
	}
	if rr := do(h, "GET", "/v1/board?legal_entity_id=le-1&as_of=soon", nil); rr.Code != http.StatusBadRequest {
		t.Fatalf("bad as_of: %d", rr.Code)
	}
	rr := do(h, "GET", "/v1/board?legal_entity_id=le-1&as_of=2026-06-30", nil)
	if rr.Code != http.StatusOK || !contains(rr.Body.String(), `"count":1`) {
		t.Fatalf("board: %d %s", rr.Code, rr.Body)
	}
	az.deny = map[string]bool{"OFFICER_REGISTER_READ": true}
	if rr := do(h, "GET", "/v1/board?legal_entity_id=le-1", nil); rr.Code != http.StatusForbidden {
		t.Fatalf("board without authority: %d", rr.Code)
	}
}

func (f *fakeOfficers) GetEvidence(_ context.Context, _ string) (*domain.AppointmentEvidence, error) {
	return f.evidence, nil
}

func TestOfficerEvidenceBundle_ServesAttachmentsAdditively(t *testing.T) {
	appt := &domain.OfficerAppointment{AppointmentID: "ofc-1", LegalEntityID: "le-1", OfficeCategory: domain.OfficeDirector}
	fo := &fakeOfficers{appt: appt, evidence: &domain.AppointmentEvidence{
		Appointment: *appt, Events: []domain.OfficerEvent{}, Filings: []domain.OfficerFiling{}, RegistryAdapter: "NOT_CONNECTED",
		Attachments: []domain.RegisterEvidence{
			{EvidenceID: "ev-1", DocumentRef: "vault://d/1", DocumentCheck: domain.CheckVerified},
			{EvidenceID: "ev-2", DocumentRef: "vault://d/2", DocumentCheck: domain.CheckNotChecked, DocumentCheckReason: domain.ReasonNotConfigured},
		}}}
	az := &recordingAuthz{}
	h := officerRouter(fo, az, &stubResolutions{})

	rr := do(h, "GET", "/v1/officers/ofc-1/evidence", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("bundle: %d %s", rr.Code, rr.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rr.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"appointment", "events", "filings", "registry_adapter", "attachments"} {
		if _, ok := raw[k]; !ok {
			t.Fatalf("bundle lacks %q: %s", k, rr.Body.String())
		}
	}
	var att []domain.RegisterEvidence
	if err := json.Unmarshal(raw["attachments"], &att); err != nil || len(att) != 2 {
		t.Fatalf("attachments: %s err=%v", raw["attachments"], err)
	}
	if att[0].DocumentCheck != domain.CheckVerified || att[1].DocumentCheck != domain.CheckNotChecked || att[1].DocumentCheckReason != domain.ReasonNotConfigured {
		t.Fatalf("verification status must be served as stored: %+v", att)
	}

	// Nothing attached: still an array, not null.
	fo.evidence.Attachments = []domain.RegisterEvidence{}
	rr = do(h, "GET", "/v1/officers/ofc-1/evidence", nil)
	if err := json.Unmarshal(rr.Body.Bytes(), &raw); err != nil || string(raw["attachments"]) != "[]" {
		t.Fatalf("empty attachments: %s", rr.Body.String())
	}
}
