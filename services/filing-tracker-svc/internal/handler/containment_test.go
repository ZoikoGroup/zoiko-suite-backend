package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/filing-tracker-svc/internal/containment"
	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/middleware"
	"zoiko.io/filing-tracker-svc/internal/store"
)

// Round 2 Q13 / L21 at the handler: a containment switch only blocks; every command it does not block meets its normal gates.
// Only certification-type commands are gated (PERMIT_EVIDENCE_VERIFICATION, PERMIT_CONFLICT_RESOLUTION). Recording an act of an
// authority (L13) and an ENTITY_INITIATED suspension are never gated.

// allowGuard is the "nothing is contained" guard the legacy tests use; production wires the PostgreSQL store.
type allowGuard struct{}

func (allowGuard) Check(context.Context, string, containment.CommandClass) error { return nil }

// scopedGuard contains one (entity, class) pair, or fails as if the configuration could not be read.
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

// containEverything refuses every question it is asked (an engaged tenant-wide switch looks like this to a handler).
type containEverything struct {
	asked []string
}

func (g *containEverything) Check(_ context.Context, entity string, class containment.CommandClass) error {
	g.asked = append(g.asked, entity+"/"+string(class))
	return &containment.ContainedError{SwitchID: "tcsw-1", Class: class, Purpose: "test"}
}

// containFake is the lifecycle fake plus the two authority-act recording commands, so the ungated paths can be driven to
// the store.
type containFake struct {
	*fakeLifecycleStore
}

func (f *containFake) RejectPermitApplication(_ context.Context, _ string, _ domain.RejectApplicationRequest, _ string, _ store.EventMeta) (*domain.Permit, error) {
	f.called = append(f.called, "reject-application")
	return f.permit, nil
}
func (f *containFake) RecordAuthorityFact(_ context.Context, _ string, _ domain.AuthorityFactRequest, _ string, _ store.EventMeta) (*domain.AuthorityFact, *domain.PermitConflict, error) {
	f.called = append(f.called, "authority-fact")
	return &domain.AuthorityFact{FactID: "paf-1"}, nil, nil
}

func containRig(g containment.Guard) (*containFake, *recordingAuthz, http.Handler) {
	f := &containFake{&fakeLifecycleStore{fakePermitStore: &fakePermitStore{permit: livePermit()}}}
	az := &recordingAuthz{}
	h := New(newMockStore(), az, zap.NewNop())
	if g != nil {
		h.WithContainmentGuard(g)
	}
	p := NewPermitHandler(h, f)
	p.now = func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) }
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	RegisterRoutes(r, h)
	RegisterPermitRoutes(r, p)
	return f, az, r
}

const (
	verifyPath  = "/v1/permits/prm-1/evidence/pre-9/verify"
	resolvePath = "/v1/permits/prm-1/conflicts/pcf-1/resolve"
	verifyBody  = `{"status":"VERIFIED"}`
	resolveBody = `{"resolution":"x","evidence_ref":"e"}`
)

func TestContainment_NoGuardWired_RefusesContainedCommands_DefaultDeny(t *testing.T) {
	f, _, h := containRig(nil)
	for name, c := range map[string][2]string{"verify": {verifyPath, verifyBody}, "resolve": {resolvePath, resolveBody}} {
		w := do(t, h, http.MethodPost, c[0], "p1", c[1])
		if w.Code != http.StatusServiceUnavailable || code(t, w) != "containment_unavailable" {
			t.Fatalf("%s without a guard: want 503 containment_unavailable, got %d %s", name, w.Code, w.Body.String())
		}
	}
	if f.verified != "" {
		t.Fatal("a refused command reached the store")
	}
}

func TestContainment_ConfigurationError_DeniesRatherThanAllows(t *testing.T) {
	f, _, h := containRig(&scopedGuard{err: containment.ErrUnavailable})
	w := do(t, h, http.MethodPost, verifyPath, "p1", verifyBody)
	if w.Code != http.StatusServiceUnavailable || code(t, w) != "containment_unavailable" || f.verified != "" {
		t.Fatalf("guard error must deny: %d %s verified=%q", w.Code, w.Body.String(), f.verified)
	}
}

