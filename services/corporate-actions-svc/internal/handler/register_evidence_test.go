package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/recordchecks"
	"zoiko.io/corporate-actions-svc/internal/store"
)

type fakeRegEvidence struct {
	store.RegisterEvidenceStore
	ref      *store.EvidenceSubjectRef
	refErr   error
	attached *domain.RegisterEvidence
	attachE  error
	subject  domain.ShareFilingSubject
	submit   *domain.SubmitShareFilingRequest
	submitE  error
	ackE     error
	ackOut   string
	drafts   []store.EventDraft
	capAsOf  string
	reviewFilter string
	supStatus    string
}

func (f *fakeRegEvidence) ResolveSubject(_ context.Context, s domain.EvidenceSubject, id string) (*store.EvidenceSubjectRef, error) {
	if f.refErr != nil {
		return nil, f.refErr
	}
	r := *f.ref
	r.Subject, r.ID = s, id
	return &r, nil
}
func (f *fakeRegEvidence) AttachEvidence(ctx context.Context, e *domain.RegisterEvidence) error {
	if f.attachE != nil {
		return f.attachE
	}
	e.EvidenceID, e.LegalEntityID = "evd-1", f.ref.LegalEntityID
	f.attached = e
	f.drafts = store.Drafts(ctx, e)
	return nil
}
func (f *fakeRegEvidence) ListEvidence(_ context.Context, _ domain.EvidenceSubject, _ string) ([]domain.RegisterEvidence, error) {
	return []domain.RegisterEvidence{{EvidenceID: "evd-1"}}, nil
}
func (f *fakeRegEvidence) SubmitShareFiling(ctx context.Context, s domain.ShareFilingSubject, id, _ string, req domain.SubmitShareFilingRequest) (*domain.ShareFiling, error) {
	if f.submitE != nil {
		return nil, f.submitE
	}
	f.subject, f.submit = s, &req
	out := &domain.ShareFiling{FilingID: "sfl-1", LegalEntityID: f.ref.LegalEntityID, SubjectType: s, SubjectID: id, Kind: "SUBMISSION", Outcome: req.Outcome}
	f.drafts = store.Drafts(ctx, out)
	return out, nil
}
func (f *fakeRegEvidence) AcknowledgeShareFiling(ctx context.Context, s domain.ShareFilingSubject, id, fid, _ string, req domain.AcknowledgeShareFilingRequest) (*domain.ShareFiling, error) {
	if f.ackE != nil {
		return nil, f.ackE
	}
	out := &domain.ShareFiling{FilingID: "sfl-2", LegalEntityID: f.ref.LegalEntityID, SubjectType: s, SubjectID: id, Kind: "ACKNOWLEDGEMENT",
		Outcome: req.Outcome, AnswersFilingID: fid}
	f.drafts = store.Drafts(ctx, out)
	return out, nil
}
func (f *fakeRegEvidence) ListShareFilings(_ context.Context, _ domain.ShareFilingSubject, _ string) ([]domain.ShareFiling, error) {
	return []domain.ShareFiling{{FilingID: "sfl-1"}}, nil
}
func (f *fakeRegEvidence) FilingAttestationContext(_ context.Context, _ domain.ShareFilingSubject, _, filingID string) (*domain.FilingContext, error) {
	return &domain.FilingContext{Submission: domain.ShareFiling{FilingID: filingID, Kind: domain.FilingKindSubmission, RecordedBy: "submitter-1"}}, nil
}
func (f *fakeRegEvidence) ListFilingTransportEvents(_ context.Context, _ domain.ShareFilingSubject, _ string) ([]domain.TransportEvent, error) {
	return []domain.TransportEvent{}, nil
}
func (f *fakeRegEvidence) ListShareFilingReviews(_ context.Context, _ domain.ShareFilingSubject, _, filingID string) ([]domain.ShareFilingReview, error) {
	f.reviewFilter = filingID
	return []domain.ShareFilingReview{{ReviewID: "srv-1", SubmissionID: "sfl-1"}}, nil
}
func (f *fakeRegEvidence) ListEvidenceSupersessions(_ context.Context, _ domain.EvidenceSubject, _, status string) ([]domain.EvidenceSupersession, error) {
	f.supStatus = status
	return []domain.EvidenceSupersession{{SupersessionID: "lev-1", Status: domain.SupersessionProposed}}, nil
}
func (f *fakeRegEvidence) ListOfficerFilings(_ context.Context, _ string) ([]domain.OfficerFiling, error) {
	return []domain.OfficerFiling{{FilingID: "ofl-1"}}, nil
}
func (f *fakeRegEvidence) ShareClassCapital(_ context.Context, id, asOf string) (*domain.ShareClassCapital, error) {
	f.capAsOf = asOf
	return &domain.ShareClassCapital{Class: domain.ShareClass{ShareClassID: id}, AsOf: asOf, HolderIdentity: "UNVERIFIED"}, nil
}

