package handler

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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

// fakeAttest stands in for the store on the Q5 / Q6 commands. It records what reached the store, so a test can show a
// refused request never got there.
type fakeAttest struct {
	fakeRegEvidence
	fctx *domain.FilingContext

	ackCalls, reviewCalls, resolveCalls, callbackCalls int
	ackErr, reviewErr, resolveErr, callbackErr         error
	callbackDup                                        bool
	lastCallback                                       domain.RegistryCallback

	link                                      *domain.RegisterEvidence
	linkErr                                   error
	proposeErr, approveErr, restrictErr       error
	proposeCalls, approveCalls, restrictCalls int
	evidence                                  []domain.RegisterEvidence
	events                                    []store.EventDraft
}

func (f *fakeAttest) FilingAttestationContext(_ context.Context, _ domain.ShareFilingSubject, _, filingID string) (*domain.FilingContext, error) {
	if f.fctx != nil {
		return f.fctx, nil
	}
	return f.fakeRegEvidence.FilingAttestationContext(nil, "", "", filingID)
}
func (f *fakeAttest) AcknowledgeShareFiling(ctx context.Context, s domain.ShareFilingSubject, id, fid, p string, req domain.AcknowledgeShareFilingRequest) (*domain.ShareFiling, error) {
	f.ackCalls++
	if f.ackErr != nil {
		return nil, f.ackErr
	}
	return f.fakeRegEvidence.AcknowledgeShareFiling(ctx, s, id, fid, p, req)
}
func (f *fakeAttest) ReviewShareFiling(ctx context.Context, _ domain.ShareFilingSubject, _, fid, p string, req domain.ReviewShareFilingRequest) (*domain.ShareFilingReview, error) {
	f.reviewCalls++
	if f.reviewErr != nil {
		return nil, f.reviewErr
	}
	out := &domain.ShareFilingReview{ReviewID: "srv-1", LegalEntityID: "le-9", FilingID: fid, ReviewedBy: p, DocumentCheck: "VERIFIED"}
	f.events = store.Drafts(ctx, out)
	return out, nil
}
func (f *fakeAttest) ResolveShareFiling(ctx context.Context, s domain.ShareFilingSubject, id, fid, p string, req domain.ResolveShareFilingRequest) (*domain.ShareFiling, error) {
	f.resolveCalls++
	if f.resolveErr != nil {
		return nil, f.resolveErr
	}
	out := &domain.ShareFiling{FilingID: "sfl-9", LegalEntityID: "le-9", Kind: domain.FilingKindResolution, Outcome: domain.FilingNotReceived, AnswersFilingID: fid}
	f.events = store.Drafts(ctx, out)
	return out, nil
}
func (f *fakeAttest) RecordRegistryCallback(ctx context.Context, cb domain.RegistryCallback, workload, _, _ string) (*domain.TransportEvent, bool, error) {
	f.callbackCalls++
	f.lastCallback = cb
	if f.callbackErr != nil {
		return nil, false, f.callbackErr
	}
	out := &domain.TransportEvent{TransportEventID: "stp-1", LegalEntityID: "le-9", FilingID: cb.FilingID, SourceWorkload: workload}
	if !f.callbackDup {
		f.events = store.Drafts(ctx, out)
	}
	return out, f.callbackDup, nil
}
func (f *fakeAttest) GetEvidenceLink(_ context.Context, id string) (*domain.RegisterEvidence, error) {
	if f.linkErr != nil {
		return nil, f.linkErr
	}
	l := *f.link
	l.EvidenceID = id
	return &l, nil
}
func (f *fakeAttest) ProposeEvidenceSupersession(ctx context.Context, id, p, _ string, req domain.SupersedeEvidenceLinkRequest, _, _ string) (*domain.EvidenceSupersession, error) {
	f.proposeCalls++
	if f.proposeErr != nil {
		return nil, f.proposeErr
	}
	out := &domain.EvidenceSupersession{SupersessionID: "lke-1", LegalEntityID: "le-9", EvidenceID: id, Status: domain.SupersessionProposed,
		Disposition: req.Disposition, ProposedBy: p}
	f.events = store.Drafts(ctx, out)
	return out, nil
}
func (f *fakeAttest) ApproveEvidenceSupersession(ctx context.Context, id, proposal, p, _, _ string) (*domain.EvidenceSupersession, error) {
	f.approveCalls++
	if f.approveErr != nil {
		return nil, f.approveErr
	}
	out := &domain.EvidenceSupersession{SupersessionID: proposal, LegalEntityID: "le-9", EvidenceID: id, Status: domain.SupersessionApproved,
		ApprovedBy: p, ManifestRebuildRequired: true}
	f.events = store.Drafts(ctx, out)
	return out, nil
}
func (f *fakeAttest) RestrictEvidenceLink(ctx context.Context, id, p, _ string, req domain.RestrictEvidenceLinkRequest) (*domain.EvidenceRestriction, error) {
	f.restrictCalls++
	if f.restrictErr != nil {
		return nil, f.restrictErr
	}
	out := &domain.EvidenceRestriction{RestrictionID: "lke-2", LegalEntityID: "le-9", EvidenceID: id, RestrictionClass: req.RestrictionClass, RestrictedBy: p}
	f.events = store.Drafts(ctx, out)
	return out, nil
}
func (f *fakeAttest) ListEvidence(_ context.Context, _ domain.EvidenceSubject, _ string) ([]domain.RegisterEvidence, error) {
	return f.evidence, nil
}