func TestContainment_EngagedBlocksOnlyItsClassAndEntity(t *testing.T) {
	g := &scopedGuard{entity: "le-1", class: containment.ClassPermitEvidenceVerification}
	f, _, h := containRig(g)

	w := do(t, h, http.MethodPost, verifyPath, "p1", verifyBody)
	if w.Code != http.StatusLocked || code(t, w) != "containment_active" || f.verified != "" {
		t.Fatalf("contained verification: want 423 containment_active and nothing recorded, got %d %s", w.Code, w.Body.String())
	}
	// the other class on the same entity is untouched: it reaches the store (which answers independence here), not 423
	w = do(t, h, http.MethodPost, resolvePath, "p1", resolveBody)
	if w.Code == http.StatusLocked || code(t, w) != "independent_actor_required" {
		t.Fatalf("a PERMIT_EVIDENCE_VERIFICATION switch blocked conflict resolution: %d %s", w.Code, w.Body.String())
	}
	// another entity is untouched
	g.entity = "le-other"
	if w = do(t, h, http.MethodPost, verifyPath, "p1", verifyBody); w.Code != http.StatusCreated {
		t.Fatalf("a switch on another entity blocked this one: %d %s", w.Code, w.Body.String())
	}
	// the conflict-resolution class blocks resolution, not verification
	g.entity, g.class = "le-1", containment.ClassPermitConflictResolution
	if w = do(t, h, http.MethodPost, resolvePath, "p1", resolveBody); w.Code != http.StatusLocked {
		t.Fatalf("contained conflict resolution: %d %s", w.Code, w.Body.String())
	}
	if w = do(t, h, http.MethodPost, verifyPath, "p1", `{"status":"VERIFIED"}`); w.Code != http.StatusCreated {
		t.Fatalf("a PERMIT_CONFLICT_RESOLUTION switch blocked verification: %d", w.Code)
	}
}

func TestContainment_GuardIsAskedWithThePermitsEntity_AfterAuthorization(t *testing.T) {
	g := &scopedGuard{}
	_, az, h := containRig(g)
	do(t, h, http.MethodPost, verifyPath, "p1", verifyBody)
	if len(g.asked) != 1 || g.asked[0] != "le-1/PERMIT_EVIDENCE_VERIFICATION" {
		t.Fatalf("guard asked %v, want the permit's own entity and class", g.asked)
	}
	// authorization is decided first: a denied caller learns nothing about containment
	g2 := &containEverything{}
	_, az2, h2 := containRig(g2)
	az2.err = errors.New("authz down")
	w := do(t, h2, http.MethodPost, verifyPath, "p1", verifyBody)
	if w.Code == http.StatusLocked || len(g2.asked) != 0 {
		t.Fatalf("containment was consulted before authorization: %d asked=%v", w.Code, g2.asked)
	}
	_ = az
}

// L13 and the design's scope decision: nothing but the two certification commands consults the guard. Recording an act of an
// authority and an entity-initiated suspension stay open even when every class is contained.
func TestContainment_AuthorityActsAndEntitySuspensionAreNeverGated(t *testing.T) {
	for _, scope := range []string{""} {
		g := &containEverything{}
		f, _, h := containRig(g)
		open := []struct{ name, path, body string }{
			{"record AUTHORITY_ORDERED act (rejection of an application)", "/v1/permits/prm-1/reject", `{"reason":"r","evidence_ref":"e"}`},
			{"record authority fact", "/v1/permits/prm-1/authority-facts", `{"field":"PERMIT_NO","value":"X1","source":"register","evidence_ref":"e"}`},
			{"ENTITY_INITIATED suspension", "/v1/permits/prm-1/change-requests", `{"kind":"SUSPEND","reason":"r","authority_action":"ENTITY_INITIATED"}`},
			{"AUTHORITY_ORDERED suspension", "/v1/permits/prm-1/change-requests", `{"kind":"SUSPEND","reason":"r","authority_action":"AUTHORITY_ORDERED","evidence_ref":"e"}`},
			{"approve a change request", "/v1/permits/prm-1/change-requests/pcr-1/approve", `{}`},
			{"surrender", "/v1/permits/prm-1/surrender", `{"reason":"r"}`},
			{"record expiry", "/v1/permits/prm-1/expiry", `{}`},
		}
		for _, c := range open {
			w := do(t, h, http.MethodPost, c.path, "p1", c.body)
			if w.Code == http.StatusLocked || code(t, w) == "containment_unavailable" || code(t, w) == "containment_active" {
				t.Errorf("scope %q: %s was refused by containment: %d %s", scope, c.name, w.Code, w.Body.String())
			}
		}
		if len(g.asked) != 0 {
			t.Errorf("scope %q: ungated commands consulted the containment guard: %v", scope, g.asked)
		}
		want := map[string]bool{"reject-application": true, "authority-fact": true, "surrender": true}
		for _, c := range f.called {
			delete(want, c)
		}
		if len(want) != 0 {
			t.Errorf("scope %q: the recording commands did not reach the store (%v), so the test proved nothing", scope, f.called)
		}
		if len(f.requested) != 2 {
			t.Errorf("scope %q: both suspension requests must reach the store, got %d", scope, len(f.requested))
		}
	}
}

