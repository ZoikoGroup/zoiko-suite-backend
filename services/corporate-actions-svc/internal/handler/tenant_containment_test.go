package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/authz"
	"zoiko.io/corporate-actions-svc/internal/containment"
	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/middleware"
)

// L21 at the handler: the tenant-wide routes authorize their own action on the tenant, are never gated by containment
// (a contained tenant can still run the restore flow) and fail closed when authorization is unavailable. A tenant-wide
// refusal reaches every certification command (share filing and cap table), but never the registry callback or revoke.

const tenantPrincipal = "principal-test-01"

type scopeAuthz struct {
	err                      error
	principal, scope, action string
}

func (a *scopeAuthz) CheckAllowed(_ context.Context, principal, scope, action string) error {
	a.principal, a.scope, a.action = principal, scope, action
	return a.err
}

// tenantGuard is a guard whose tenant is contained by a tenant-wide switch for every entity and class. It records asks.
type tenantGuard struct{ asked []string }

func (g *tenantGuard) Check(_ context.Context, entity string, class containment.CommandClass) error {
	g.asked = append(g.asked, entity+"/"+string(class))
	return &containment.ContainedError{SwitchID: "tcsw-1", Class: class, Scope: containment.ScopeTenantWide}
}

func tenantFixture(az *scopeAuthz, g containment.Guard) chi.Router {
	h := New(newStubStore(), az, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop())
	// A nil store is "no database": the real wiring, minus the connection. Whatever the routes do past authorization
	// must therefore fail closed (503), never succeed.
	h.WithContainment(nil)
	if g != nil {
		h.WithContainmentGuard(g)
	}
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	RegisterContainmentRoutes(r, h)
	return r
}

func restoreReq() *http.Request {
	return buildRequest(http.MethodPost, "/v1/tenant-containment/tcsw-1/restore",
		map[string]any{"expected_version": 1, "confirm_tenant_id": testTenant, "reconciliation_ref": "recon-1"})
}

func TestTenantContainment_RoutesAuthorizeTheTenantScope(t *testing.T) {
	az := &scopeAuthz{}
	r := tenantFixture(az, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, restoreReq())
	if az.action != containment.ActionTenantRestore || az.scope != testTenant || az.principal != tenantPrincipal {
		t.Fatalf("authorized %q on %q for %q", az.action, az.scope, az.principal)
	}
	if w.Code != 503 || codeOf(t, w) != "containment_unavailable" {
		t.Fatalf("with no database the restore must fail closed: %d %s", w.Code, w.Body.String())
	}
}

func TestTenantContainment_RestoreRouteReachableWhileContained_ButFailsClosedWithoutAuthorization(t *testing.T) {
	az := &scopeAuthz{}
	g := &tenantGuard{}
	r := tenantFixture(az, g)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, restoreReq())
	if w.Code == http.StatusLocked || az.action != containment.ActionTenantRestore || len(g.asked) != 0 {
		t.Fatalf("restore route was gated by containment: %d (authorized %q, guard asked %v)", w.Code, az.action, g.asked)
	}
	for name, tc := range map[string]struct {
		err  error
		want int
	}{"denied": {authz.ErrAuthorizationDenied, 403}, "authz down": {errors.New("connection refused"), 503}} {
		r = tenantFixture(&scopeAuthz{err: tc.err}, &tenantGuard{})
		w = httptest.NewRecorder()
		r.ServeHTTP(w, restoreReq())
		if w.Code != tc.want {
			t.Fatalf("%s: %d, want %d", name, w.Code, tc.want)
		}
	}
}

func TestTenantContainment_EveryCertificationCommandRefused_CallbackAndRevokeAreNot(t *testing.T) {
	// share filing certification (acknowledge, review, resolve) is refused 423 with the tenant-wide scope ...
	g := &tenantGuard{}
	fa := newAttest()
	h := containedRouter(fa, g, callbackSecret)
	for name, p := range map[string]struct {
		path string
		body map[string]interface{}
	}{"acknowledge": {ackPath, ackBody("sfl-1", "ACCEPTED")}, "review": {revPath, reviewBody()}, "resolve": {resPath, resolveBody()}} {
		rr := doAs(h, "clerk-2", "POST", p.path, p.body, nil)
		if rr.Code != http.StatusLocked || codeOf(t, rr) != "containment_active" || !strings.Contains(rr.Body.String(), `"scope":"TENANT_WIDE"`) || !strings.Contains(rr.Body.String(), `"tenant_switch_id":"tcsw-1"`) {
			t.Errorf("%s under a tenant-wide switch: %d %s", name, rr.Code, rr.Body)
		}
	}
	if calls(fa) != 0 {
		t.Fatalf("a contained certification changed something: %d calls", calls(fa))
	}
	// ... the S2 signed registry callback is transport evidence: still recorded, and the guard is not even asked
	asked := len(g.asked)
	rr := callbackRequest(t, h, cbBody(), nil)
	if rr.Code != http.StatusCreated || fa.callbackCalls != 1 {
		t.Fatalf("registry callback while tenant-contained: %d %s", rr.Code, rr.Body)
	}
	if len(g.asked) != asked {
		t.Fatal("the callback path consulted the containment guard")
	}

	// cap-table certification (L20, OWNERSHIP_SNAPSHOT_CERTIFICATION) is refused too; revoke is untouched (L20 behaviour)
	fc := &fakeCerts{cert: newCert()}
	g = &tenantGuard{}
	ch := certRouter(fc, &recordingAuthz{}, g)
	for _, path := range []string{"/v1/cap-table-certifications/ctc-1/approve", "/v1/cap-table-certifications/ctc-1/reject"} {
		fc.calls = nil
		w := certServe(ch, versioned("POST", path, map[string]string{"reason": "x"}, "1"))
		if w.Code != 423 || codeOf(t, w) != "containment_active" || len(fc.calls) != 0 {
			t.Errorf("%s: %d %s calls=%v", path, w.Code, w.Body.String(), fc.calls)
		}
	}
	if len(g.asked) == 0 || g.asked[0] != "le-1/OWNERSHIP_SNAPSHOT_CERTIFICATION" {
		t.Fatalf("cap-table commands asked the guard %v", g.asked)
	}
	g.asked = nil
	if w := certServe(ch, versioned("POST", "/v1/cap-table-certifications/ctc-1/revoke", map[string]string{"reason": "reliance withdrawn"}, "1")); w.Code != 202 || len(g.asked) != 0 {
		t.Errorf("revoke must stay available and ungated: %d %s asked=%v", w.Code, w.Body.String(), g.asked)
	}
}

func TestTenantContainment_PerEntityRoutesAndGatesUntouched(t *testing.T) {
	// the per-entity guard path is the same call it always was: tenant-wide adds nothing to a handler call site
	g := &scopedGuard{entity: "le-9", class: containment.ClassShareFilingCertification}
	h := containedRouter(newAttest(), g, callbackSecret)
	rr := doAs(h, "clerk-2", "POST", ackPath, ackBody("sfl-1", "ACCEPTED"), nil)
	if rr.Code != http.StatusLocked || codeOf(t, rr) != "containment_active" || strings.Contains(rr.Body.String(), "TENANT_WIDE") {
		t.Fatalf("per-entity gate: %d %s", rr.Code, rr.Body)
	}
	_ = domain.CertProposed
}