const callbackSecret = "test-callback-secret"

func attestRouter(fa *fakeAttest, az *recordingAuthz, dc DocumentChecker, secret string) http.Handler {
	base := New(newStubStore(), az, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop()).WithContainmentGuard(allowGuard{}) // Q13: production wires the PostgreSQL store; a nil guard refuses (default deny)
	r := chi.NewRouter()
	shareH := NewShareRegister(base, &fakeShares{})
	RegisterShareRegisterRoutes(r, shareH)
	RegisterRegisterEvidenceRoutes(r, NewRegisterEvidenceHandler(shareH, fa).WithChecks(dc).WithCallbackSecret(secret).WithCallbackWorkloads([]string{"wl-registry"}))
	return r
}

func newAttest() *fakeAttest {
	return &fakeAttest{fakeRegEvidence: fakeRegEvidence{ref: &store.EvidenceSubjectRef{LegalEntityID: "le-9", RowVersion: 4}},
		link: &domain.RegisterEvidence{LegalEntityID: "le-9", SubjectType: domain.EvidenceSubjectShareTxn, SubjectID: "t1",
			DocumentRef: "vault://documents/versions/v1", DigestSHA256: testDigest, LinkStatus: domain.LinkActive, LinkVersion: 3}}
}

const ackPath = "/v1/share-transactions/t1/filings/sfl-1/acknowledge"

// The person who submitted (or prepared, or acted for the submitter of) a filing cannot attest its answer, whatever
// roles they hold: the check is on subject ids. A role the authoriser would grant changes nothing.
func TestAcknowledge_SamePersonAsSubmitterDeniedAcrossRolesAndDelegation(t *testing.T) {
	ctxIn := &domain.FilingContext{
		Submission:        domain.ShareFiling{FilingID: "sfl-1", Kind: domain.FilingKindSubmission, RecordedBy: "user-alice", OnBehalfOf: "user-carol", PreparedBy: "user-dave"},
		SubjectPreparedBy: "user-erin", CallbackWorkloads: []string{"wl-registry"}}
	cases := []struct {
		name      string
		principal string
		headers   map[string]string
		want      int
	}{
		{"the submitter", "user-alice", nil, http.StatusForbidden},
		{"the submitter, another case and padding", " USER-Alice ", nil, http.StatusForbidden},
		{"the submitter acting for someone else", "user-alice", map[string]string{"X-Acting-For-Subject-Id": "user-bob"}, http.StatusForbidden},
		{"someone acting for the submitter (delegation)", "user-bob", map[string]string{"X-Acting-For-Subject-Id": "user-alice"}, http.StatusForbidden},
		{"the delegator the submitter acted for", "user-carol", nil, http.StatusForbidden},
		{"the preparer of the filing", "user-dave", nil, http.StatusForbidden},
		{"the preparer of the register change", "user-erin", nil, http.StatusForbidden},
		{"the registry callback identity used as a person", "wl-registry", nil, http.StatusForbidden},
		{"a workload identity", "user-bob", map[string]string{"X-Workload-Id": "wl-x"}, http.StatusForbidden},
		{"an independent person", "user-bob", nil, http.StatusCreated},
	}
	for _, c := range cases {
		fa := newAttest()
		fa.fctx = ctxIn
		// The authoriser grants everything: roles do not matter, only who the person is.
		az := &recordingAuthz{}
		rr := doAs(attestRouter(fa, az, &fakeDocChecker{}, ""), c.principal, "POST", ackPath, ackBody("sfl-1", "ACCEPTED"), c.headers)
		if rr.Code != c.want {
			t.Errorf("%s: %d %s", c.name, rr.Code, rr.Body)
		}
		if c.want == http.StatusForbidden && fa.ackCalls != 0 {
			t.Errorf("%s: a refused attestation reached the store", c.name)
		}
		if c.want == http.StatusCreated && (fa.ackCalls != 1 || len(fa.drafts) != 1 || fa.drafts[0].EventType != "share_filing.accepted") {
			t.Errorf("%s: store calls %d events %+v", c.name, fa.ackCalls, fa.drafts)
		}
	}
}