func TestContainment_FilingRequirementCommandsAndReadsAreNeverGated(t *testing.T) {
	g := &containEverything{}
	_, _, h := containRig(g)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/v1/permits/prm-1", ""},
		{http.MethodGet, "/v1/filing-tracker/requirements/f-none", ""},
		{http.MethodPost, "/v1/filing-tracker/requirements/f-none/confirm", `{}`},
		{http.MethodPost, "/v1/filing-tracker/requirements/f-none/reject", `{}`},
	} {
		w := do(t, h, c.method, c.path, "p1", c.body)
		if w.Code == http.StatusLocked || code(t, w) == "containment_unavailable" {
			t.Errorf("%s %s refused by containment: %d", c.method, c.path, w.Code)
		}
	}
	if len(g.asked) != 0 {
		t.Errorf("reads / evidence capture consulted the guard: %v", g.asked)
	}
}

// containedCalls lists, per source file, the containment classes each non-test file of this package gates on. If someone
// gates another command the list changes and this test fails: widening the gate set is a scope decision (Q6), not a refactor.
func TestContainment_OnlyTheTwoCertificationCommandsConsultTheGuard(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	re := regexp.MustCompile(`\.contained\([^)]*containment\.(Class\w+)\)`)
	var found []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, _ := os.ReadFile(f)
		for _, m := range re.FindAllStringSubmatch(string(b), -1) {
			found = append(found, f+":"+m[1])
		}
	}
	sort.Strings(found)
	want := []string{"permit_lifecycle.go:ClassPermitConflictResolution", "permit_lifecycle.go:ClassPermitEvidenceVerification"}
	if strings.Join(found, ",") != strings.Join(want, ",") {
		t.Fatalf("gated call sites %v, want %v", found, want)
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

func codeOfBody(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	c, _ := m["code"].(string)
	return c
}

func TestContainmentAPI_UnwiredIsUnavailable_DeniedIsForbidden_VersionIsMandatory(t *testing.T) {
	approve := func(r chi.Router, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/containment-switches/s1/approve", strings.NewReader(body))
		req.Header.Set("X-Tenant-Id", "t1")
		req.Header.Set("X-Principal-Id", "p1")
		r.ServeHTTP(w, req)
		return w
	}
	if w := approve(containmentAPIRouter(&containment.API{}), `{"expected_version":1}`); w.Code != http.StatusServiceUnavailable || codeOfBody(t, w) != "containment_unavailable" {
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
	if w := approve(containmentAPIRouter(api), `{"expected_version":1}`); w.Code != http.StatusForbidden || fb.approveCalls != 0 || len(asked) != 1 || asked[0] != "le-A/CONTAINMENT_SWITCH_APPROVE" {
		t.Fatalf("denied approve: %d calls=%d asked=%v", w.Code, fb.approveCalls, asked)
	}

	api.Authorize = func(context.Context, string, string, string) error { return nil }
	if w := approve(containmentAPIRouter(api), `{}`); w.Code != http.StatusPreconditionRequired || codeOfBody(t, w) != "expected_version_required" || fb.approveCalls != 0 {
		t.Fatalf("approve without expected_version: %d %s", w.Code, w.Body.String())
	}

	api.Authorize = func(context.Context, string, string, string) error { return errors.New("authz down") }
	if w := approve(containmentAPIRouter(api), `{"expected_version":1}`); w.Code != http.StatusServiceUnavailable || fb.approveCalls != 0 {
		t.Fatalf("authorization outage must refuse: %d", w.Code)
	}
}

// the routes themselves are never gated by a class: a contained entity can still run the review / restore flow
func TestContainmentAPI_RoutesAreNotThemselvesGated(t *testing.T) {
	fb := &fakeBackend{sw: &containment.Switch{SwitchID: "s1", LegalEntityID: "le-1", Status: containment.StatusProposed, RowVersion: 1}}
	api := &containment.API{Backend: fb, Authorize: func(context.Context, string, string, string) error { return nil }}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/containment-switches/s1/approve", strings.NewReader(`{"expected_version":1}`))
	req.Header.Set("X-Tenant-Id", "t1")
	req.Header.Set("X-Principal-Id", "p1")
	containmentAPIRouter(api).ServeHTTP(w, req)
	if w.Code != http.StatusOK || fb.approveCalls != 1 {
		t.Fatalf("approve: %d %s", w.Code, w.Body.String())
	}
}
