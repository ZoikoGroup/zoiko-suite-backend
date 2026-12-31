package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/obligation-tracking-svc/internal/authz"
	"zoiko.io/obligation-tracking-svc/internal/containment"
	"zoiko.io/obligation-tracking-svc/internal/middleware"
)

// L21 at the handler: the tenant-wide routes authorize their own action on the tenant, are never gated by containment
// (a contained tenant can still run the restore flow) and fail closed when authorization is unavailable.

const (
	tcTenant    = "tenant-test-01"
	tcPrincipal = "p1"
)

type tenantAuthz struct {
	err                      error
	principal, scope, action string
}

func (a *tenantAuthz) CheckAllowed(_ context.Context, principal, scope, action string) error {
	a.principal, a.scope, a.action = principal, scope, action
	return a.err
}

func tenantFixture(az *tenantAuthz, g containment.Guard) (chi.Router, *entityDisputes) {
	f := newEntityDisputes()
	h := New(newStubStore(), az, zap.NewNop()).WithDisputes(f)
	// A nil store is "no database": the real wiring, minus the connection. Whatever the routes do past authorization
	// must therefore fail closed (503), never succeed.
	h.WithContainment(nil)
	if g != nil {
		h.WithContainmentGuard(g)
	}
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	RegisterRoutes(r, h)
	return r, f
}

type alwaysContained struct{}

func (alwaysContained) Check(_ context.Context, _ string, class containment.CommandClass) error {
	return &containment.ContainedError{SwitchID: "tcsw-1", Class: class, Scope: containment.ScopeTenantWide}
}

func restoreReq() *http.Request {
	return as(buildRequest(http.MethodPost, "/v1/tenant-containment/tcsw-1/restore",
		map[string]any{"expected_version": 1, "confirm_tenant_id": tcTenant, "reconciliation_ref": "recon-1"}), tcPrincipal)
}

func TestTenantContainment_RoutesAuthorizeTheTenantScope(t *testing.T) {
	az := &tenantAuthz{}
	r, _ := tenantFixture(az, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, restoreReq())
	if az.action != containment.ActionTenantRestore || az.scope != tcTenant || az.principal != tcPrincipal {
		t.Fatalf("authorized %q on %q for %q", az.action, az.scope, az.principal)
	}
	if w.Code != 503 || codeOf(t, w) != "containment_unavailable" {
		t.Fatalf("with no database the restore must fail closed: %d %s", w.Code, w.Body.String())
	}
}

func TestTenantContainment_RestoreRouteReachableWhileContained_ButFailsClosedWithoutAuthorization(t *testing.T) {
	// the finalizing command is refused 423 with the tenant-wide scope ...
	r, f := tenantFixture(&tenantAuthz{}, alwaysContained{})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, as(buildRequest(http.MethodPost, "/v1/obligation-disputes/dsp-1/resolve", resolveBody()), tcPrincipal))
	if w.Code != http.StatusLocked || codeOf(t, w) != "containment_active" || f.ran["resolve"] != 0 {
		t.Fatalf("gated command while tenant-contained: %d %s", w.Code, w.Body.String())
	}
	// ... yet the restore route is not one of them: it reaches authorization and the store (503 here only because no
	// database is wired), never the containment 423
	az := &tenantAuthz{}
	r, _ = tenantFixture(az, alwaysContained{})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, restoreReq())
	if w.Code == http.StatusLocked || az.action != containment.ActionTenantRestore {
		t.Fatalf("restore route was gated by containment: %d (authorized %q)", w.Code, az.action)
	}
	// authorization denied / unavailable, even though the tenant is contained
	for name, tc := range map[string]struct {
		err  error
		want int
	}{"denied": {authz.ErrAuthorizationDenied, 403}, "authz down": {errors.New("connection refused"), 503}} {
		r, _ = tenantFixture(&tenantAuthz{err: tc.err}, alwaysContained{})
		w = httptest.NewRecorder()
		r.ServeHTTP(w, restoreReq())
		if w.Code != tc.want {
			t.Fatalf("%s: %d, want %d", name, w.Code, tc.want)
		}
	}
}

func TestTenantContainment_PerEntityRoutesAndGatesUntouched(t *testing.T) {
	// the per-entity guard path is the same call it always was: tenant-wide adds nothing to a handler call site
	g := &scopedGuard{entity: "le-1", class: containment.ClassDisputeFinalization}
	h, f := containedHandler(g)
	if w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1/resolve", resolveBody()); w.Code != http.StatusLocked || codeOf(t, w) != "containment_active" || f.ran["resolve"] != 0 {
		t.Fatalf("per-entity gate: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-2/resolve", resolveBody()); w.Code == http.StatusLocked {
		t.Fatalf("other entity contained: %d", w.Code)
	}
}