func TestReviewAndResolve_AreIndependentToo_AndTheReviewNeedsAVerifiedArtifact(t *testing.T) {
	reviewPath := "/v1/share-transactions/t1/filings/sfl-1/acknowledgement-reviews"
	body := ackBody("sfl-1", "ACCEPTED")
	review := map[string]interface{}{"submission_id": "sfl-1", "scope": "SHARE_ISSUE", "authority_reference": body["authority_reference"],
		"received_at": body["received_at"], "document_hash": body["document_hash"], "source_artifact_ref": body["source_artifact_ref"]}
	verified := &fakeDocChecker{res: recordchecks.Result{Result: domain.CheckVerified}}

	fa := newAttest()
	if rr := doAs(attestRouter(fa, &recordingAuthz{}, verified, ""), "submitter-1", "POST", reviewPath, review, nil); rr.Code != http.StatusForbidden || fa.reviewCalls != 0 {
		t.Fatalf("the submitter reviewing their own filing: %d", rr.Code)
	}
	fa = newAttest()
	if rr := doAs(attestRouter(fa, &recordingAuthz{}, verified, ""), "reviewer-2", "POST", reviewPath, review, nil); rr.Code != http.StatusCreated ||
		len(fa.events) != 1 || fa.events[0].EventType != "share_filing.reviewed" {
		t.Fatalf("independent review: %d %s %+v", rr.Code, rr.Body, fa.events)
	}
	// A vault that cannot confirm the artifact does not produce a review: the acknowledgement would rest on nothing.
	for _, res := range []string{domain.CheckMismatch, domain.CheckNotFound, domain.CheckNotChecked} {
		fa = newAttest()
		dc := &fakeDocChecker{res: recordchecks.Result{Result: res}}
		if rr := doAs(attestRouter(fa, &recordingAuthz{}, dc, ""), "reviewer-2", "POST", reviewPath, review, nil); rr.Code != http.StatusUnprocessableEntity || fa.reviewCalls != 0 {
			t.Errorf("vault %s: %d reviews recorded %d", res, rr.Code, fa.reviewCalls)
		}
	}
	// A review of another submission is a wrong correlation.
	wrong := map[string]interface{}{}
	for k, v := range review {
		wrong[k] = v
	}
	wrong["submission_id"] = "sfl-OTHER"
	fa = newAttest()
	if rr := doAs(attestRouter(fa, &recordingAuthz{}, verified, ""), "reviewer-2", "POST", reviewPath, wrong, nil); rr.Code != http.StatusConflict || fa.reviewCalls != 0 {
		t.Fatalf("wrong submission id: %d", rr.Code)
	}

	// Resolving an unknown outcome needs a different person from the one who recorded the timeout.
	resolvePath := "/v1/share-transactions/t1/filings/sfl-1/resolve"
	rb := map[string]interface{}{"outcome": "NOT_RECEIVED", "reason": "registry confirms it holds nothing", "resolved_on": "2026-02-05"}
	fa = newAttest()
	if rr := doAs(attestRouter(fa, &recordingAuthz{}, verified, ""), "submitter-1", "POST", resolvePath, rb, nil); rr.Code != http.StatusForbidden || fa.resolveCalls != 0 {
		t.Fatalf("self-resolution: %d", rr.Code)
	}
	if rr := doAs(attestRouter(fa, &recordingAuthz{}, verified, ""), "clerk-2", "POST", resolvePath, rb, nil); rr.Code != http.StatusCreated ||
		len(fa.events) != 1 || fa.events[0].EventType != "share_filing.resolved" {
		t.Fatalf("independent resolution: %d %s", rr.Code, rr.Body)
	}
	fa = newAttest()
	fa.resolveErr = domain.ErrShareFilingNotPending
	if rr := doAs(attestRouter(fa, &recordingAuthz{}, verified, ""), "clerk-2", "POST", resolvePath, rb, nil); rr.Code != http.StatusConflict {
		t.Fatalf("resolving a submission that is not PENDING: %d", rr.Code)
	}
}