type fakeDocChecker struct {
	res    recordchecks.Result
	called int
}

func (f *fakeDocChecker) Document(_ context.Context, _ recordchecks.Caller, _, _ string) recordchecks.Result {
	f.called++
	return f.res
}

// evidenceRouter mounts the register routers and the evidence routes together, as main does, so a route that
// would be shadowed by a sub-router fails here.
func evidenceRouter(fr *fakeRegEvidence, az *recordingAuthz, dc DocumentChecker) http.Handler {
	base := New(newStubStore(), az, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop()).WithContainmentGuard(allowGuard{}) // Q13: production wires the PostgreSQL store; a nil guard refuses (default deny)
	r := chi.NewRouter()
	shareH := NewShareRegister(base, &fakeShares{})
	RegisterShareRegisterRoutes(r, shareH)
	RegisterBeneficialOwnerRoutes(r, NewBeneficialOwner(shareH, nil))
	RegisterOfficerRegisterRoutes(r, NewOfficerRegister(base, &fakeOfficers{}))
	RegisterRegisterEvidenceRoutes(r, NewRegisterEvidenceHandler(shareH, fr).WithChecks(dc))
	return r
}

var testDigest = strings.Repeat("0a", 32)

func evidenceBody() map[string]interface{} {
	return map[string]interface{}{"evidence_type": "TRANSFER_INSTRUMENT", "document_ref": "vault://documents/versions/v1", "digest_sha256": testDigest}
}

func TestAttachEvidence_AuthorisesPerEntityChecksTheVaultAndAnnounces(t *testing.T) {
	for _, path := range []string{"/v1/share-classes/c1/evidence-attachments", "/v1/share-transactions/t1/evidence-attachments",
		"/v1/officers/o1/evidence-attachments", "/v1/beneficial-owners/b1/evidence-attachments"} {
		fr := &fakeRegEvidence{ref: &store.EvidenceSubjectRef{LegalEntityID: "le-9"}}
		az := &recordingAuthz{}
		dc := &fakeDocChecker{res: recordchecks.Result{Result: domain.CheckVerified}}
		rr := do(evidenceRouter(fr, az, dc), "POST", path, evidenceBody())
		if rr.Code != http.StatusCreated {
			t.Fatalf("%s: %d %s", path, rr.Code, rr.Body)
		}
		if len(az.asked) != 1 || az.asked[0] != "REGISTER_EVIDENCE_RECORD" || dc.called != 1 {
			t.Fatalf("%s: actions=%v vault checks=%d", path, az.asked, dc.called)
		}
		if fr.attached.DocumentCheck != domain.CheckVerified || fr.attached.RecordedBy != "principal-test-01" {
			t.Fatalf("%s: stored %+v", path, fr.attached)
		}
		if len(fr.drafts) != 1 || fr.drafts[0].EventType != "register_evidence.attached" || fr.drafts[0].LegalEntityID != "le-9" {
			t.Fatalf("%s: event drafts %+v", path, fr.drafts)
		}
	}
}

