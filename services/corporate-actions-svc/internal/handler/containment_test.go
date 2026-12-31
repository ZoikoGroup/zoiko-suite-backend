package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/containment"
	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/middleware"
	"zoiko.io/corporate-actions-svc/internal/recordchecks"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// Round 2 Q13 for self-certified share filing certification (acknowledge, acknowledgement review, resolve).

// allowGuard is the "nothing is contained" guard the legacy tests use; production wires the PostgreSQL store.
type allowGuard struct{}

func (allowGuard) Check(context.Context, string, containment.CommandClass) error { return nil }

type scopedGuard struct {
	entity string
	class  containment.CommandClass
	err    error
	asked  []string
}

func (g *scopedGuard) Check(_ context.Context, entity string, class containment.CommandClass) error {
	g.asked = append(g.asked, entity+"/"+string(class))
	if g.err != nil {
		return g.err
	}
	if entity == g.entity && class == g.class {
		return &containment.ContainedError{SwitchID: "csw-1", Class: class, Purpose: "test"}
	}
	return nil
}

func codeOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	c, _ := m["code"].(string)
	return c
}

// containedRouter is attestRouter with the containment guard under test (nil: none wired). The authoriser grants all.
func containedRouter(fa *fakeAttest, g containment.Guard, secret string) http.Handler {
	base := New(newStubStore(), &recordingAuthz{}, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop())
	base.guard = g
	r := chi.NewRouter()
	shareH := NewShareRegister(base, &fakeShares{})
	RegisterShareRegisterRoutes(r, shareH)
	verified := &fakeDocChecker{res: recordchecks.Result{Result: domain.CheckVerified}}
	RegisterRegisterEvidenceRoutes(r, NewRegisterEvidenceHandler(shareH, fa).WithChecks(verified).WithCallbackAuth(testVerifier(secret), newFakeNonces()).WithCallbackWorkloads([]string{"wl-registry"}))
	return r
}

const (
	revPath = "/v1/share-transactions/t1/filings/sfl-1/acknowledgement-reviews"
	resPath = "/v1/share-transactions/t1/filings/sfl-1/resolve"
)

func reviewBody() map[string]interface{} {
	b := ackBody("sfl-1", "ACCEPTED")
	return map[string]interface{}{"submission_id": "sfl-1", "scope": "SHARE_ISSUE", "authority_reference": b["authority_reference"],
		"received_at": b["received_at"], "document_hash": b["document_hash"], "source_artifact_ref": b["source_artifact_ref"]}
}

func resolveBody() map[string]interface{} {
	return map[string]interface{}{"outcome": "NOT_RECEIVED", "reason": "registry confirms it holds nothing", "resolved_on": "2026-02-05"}
}

func calls(fa *fakeAttest) int { return fa.ackCalls + fa.reviewCalls + fa.resolveCalls }

func TestContainment_NoGuardWired_RefusesCertification_DefaultDeny(t *testing.T) {
	for name, g := range map[string]containment.Guard{"nil guard": nil, "store without database": (*containment.Store)(nil)} {
		fa := newAttest()
		h := containedRouter(fa, g, "")
		for path, body := range map[string]map[string]interface{}{ackPath: ackBody("sfl-1", "ACCEPTED"), revPath: reviewBody(), resPath: resolveBody()} {
			if rr := doAs(h, "clerk-2", "POST", path, body, nil); rr.Code != http.StatusServiceUnavailable || codeOf(t, rr) != "containment_unavailable" {
				t.Fatalf("%s %s: want 503 containment_unavailable, got %d %s", name, path, rr.Code, rr.Body)
			}
		}
		if calls(fa) != 0 {
			t.Fatalf("%s: a refused certification reached the store", name)
		}
	}
}

func TestContainment_ConfigurationError_DeniesRatherThanAllows(t *testing.T) {
	for _, err := range []error{containment.ErrUnavailable, errors.New("db down")} {
		fa := newAttest()
		h := containedRouter(fa, &scopedGuard{err: err}, "")
		if rr := doAs(h, "clerk-2", "POST", ackPath, ackBody("sfl-1", "ACCEPTED"), nil); rr.Code != http.StatusServiceUnavailable || fa.ackCalls != 0 {
			t.Fatalf("guard error %v must deny: %d %s", err, rr.Code, rr.Body)
		}
	}
}