func TestAcknowledge_WrongCorrelationAndMissingReviewAreDenied(t *testing.T) {
	// The body names a different submission than the path.
	fa := newAttest()
	if rr := doAs(attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{}, ""), "clerk-2", "POST", ackPath, ackBody("sfl-OTHER", "ACCEPTED"), nil); rr.Code != http.StatusConflict || fa.ackCalls != 0 {
		t.Fatalf("submission_id other than the path: %d", rr.Code)
	}
	// The store refuses a scope that is not the filing's, a missing review, and a review that says something else.
	for err, want := range map[error]int{
		domain.ErrFilingCorrelation: http.StatusConflict, domain.ErrAckReviewRequired: http.StatusUnprocessableEntity,
		domain.ErrAckReviewMismatch: http.StatusUnprocessableEntity, domain.ErrAttestationNotIndependent: http.StatusForbidden,
	} {
		fa = newAttest()
		fa.ackErr = err
		if rr := doAs(attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{}, ""), "clerk-2", "POST", ackPath, ackBody("sfl-1", "ACCEPTED"), nil); rr.Code != want {
			t.Errorf("%v: %d want %d", err, rr.Code, want)
		}
	}
	// A body without the attestation record is not an acknowledgement at all.
	bare := map[string]interface{}{"outcome": "ACCEPTED", "registry_ref": "ACK-1", "decided_on": "2026-02-03"}
	fa = newAttest()
	if rr := doAs(attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{}, ""), "clerk-2", "POST", ackPath, bare, nil); rr.Code != http.StatusBadRequest || fa.ackCalls != 0 {
		t.Fatalf("bare acknowledgement: %d", rr.Code)
	}
}