func TestAttachEvidence_Refusals(t *testing.T) {
	ref := &store.EvidenceSubjectRef{LegalEntityID: "le-9", RowVersion: 3}
	// A vault that contradicts the document refuses the attachment before anything is stored.
	for _, res := range []string{domain.CheckMismatch, domain.CheckNotFound} {
		fr := &fakeRegEvidence{ref: ref}
		rr := do(evidenceRouter(fr, &recordingAuthz{}, &fakeDocChecker{res: recordchecks.Result{Result: res}}), "POST", "/v1/officers/o1/evidence-attachments", evidenceBody())
		if rr.Code != http.StatusUnprocessableEntity || fr.attached != nil {
			t.Fatalf("%s: %d attached=%v", res, rr.Code, fr.attached)
		}
	}
	// A check that could not be made is stored as NOT_CHECKED with the reason, never as a pass.
	fr := &fakeRegEvidence{ref: ref}
	nc := &fakeDocChecker{res: recordchecks.Result{Result: domain.CheckNotChecked, Reason: domain.ReasonNotConfigured}}
	if rr := do(evidenceRouter(fr, &recordingAuthz{}, nc), "POST", "/v1/officers/o1/evidence-attachments", evidenceBody()); rr.Code != http.StatusCreated ||
		fr.attached.DocumentCheck != domain.CheckNotChecked || fr.attached.DocumentCheckReason != domain.ReasonNotConfigured {
		t.Fatalf("not checked: %d %+v", rr.Code, fr.attached)
	}
	h := evidenceRouter(&fakeRegEvidence{ref: ref}, &recordingAuthz{}, nc)
	bad := evidenceBody()
	bad["digest_sha256"] = "short"
	if rr := do(h, "POST", "/v1/officers/o1/evidence-attachments", bad); rr.Code != http.StatusBadRequest {
		t.Fatalf("bad digest: %d", rr.Code)
	}
	// An expected_version that is not the record's row_version is a 409 before the vault is asked.
	nc.called = 0
	b := evidenceBody()
	b["expected_version"] = 2
	if rr := do(h, "POST", "/v1/officers/o1/evidence-attachments", b); rr.Code != http.StatusConflict || nc.called != 0 {
		t.Fatalf("stale version: %d vault checks=%d", rr.Code, nc.called)
	}
	b["expected_version"] = 3
	if rr := do(h, "POST", "/v1/officers/o1/evidence-attachments", b); rr.Code != http.StatusCreated {
		t.Fatalf("current version: %d %s", rr.Code, rr.Body)
	}
	// Denied, not found, and a duplicate document.
	if rr := do(evidenceRouter(&fakeRegEvidence{ref: ref}, &recordingAuthz{deny: map[string]bool{"REGISTER_EVIDENCE_RECORD": true}}, nc),
		"POST", "/v1/officers/o1/evidence-attachments", evidenceBody()); rr.Code != http.StatusForbidden {
		t.Fatalf("denied: %d", rr.Code)
	}
	if rr := do(evidenceRouter(&fakeRegEvidence{refErr: domain.ErrOfficerNotFound}, &recordingAuthz{}, nc),
		"POST", "/v1/officers/o1/evidence-attachments", evidenceBody()); rr.Code != http.StatusNotFound {
		t.Fatalf("not found: %d", rr.Code)
	}
	if rr := do(evidenceRouter(&fakeRegEvidence{ref: ref, attachE: domain.ErrEvidenceDuplicate}, &recordingAuthz{}, nc),
		"POST", "/v1/officers/o1/evidence-attachments", evidenceBody()); rr.Code != http.StatusConflict {
		t.Fatalf("duplicate: %d", rr.Code)
	}
}

func TestReadRoutes_UseTheReadActionOfTheirRegister(t *testing.T) {
	cases := map[string]string{
		"/v1/share-classes/c1/evidence-attachments":      "SHARE_REGISTER_READ",
		"/v1/share-transactions/t1/evidence-attachments": "SHARE_REGISTER_READ",
		"/v1/officers/o1/evidence-attachments":           "OFFICER_REGISTER_READ",
		"/v1/beneficial-owners/b1/evidence-attachments":  "BENEFICIAL_OWNER_READ",
		"/v1/share-classes/c1/filings":                   "SHARE_REGISTER_READ",
		"/v1/share-transactions/t1/filings":              "SHARE_REGISTER_READ",
		"/v1/officers/o1/filings":                        "OFFICER_REGISTER_READ",
		"/v1/share-classes/c1/capital":                   "SHARE_REGISTER_READ",
	}
	for path, want := range cases {
		az := &recordingAuthz{}
		rr := do(evidenceRouter(&fakeRegEvidence{ref: &store.EvidenceSubjectRef{LegalEntityID: "le-9"}}, az, &fakeDocChecker{}), "GET", path, nil)
		if rr.Code != http.StatusOK || len(az.asked) != 1 || az.asked[0] != want {
			t.Errorf("%s: %d actions=%v want %s", path, rr.Code, az.asked, want)
		}
	}
}