// There is no release flag on share filing certification in this service: the callback keyring (REGISTRY_CALLBACK_KEYS) only governs the
// callback transport. Whatever it holds (unset, set), it neither opens nor closes the certification gate.
func TestContainment_CallbackSecretUnsetOrSet_NeverBypassesTheGate(t *testing.T) {
	for _, secret := range []string{"", callbackSecret} {
		fa := newAttest()
		h := containedRouter(fa, nil, secret)
		if rr := doAs(h, "clerk-2", "POST", ackPath, ackBody("sfl-1", "ACCEPTED"), nil); rr.Code != http.StatusServiceUnavailable || fa.ackCalls != 0 {
			t.Fatalf("secret %q, no guard: %d", secret, rr.Code)
		}
		g := &scopedGuard{entity: "le-9", class: containment.ClassShareFilingCertification}
		fa = newAttest()
		h = containedRouter(fa, g, secret)
		if rr := doAs(h, "clerk-2", "POST", ackPath, ackBody("sfl-1", "ACCEPTED"), nil); rr.Code != http.StatusLocked || fa.ackCalls != 0 {
			t.Fatalf("secret %q, contained: %d", secret, rr.Code)
		}
	}
}

func TestContainment_BlocksCertificationOnly_ReadsEvidenceAndCallbackContinue(t *testing.T) {
	g := &scopedGuard{entity: "le-9", class: containment.ClassShareFilingCertification}
	fa := newAttest()
	h := containedRouter(fa, g, callbackSecret)

	for name, p := range map[string]struct {
		path string
		body map[string]interface{}
	}{"acknowledge": {ackPath, ackBody("sfl-1", "ACCEPTED")}, "review": {revPath, reviewBody()}, "resolve": {resPath, resolveBody()}} {
		rr := doAs(h, "clerk-2", "POST", p.path, p.body, nil)
		if rr.Code != http.StatusLocked || codeOf(t, rr) != "containment_active" {
			t.Errorf("contained %s: want 423 containment_active, got %d %s", name, rr.Code, rr.Body)
		}
	}
	if calls(fa) != 0 || len(fa.events) != 0 {
		t.Fatalf("a contained certification changed something: %d calls", calls(fa))
	}
	// the class-level subject lookups use the same guard with the record's own entity
	for _, a := range g.asked {
		if a != "le-9/SHARE_FILING_CERTIFICATION" {
			t.Fatalf("guard asked %v", g.asked)
		}
	}

	// the authenticated registry callback is still recorded (transport evidence), and the guard is not even asked
	asked := len(g.asked)
	rr := callbackRequest(t, h, cbBody(), nil)
	if rr.Code != http.StatusCreated || fa.callbackCalls != 1 || len(fa.events) != 1 || fa.events[0].EventType != "share_filing.transport_received" {
		t.Fatalf("in-flight callback while contained: %d %s calls=%d events=%+v", rr.Code, rr.Body, fa.callbackCalls, fa.events)
	}
	if len(g.asked) != asked {
		t.Fatal("the callback path consulted the containment guard")
	}
	// a callback must still not attest while contained
	if fa.ackCalls+fa.reviewCalls+fa.resolveCalls != 0 {
		t.Fatal("callback attested")
	}

	// submitting a filing and attaching evidence are not certification
	if rr := doAs(h, "clerk-2", "POST", "/v1/share-transactions/t1/filings", map[string]interface{}{"submitted_on": "2026-02-01", "registry_ref": "REG-1"}, nil); rr.Code == http.StatusLocked || rr.Code == http.StatusServiceUnavailable {
		t.Errorf("submit refused while contained: %d %s", rr.Code, rr.Body)
	}
	if rr := doAs(h, "clerk-2", "POST", "/v1/share-transactions/t1/evidence-attachments", map[string]interface{}{}, nil); rr.Code == http.StatusLocked || rr.Code == http.StatusServiceUnavailable {
		t.Errorf("evidence capture refused while contained: %d %s", rr.Code, rr.Body)
	}
	// reads
	for _, p := range []string{"/v1/share-transactions/t1/filings", "/v1/share-transactions/t1/acknowledgement-reviews", "/v1/share-transactions/t1/evidence-attachments"} {
		if rr := doAs(h, "clerk-2", "GET", p, nil, nil); rr.Code == http.StatusLocked || rr.Code == http.StatusServiceUnavailable {
			t.Errorf("read %s refused while contained: %d %s", p, rr.Code, rr.Body)
		}
	}
	// another legal entity is untouched
	other := &scopedGuard{entity: "le-OTHER", class: containment.ClassShareFilingCertification}
	fa = newAttest()
	if rr := doAs(containedRouter(fa, other, ""), "clerk-2", "POST", ackPath, ackBody("sfl-1", "ACCEPTED"), nil); rr.Code != http.StatusCreated || fa.ackCalls != 1 {
		t.Fatalf("a switch on another entity blocked this one: %d %s", rr.Code, rr.Body)
	}
}