func signed(body []byte) string {
	m := hmac.New(sha256.New, []byte(callbackSecret))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

func callbackRequest(t *testing.T, h http.Handler, body map[string]interface{}, mutate func(*http.Request, []byte)) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", "/v1/registry-callbacks/share-filings", bytes.NewReader(raw))
	req.Header.Set("X-Tenant-Id", "tenant-test-01")
	req.Header.Set("X-Workload-Id", "wl-registry")
	req.Header.Set("X-Registry-Signature", signed(raw))
	if mutate != nil {
		mutate(req, raw)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func cbBody() map[string]interface{} {
	return map[string]interface{}{"callback_id": "cb-1", "filing_id": "sfl-1", "subject_id": "t1", "registry_ref": "REG-1",
		"transport_status": "STATUS_REPORTED", "reported_outcome": "ACCEPTED", "occurred_at": "2026-02-02T10:00:00Z"}
}

// A callback records transport evidence and nothing else: it cannot create an acceptance, and an unsigned, duplicate
// or wrongly correlated one cannot either.
func TestRegistryCallback_RecordsTransportEvidenceOnly(t *testing.T) {
	fa := newAttest()
	h := attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{}, callbackSecret)

	rr := callbackRequest(t, h, cbBody(), nil)
	var out map[string]interface{}
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	if rr.Code != http.StatusCreated || out["acknowledgement_created"] != false || out["evidence_kind"] != "TRANSPORT_ONLY" {
		t.Fatalf("callback: %d %s", rr.Code, rr.Body)
	}
	// Even a callback that reports ACCEPTED leaves the answer to a human: no acknowledgement, no review, no resolution.
	if fa.ackCalls != 0 || fa.reviewCalls != 0 || fa.resolveCalls != 0 {
		t.Fatalf("a callback must not attest: ack %d review %d resolve %d", fa.ackCalls, fa.reviewCalls, fa.resolveCalls)
	}
	if len(fa.events) != 1 || fa.events[0].EventType != "share_filing.transport_received" {
		t.Fatalf("events: %+v", fa.events)
	}
	for _, e := range fa.events {
		if strings.Contains(e.EventType, "accepted") {
			t.Fatalf("a callback announced an acceptance: %s", e.EventType)
		}
	}

	// Unsigned, wrongly signed and signed over a different body: all refused, nothing recorded.
	fa = newAttest()
	h = attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{}, callbackSecret)
	for name, mut := range map[string]func(*http.Request, []byte){
		"unsigned":      func(r *http.Request, _ []byte) { r.Header.Del("X-Registry-Signature") },
		"bad signature": func(r *http.Request, _ []byte) { r.Header.Set("X-Registry-Signature", strings.Repeat("0", 64)) },
		"not hex":       func(r *http.Request, _ []byte) { r.Header.Set("X-Registry-Signature", "zzzz") },
		"other body":    func(r *http.Request, _ []byte) { r.Header.Set("X-Registry-Signature", signed([]byte(`{}`))) },
	} {
		if rr := callbackRequest(t, h, cbBody(), mut); rr.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d", name, rr.Code)
		}
	}
	// A person cannot use the callback path, and a callback needs a workload identity.
	if rr := callbackRequest(t, h, cbBody(), func(r *http.Request, _ []byte) { r.Header.Set("X-Principal-Id", "user-alice") }); rr.Code != http.StatusForbidden {
		t.Errorf("human on the callback path: %d", rr.Code)
	}
	if rr := callbackRequest(t, h, cbBody(), func(r *http.Request, _ []byte) { r.Header.Del("X-Workload-Id") }); rr.Code != http.StatusUnauthorized {
		t.Errorf("no workload identity: %d", rr.Code)
	}
	if fa.callbackCalls != 0 {
		t.Fatalf("a refused callback reached the store %d times", fa.callbackCalls)
	}
	// With no secret configured every callback is refused: fail closed.
	if rr := callbackRequest(t, attestRouter(newAttest(), &recordingAuthz{}, &fakeDocChecker{}, ""), cbBody(), nil); rr.Code != http.StatusServiceUnavailable {
		t.Errorf("no secret configured: %d", rr.Code)
	}
	// Wrong correlation (another change, another registry ref, an unknown filing) is denied.
	for _, err := range []error{domain.ErrCallbackCorrelation, domain.ErrShareFilingNotFound} {
		fa = newAttest()
		fa.callbackErr = err
		if rr := callbackRequest(t, attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{}, callbackSecret), cbBody(), nil); rr.Code != http.StatusConflict {
			t.Errorf("%v: %d", err, rr.Code)
		}
	}
	// A duplicate callback records nothing new and announces nothing.
	fa = newAttest()
	fa.callbackDup = true
	rr = callbackRequest(t, attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{}, callbackSecret), cbBody(), nil)
	if rr.Code != http.StatusOK || len(fa.events) != 0 {
		t.Fatalf("duplicate: %d events %+v", rr.Code, fa.events)
	}
	// A transport status that means "accepted" does not exist.
	bad := cbBody()
	bad["transport_status"] = "ACCEPTED"
	if rr := callbackRequest(t, attestRouter(newAttest(), &recordingAuthz{}, &fakeDocChecker{}, callbackSecret), bad, nil); rr.Code != http.StatusBadRequest {
		t.Errorf("accepted as a transport status: %d", rr.Code)
	}
}

func TestFilingList_StatesStagesAndDoesNotInferLegalEffectiveness(t *testing.T) {
	fa := newAttest()
	fa.ref.Status = "REGISTERED"
	rr := do(attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{}, ""), "GET", "/v1/share-transactions/t1/filings", nil)
	var out map[string]interface{}
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	if rr.Code != http.StatusOK || out["legal_effectiveness"] != "UNVERIFIED" || out["register_change_status"] != "REGISTERED" || out["transport_events"] == nil {
		t.Fatalf("list: %d %s", rr.Code, rr.Body)
	}
}

// Q6.

const linkPath = "/v1/evidence-links/evd-1"

func supersedeBody() map[string]interface{} {
	return map[string]interface{}{"disposition": "SUPERSEDED", "reason": "wrong instrument attached", "effective_date": "2026-03-01",
		"source": "audit finding 12", "successor": map[string]interface{}{"evidence_type": "TRANSFER_INSTRUMENT",
			"document_ref": "vault://documents/versions/v2", "digest_sha256": strings.Repeat("cd", 32)}}
}