func TestShareFilings_SubmitAcknowledgeAndNotConnected(t *testing.T) {
	ref := &store.EvidenceSubjectRef{LegalEntityID: "le-9", RowVersion: 4}
	fr := &fakeRegEvidence{ref: ref}
	az := &recordingAuthz{}
	h := evidenceRouter(fr, az, &fakeDocChecker{})

	rr := do(h, "POST", "/v1/share-transactions/t1/filings", map[string]interface{}{"submitted_on": "2026-02-01", "registry_ref": "REG-1"})
	if rr.Code != http.StatusCreated || fr.subject != domain.ShareFilingSubjectTxn || fr.submit.Outcome != domain.FilingSubmitted {
		t.Fatalf("submit: %d %s", rr.Code, rr.Body)
	}
	var body map[string]interface{}
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	if body["registry_adapter"] != "NOT_CONNECTED" || body["registry_ref_verified"] != false || body["filing_id"] != "sfl-1" {
		t.Fatalf("a filing must say no registry confirmed it: %v", body)
	}
	if len(fr.drafts) != 1 || fr.drafts[0].EventType != "share_filing.submitted" {
		t.Fatalf("submit event: %+v", fr.drafts)
	}
	if az.asked[0] != "SHARE_FILING_RECORD" {
		t.Fatalf("submit action: %v", az.asked)
	}

	// The event is named for the registry's answer.
	for outcome, event := range map[string]string{"ACCEPTED": "share_filing.accepted", "REJECTED": "share_filing.rejected"} {
		fr.drafts = nil
		az.asked = nil
		req := ackBody("sfl-1", outcome)
		if rr := doAs(h, "clerk-2", "POST", "/v1/share-transactions/t1/filings/sfl-1/acknowledge", req, nil); rr.Code != http.StatusCreated {
			t.Fatalf("%s: %d %s", outcome, rr.Code, rr.Body)
		}
		if len(fr.drafts) != 1 || fr.drafts[0].EventType != event || az.asked[0] != "SHARE_FILING_ACKNOWLEDGE" {
			t.Fatalf("%s: drafts=%+v actions=%v", outcome, fr.drafts, az.asked)
		}
	}

	// A PENDING submission needs the reason, and a stale expected_version is refused.
	if rr := do(h, "POST", "/v1/share-classes/c1/filings", map[string]interface{}{"outcome": "PENDING", "submitted_on": "2026-02-01"}); rr.Code != http.StatusBadRequest {
		t.Fatalf("pending without reason: %d", rr.Code)
	}
	if rr := do(h, "POST", "/v1/share-transactions/t1/filings", map[string]interface{}{"submitted_on": "2026-02-01", "expected_version": 1}); rr.Code != http.StatusConflict {
		t.Fatalf("stale version: %d", rr.Code)
	}
	// Errors from the store map to the right status.
	for err, want := range map[error]int{
		domain.ErrShareFilingStatus: http.StatusConflict, domain.ErrShareFilingOpen: http.StatusConflict,
		domain.ErrShareTxnNotFound: http.StatusNotFound,
	} {
		f2 := &fakeRegEvidence{ref: ref, submitE: err}
		if rr := do(evidenceRouter(f2, &recordingAuthz{}, &fakeDocChecker{}), "POST", "/v1/share-transactions/t1/filings", map[string]interface{}{"submitted_on": "2026-02-01"}); rr.Code != want {
			t.Errorf("%v: %d want %d", err, rr.Code, want)
		}
	}
	for err, want := range map[error]int{
		domain.ErrShareFilingAnswered: http.StatusConflict, domain.ErrShareFilingNotFound: http.StatusNotFound,
		domain.ErrShareFilingNotASubmit: http.StatusUnprocessableEntity,
	} {
		f2 := &fakeRegEvidence{ref: ref, ackE: err}
		if rr := doAs(evidenceRouter(f2, &recordingAuthz{}, &fakeDocChecker{}), "clerk-2", "POST", "/v1/share-transactions/t1/filings/x/acknowledge",
			ackBody("x", "ACCEPTED"), nil); rr.Code != want {
			t.Errorf("%v: %d want %d", err, rr.Code, want)
		}
	}
	// The class is never versioned, so an expected_version has nothing to compare and the class route has no middleware.
	if rr := do(evidenceRouter(&fakeRegEvidence{ref: &store.EvidenceSubjectRef{LegalEntityID: "le-9"}}, &recordingAuthz{}, &fakeDocChecker{}),
		"POST", "/v1/share-classes/c1/filings", map[string]interface{}{"submitted_on": "2026-02-01"}); rr.Code != http.StatusCreated {
		t.Fatalf("class filing: %d %s", rr.Code, rr.Body)
	}
}