// Lifting adds no bypass: with nothing contained the independence and review gates still refuse.
func TestContainment_NotContained_NormalGatesStillRefuse(t *testing.T) {
	fa := newAttest()
	fa.fctx = &domain.FilingContext{Submission: domain.ShareFiling{FilingID: "sfl-1", Kind: domain.FilingKindSubmission, RecordedBy: "user-alice"}}
	h := containedRouter(fa, allowGuard{}, "")
	if rr := doAs(h, "user-alice", "POST", ackPath, ackBody("sfl-1", "ACCEPTED"), nil); rr.Code != http.StatusForbidden || fa.ackCalls != 0 {
		t.Fatalf("self-attestation after lifting: %d", rr.Code)
	}
	fa = newAttest()
	fa.ackErr = domain.ErrAckReviewRequired
	h = containedRouter(fa, allowGuard{}, "")
	if rr := doAs(h, "clerk-2", "POST", ackPath, ackBody("sfl-1", "ACCEPTED"), nil); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing review after lifting: %d", rr.Code)
	}
	// a workload identity is still refused before containment is consulted
	g := &scopedGuard{}
	fa = newAttest()
	if rr := doAs(containedRouter(fa, g, ""), "user-bob", "POST", ackPath, ackBody("sfl-1", "ACCEPTED"), map[string]string{"X-Workload-Id": "wl-x"}); rr.Code != http.StatusForbidden || len(g.asked) != 0 {
		t.Fatalf("workload attestation: %d asked=%v", rr.Code, g.asked)
	}
}

// --- the /v1/containment-switches API ---

type fakeBackend struct {
	containment.Backend
	approveCalls int
	sw           *containment.Switch
}

func (f *fakeBackend) Get(context.Context, string) (*containment.Switch, error) { return f.sw, nil }
func (f *fakeBackend) Approve(_ context.Context, _ string, _ int64, _ containment.Audit) (*containment.Switch, error) {
	f.approveCalls++
	return f.sw, nil
}

func containmentAPIRouter(api *containment.API) chi.Router {
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	containment.Routes(r, api)
	return r
}

func TestContainmentAPI_UnwiredIsUnavailable_DeniedIsForbidden_VersionIsMandatory(t *testing.T) {
	w := httptest.NewRecorder()
	containmentAPIRouter(&containment.API{}).ServeHTTP(w, buildRequest(http.MethodPost, "/v1/containment-switches/s1/approve", map[string]any{"expected_version": 1}))
	if w.Code != http.StatusServiceUnavailable || codeOf(t, w) != "containment_unavailable" {
		t.Fatalf("unwired API: %d %s", w.Code, w.Body.String())
	}

	fb := &fakeBackend{sw: &containment.Switch{SwitchID: "s1", LegalEntityID: "le-A", Status: containment.StatusProposed, RowVersion: 1}}
	var asked []string
	api := &containment.API{Backend: fb, Authorize: func(_ context.Context, _, entity, action string) error {
		asked = append(asked, entity+"/"+action)
		if action == containment.ActionApprove {
			return containment.ErrDenied
		}
		return nil
	}}
	w = httptest.NewRecorder()
	containmentAPIRouter(api).ServeHTTP(w, buildRequest(http.MethodPost, "/v1/containment-switches/s1/approve", map[string]any{"expected_version": 1}))
	if w.Code != http.StatusForbidden || fb.approveCalls != 0 || len(asked) != 1 || asked[0] != "le-A/CONTAINMENT_SWITCH_APPROVE" {
		t.Fatalf("denied approve: %d calls=%d asked=%v", w.Code, fb.approveCalls, asked)
	}

	api.Authorize = func(context.Context, string, string, string) error { return nil }
	w = httptest.NewRecorder()
	containmentAPIRouter(api).ServeHTTP(w, buildRequest(http.MethodPost, "/v1/containment-switches/s1/approve", map[string]any{}))
	if w.Code != http.StatusPreconditionRequired || codeOf(t, w) != "expected_version_required" || fb.approveCalls != 0 {
		t.Fatalf("approve without expected_version: %d %s", w.Code, w.Body.String())
	}

	api.Authorize = func(context.Context, string, string, string) error { return errors.New("authz down") }
	w = httptest.NewRecorder()
	containmentAPIRouter(api).ServeHTTP(w, buildRequest(http.MethodPost, "/v1/containment-switches/s1/approve", map[string]any{"expected_version": 1}))
	if w.Code != http.StatusServiceUnavailable || fb.approveCalls != 0 {
		t.Fatalf("authorization outage must refuse: %d", w.Code)
	}
}

var _ = store.EvidenceSubjectRef{}