func TestSupersedeEvidenceLink_StaleVersionIs409AndNothingIsWritten(t *testing.T) {
	fa := newAttest() // the link is at link_version 3
	h := attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{res: recordchecks.Result{Result: domain.CheckVerified}}, "")

	stale := supersedeBody()
	stale["expected_version"] = 2
	rr := do(h, "POST", linkPath+"/supersessions", stale)
	var out map[string]interface{}
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	if rr.Code != http.StatusConflict || out["code"] != "version_conflict" || out["row_version"] != float64(3) || fa.proposeCalls != 0 {
		t.Fatalf("stale version: %d %s calls %d", rr.Code, rr.Body, fa.proposeCalls)
	}
	// The same through the store, which compares under the lock.
	fa.proposeErr = &domain.VersionConflict{Expected: 3, Current: 4}
	current := supersedeBody()
	current["expected_version"] = 3
	if rr := do(h, "POST", linkPath+"/supersessions", current); rr.Code != http.StatusConflict {
		t.Fatalf("store-side conflict: %d", rr.Code)
	}
	fa = newAttest()
	h = attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{res: recordchecks.Result{Result: domain.CheckVerified}}, "")
	if rr := do(h, "POST", linkPath+"/supersessions", current); rr.Code != http.StatusCreated || fa.proposeCalls != 1 ||
		len(fa.events) != 1 || fa.events[0].EventType != "register_evidence.supersession_proposed" {
		t.Fatalf("current version: %d %s events %+v", rr.Code, rr.Body, fa.events)
	}
	// A successor the vault contradicts is refused; a dispute carries none.
	for _, res := range []string{domain.CheckMismatch, domain.CheckNotFound} {
		fa = newAttest()
		if rr := do(attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{res: recordchecks.Result{Result: res}}, ""), "POST", linkPath+"/supersessions", supersedeBody()); rr.Code != http.StatusUnprocessableEntity || fa.proposeCalls != 0 {
			t.Errorf("vault %s: %d", res, rr.Code)
		}
	}
	fa = newAttest()
	dispute := map[string]interface{}{"disposition": "DISPUTED", "reason": "contested", "effective_date": "2026-03-01", "source": "secretary"}
	if rr := do(attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{}, ""), "POST", linkPath+"/supersessions", dispute); rr.Code != http.StatusCreated {
		t.Fatalf("dispute: %d %s", rr.Code, rr.Body)
	}
	// Superseding something already superseded is a conflict; an unknown link is 404; authorisation is on the link's entity.
	fa = newAttest()
	fa.proposeErr = domain.ErrEvidenceLinkNotActive
	if rr := do(attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{}, ""), "POST", linkPath+"/supersessions", dispute); rr.Code != http.StatusConflict {
		t.Fatalf("not active: %d", rr.Code)
	}
	fa = newAttest()
	fa.linkErr = domain.ErrEvidenceLinkNotFound
	if rr := do(attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{}, ""), "POST", linkPath+"/supersessions", dispute); rr.Code != http.StatusNotFound {
		t.Fatalf("not found: %d", rr.Code)
	}
	az := &recordingAuthz{deny: map[string]bool{"REGISTER_EVIDENCE_RECORD": true}}
	if rr := do(attestRouter(newAttest(), az, &fakeDocChecker{}, ""), "POST", linkPath+"/supersessions", dispute); rr.Code != http.StatusForbidden {
		t.Fatalf("denied: %d", rr.Code)
	}
}

func TestApproveSupersession_NeedsASecondPerson_AndAnnouncesAManifestRebuild(t *testing.T) {
	path := linkPath + "/supersessions/lke-1/approve"
	fa := newAttest()
	fa.approveErr = domain.ErrAttestationNotIndependent
	if rr := do(attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{}, ""), "POST", path, nil); rr.Code != http.StatusForbidden {
		t.Fatalf("the proposer approving: %d", rr.Code)
	}
	fa = newAttest()
	rr := doAs(attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{}, ""), "reviewer-2", "POST", path, nil, nil)
	if rr.Code != http.StatusCreated || len(fa.events) != 1 || fa.events[0].EventType != "register_evidence.superseded" {
		t.Fatalf("approval: %d %s events %+v", rr.Code, rr.Body, fa.events)
	}
	if p, _ := json.Marshal(fa.events[0].Payload); !strings.Contains(string(p), `"manifest_rebuild_required":true`) {
		t.Fatalf("the event must say readiness manifests are rebuilt as new versions: %s", p)
	}
	for err, want := range map[error]int{domain.ErrSupersessionDecided: http.StatusConflict, domain.ErrSupersessionNotFound: http.StatusNotFound,
		&domain.VersionConflict{Expected: 3, Current: 4}: http.StatusConflict} {
		fa = newAttest()
		fa.approveErr = err
		if rr := doAs(attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{}, ""), "reviewer-2", "POST", path, nil, nil); rr.Code != want {
			t.Errorf("%v: %d want %d", err, rr.Code, want)
		}
	}
	// A stale expected_version never reaches the store.
	fa = newAttest()
	if rr := doAs(attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{}, ""), "reviewer-2", "POST", path, map[string]interface{}{"expected_version": 1}, nil); rr.Code != http.StatusConflict || fa.approveCalls != 0 {
		t.Fatalf("stale approval: %d", rr.Code)
	}
}