func TestShareClassCapital_AsOfDefaultsAndIsValidated(t *testing.T) {
	fr := &fakeRegEvidence{ref: &store.EvidenceSubjectRef{LegalEntityID: "le-9"}}
	h := evidenceRouter(fr, &recordingAuthz{}, &fakeDocChecker{})
	if rr := do(h, "GET", "/v1/share-classes/c1/capital?as_of=2026-03-01", nil); rr.Code != http.StatusOK || fr.capAsOf != "2026-03-01" {
		t.Fatalf("as_of: %d %q", rr.Code, fr.capAsOf)
	}
	if rr := do(h, "GET", "/v1/share-classes/c1/capital?as_of=March", nil); rr.Code != http.StatusBadRequest {
		t.Fatalf("bad as_of: %d", rr.Code)
	}
	if rr := do(h, "GET", "/v1/share-classes/c1/capital", nil); rr.Code != http.StatusOK || len(fr.capAsOf) != 10 {
		t.Fatalf("default as_of: %d %q", rr.Code, fr.capAsOf)
	}
}

func TestSubRoutersStillAnswerBesideTheEvidenceRoutes(t *testing.T) {
	az := &recordingAuthz{}
	fs := &fakeShares{txn: &domain.ShareTransaction{TxnID: "t1", LegalEntityID: "le-9"}}
	base := New(newStubStore(), az, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop()).WithContainmentGuard(allowGuard{}) // Q13: production wires the PostgreSQL store; a nil guard refuses (default deny)
	r := chi.NewRouter()
	shareH := NewShareRegister(base, fs)
	RegisterShareRegisterRoutes(r, shareH)
	RegisterRegisterEvidenceRoutes(r, NewRegisterEvidenceHandler(shareH, &fakeRegEvidence{ref: &store.EvidenceSubjectRef{LegalEntityID: "le-9"}}))
	if rr := do(r, "GET", "/v1/share-transactions/t1", nil); rr.Code != http.StatusOK {
		t.Fatalf("transaction detail is shadowed: %d %s", rr.Code, rr.Body)
	}
}

// doAs sends a request as another principal, with extra headers.
func doAs(h http.Handler, principal, method, path string, body interface{}, headers map[string]string) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	req := buildRequest(method, path, body)
	req.Header.Set("X-Principal-Id", principal)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	h.ServeHTTP(rr, req)
	return rr
}

// ackBody is a complete manual acknowledgement of submission filingID (the transaction filings are SHARE_ISSUE).
func ackBody(filingID, outcome string) map[string]interface{} {
	return map[string]interface{}{"outcome": outcome, "registry_ref": "ACK-1", "decided_on": "2026-02-03", "reason": "incomplete",
		"review_id": "srv-1", "submission_id": filingID, "scope": "SHARE_ISSUE", "authority_reference": "AUTH-1",
		"received_at": "2026-02-02T10:00:00Z", "document_hash": testDigest, "source_artifact_ref": "vault://documents/versions/v9"}
}