func TestRestrictedLink_IsHiddenFromNormalReadsAndTheEventCarriesNoDocument(t *testing.T) {
	// The store should not return it; if it ever did, the handler still would not show it.
	fa := newAttest()
	fa.evidence = []domain.RegisterEvidence{
		{EvidenceID: "evd-ok", LinkStatus: domain.LinkActive, LinkVersion: 1},
		{EvidenceID: "evd-old", LinkStatus: domain.LinkSuperseded, LinkVersion: 2},
		{EvidenceID: "evd-restricted", LinkStatus: domain.LinkRestricted, LinkVersion: 2, DocumentRef: "vault://passport-scan"},
	}
	rr := do(attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{}, ""), "GET", "/v1/share-transactions/t1/evidence-attachments", nil)
	var out struct {
		Evidence []domain.RegisterEvidence `json:"evidence"`
		Count    int                       `json:"count"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	if rr.Code != http.StatusOK || out.Count != 2 || strings.Contains(rr.Body.String(), "passport") {
		t.Fatalf("list: %d %s", rr.Code, rr.Body)
	}
	for _, e := range out.Evidence {
		if e.EvidenceID == "evd-old" && e.ActivelyRelied {
			t.Fatal("a superseded link is kept but not actively relied upon")
		}
	}
	// A restricted link answers 404 to every command: it is gone from normal reads.
	fa = newAttest()
	fa.link.LinkStatus = domain.LinkRestricted
	for _, p := range []string{linkPath + "/supersessions", linkPath + "/restrict"} {
		body := supersedeBody()
		if strings.HasSuffix(p, "restrict") {
			body = map[string]interface{}{"restriction_class": "PERSONAL_DATA", "reason": "r"}
		}
		if rr := do(attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{}, ""), "POST", p, body); rr.Code != http.StatusNotFound {
			t.Errorf("%s on a restricted link: %d", p, rr.Code)
		}
	}
	// Restricting emits an event for privacy / security that carries no document reference or digest, and deletes nothing.
	fa = newAttest()
	rr = do(attestRouter(fa, &recordingAuthz{}, &fakeDocChecker{}, ""), "POST", linkPath+"/restrict",
		map[string]interface{}{"restriction_class": "PERSONAL_DATA", "reason": "identity document attached by mistake", "expected_version": 3})
	if rr.Code != http.StatusCreated || len(fa.events) != 1 || fa.events[0].EventType != "register_evidence.restricted" {
		t.Fatalf("restrict: %d %s events %+v", rr.Code, rr.Body, fa.events)
	}
	p, _ := json.Marshal(fa.events[0].Payload)
	if strings.Contains(string(p), "document_ref") || strings.Contains(string(p), "digest") || !strings.Contains(string(p), `"deletion_performed":false`) {
		t.Fatalf("restriction event payload: %s", p)
	}
	if rr := do(attestRouter(newAttest(), &recordingAuthz{}, &fakeDocChecker{}, ""), "POST", linkPath+"/restrict",
		map[string]interface{}{"restriction_class": "PERSONAL_DATA", "reason": "r", "expected_version": 1}); rr.Code != http.StatusConflict {
		t.Fatalf("stale restrict: %d", rr.Code)
	}
	if rr := do(attestRouter(newAttest(), &recordingAuthz{}, &fakeDocChecker{}, ""), "POST", linkPath+"/restrict",
		map[string]interface{}{"restriction_class": "DELETE_IT", "reason": "r"}); rr.Code != http.StatusBadRequest {
		t.Fatalf("delete is not a restriction class: %d", rr.Code)
	}
}