func TestListShareFilingReviews_ReadsWithTheReadActionAndNarrowsToOneSubmission(t *testing.T) {
	ref := &store.EvidenceSubjectRef{LegalEntityID: "le-9"}
	for _, base := range []string{"/v1/share-transactions/t1", "/v1/share-classes/c1"} {
		fr := &fakeRegEvidence{ref: ref}
		az := &recordingAuthz{}
		h := evidenceRouter(fr, az, &fakeDocChecker{})
		rr := do(h, "GET", base+"/acknowledgement-reviews", nil)
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "srv-1") || !strings.Contains(rr.Body.String(), `"count":1`) || fr.reviewFilter != "" {
			t.Fatalf("%s list: %d %s filter %q", base, rr.Code, rr.Body, fr.reviewFilter)
		}
		if rr := do(h, "GET", base+"/filings/sfl-1/acknowledgement-reviews", nil); rr.Code != http.StatusOK || fr.reviewFilter != "sfl-1" {
			t.Fatalf("%s per submission: %d filter %q", base, rr.Code, fr.reviewFilter)
		}
		// A read, so it asks for the read action and never the acknowledge action.
		for _, a := range az.asked {
			if a == actionShareFilingAcknowledge {
				t.Errorf("%s asked for %s on a read", base, a)
			}
		}
		// Whoever may not read the register may not read the reviews.
		deny := &recordingAuthz{deny: map[string]bool{actionShareRegisterRead: true}}
		if rr := do(evidenceRouter(&fakeRegEvidence{ref: ref}, deny, &fakeDocChecker{}), "GET", base+"/acknowledgement-reviews", nil); rr.Code != http.StatusForbidden {
			t.Errorf("%s denied read: %d", base, rr.Code)
		}
	}
	// An unknown register change is a 404, not an empty list.
	if rr := do(evidenceRouter(&fakeRegEvidence{refErr: domain.ErrShareTxnNotFound}, &recordingAuthz{}, &fakeDocChecker{}), "GET", "/v1/share-transactions/nope/acknowledgement-reviews", nil); rr.Code != http.StatusNotFound {
		t.Errorf("unknown change: %d", rr.Code)
	}
}

func TestListSupersessions_ReadsWithTheReadActionAndValidatesStatus(t *testing.T) {
	ref := &store.EvidenceSubjectRef{LegalEntityID: "le-9"}
	for _, c := range []struct{ path, read string }{
		{"/v1/share-transactions/t1", "SHARE_REGISTER_READ"}, {"/v1/share-classes/c1", "SHARE_REGISTER_READ"},
		{"/v1/officers/o1", actionOfficerRegisterRd}, {"/v1/beneficial-owners/b1", actionBeneficialOwnerRead},
	} {
		fr := &fakeRegEvidence{ref: ref}
		az := &recordingAuthz{}
		h := evidenceRouter(fr, az, &fakeDocChecker{})
		if rr := do(h, "GET", c.path+"/evidence-supersessions?status=PROPOSED", nil); rr.Code != http.StatusOK || fr.supStatus != "PROPOSED" || !strings.Contains(rr.Body.String(), "lev-1") {
			t.Fatalf("%s: %d %s status %q", c.path, rr.Code, rr.Body, fr.supStatus)
		}
		if rr := do(h, "GET", c.path+"/evidence-supersessions", nil); rr.Code != http.StatusOK || fr.supStatus != "" {
			t.Fatalf("%s no status: %d %q", c.path, rr.Code, fr.supStatus)
		}
		if rr := do(h, "GET", c.path+"/evidence-supersessions?status=DONE", nil); rr.Code != http.StatusBadRequest {
			t.Errorf("%s bad status: %d", c.path, rr.Code)
		}
		for _, a := range az.asked {
			if a == actionRegisterEvidenceRecord {
				t.Errorf("%s asked for %s on a read", c.path, a)
			}
		}
		deny := &recordingAuthz{deny: map[string]bool{c.read: true}}
		if rr := do(evidenceRouter(&fakeRegEvidence{ref: ref}, deny, &fakeDocChecker{}), "GET", c.path+"/evidence-supersessions", nil); rr.Code != http.StatusForbidden {
			t.Errorf("%s denied read: %d", c.path, rr.Code)
		}
	}
}
