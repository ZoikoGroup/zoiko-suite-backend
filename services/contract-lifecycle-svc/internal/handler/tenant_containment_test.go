package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/contract-lifecycle-svc/internal/authz"
	"zoiko.io/contract-lifecycle-svc/internal/containment"
	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

// L21 at the handler: the tenant-wide routes authorize their own action on the tenant, are never gated by containment
// (a contained tenant can still run the restore flow) and fail closed when authorization is unavailable.

type recordingAuthz struct {
	err                      error
	principal, scope, action string
}

func (a *recordingAuthz) CheckAllowed(_ context.Context, principal, scope, action string) error {
	a.principal, a.scope, a.action = principal, scope, action
	return a.err
}

type alwaysContained struct{}

func (alwaysContained) Check(_ context.Context, _ string, class containment.CommandClass) error {
	return &containment.ContainedError{SwitchID: "tcsw-1", Class: class, Scope: containment.ScopeTenantWide}
}

func tenantFixture(az *recordingAuthz, g containment.Guard) chi.Router {
	st := newStubStore()
	st.contracts["ctr-001"] = &domain.Contract{
		ContractID: "ctr-001", TenantID: "tenant-test-01", LegalEntityID: "le-001",
		Status: domain.ContractStatusApproved, SignatureStatus: domain.SignatureStatusSent, TotalValue: 250000, Currency: "EUR",
	}
	h := New(st, az, &stubGovernanceLogClient{}, zap.NewNop())
	// A nil store is "no database": the real wiring, minus the connection. Whatever the routes do past authorization
	// must therefore fail closed (503), never succeed.
	h.WithContainment(nil)
	if g != nil {
		h.WithContainmentGuard(g)
	}
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	RegisterRoutes(r, h)
	RegisterContainmentRoutes(r, h)
	return r
}

func restoreReq() *http.Request {
	return buildRequest(http.MethodPost, "/v1/tenant-containment/tcsw-1/restore",
		map[string]any{"expected_version": 1, "confirm_tenant_id": "tenant-test-01", "reconciliation_ref": "recon-1"})
}

func TestTenantContainment_RoutesAuthorizeTheTenantScope(t *testing.T) {
	az := &recordingAuthz{}
	r := tenantFixture(az, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, restoreReq())
	if az.action != containment.ActionTenantRestore || az.scope != "tenant-test-01" || az.principal != "user-test-01" {
		t.Fatalf("authorized %q on %q for %q", az.action, az.scope, az.principal)
	}
	if w.Code != 503 || gateCode(t, w) != "containment_unavailable" {
		t.Fatalf("with no database the restore must fail closed: %d %s", w.Code, w.Body.String())
	}
}

func TestTenantContainment_RestoreRouteReachableWhileContained_ButFailsClosedWithoutAuthorization(t *testing.T) {
	// every gated command is refused 423 with the tenant-wide scope ...
	r := tenantFixture(&recordingAuthz{}, alwaysContained{})
	w := do(r, http.MethodPost, "/v1/contracts/ctr-001/send-for-signature", nil, "")
	if w.Code != http.StatusLocked || gateCode(t, w) != "containment_active" {
		t.Fatalf("gated command while tenant-contained: %d %s", w.Code, w.Body.String())
	}
	// ... yet the restore route is not one of them
	az := &recordingAuthz{}
	r = tenantFixture(az, alwaysContained{})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, restoreReq())
	if w.Code == http.StatusLocked || az.action != containment.ActionTenantRestore {
		t.Fatalf("restore route was gated by containment: %d (authorized %q)", w.Code, az.action)
	}
	for name, tc := range map[string]struct {
		err  error
		want int
	}{"denied": {authz.ErrAuthorizationDenied, 403}, "authz down": {errors.New("connection refused"), 503}} {
		r = tenantFixture(&recordingAuthz{err: tc.err}, alwaysContained{})
		w = httptest.NewRecorder()
		r.ServeHTTP(w, restoreReq())
		if w.Code != tc.want {
			t.Fatalf("%s: %d, want %d", name, w.Code, tc.want)
		}
	}
}

func TestTenantContainment_PerEntityRoutesAndGatesUntouched(t *testing.T) {
	g := &scopedGuard{entity: "le-001", class: containment.ClassSignatureDispatch}
	r, _ := containedFixture(t, g)
	w := do(r, http.MethodPost, "/v1/contracts/ctr-001/send-for-signature", nil, "")
	if w.Code != http.StatusLocked || gateCode(t, w) != "containment_active" {
		t.Fatalf("per-entity gate: %d %s", w.Code, w.Body.String())
	}
	if w := do(r, http.MethodPost, "/v1/contracts/ctr-002/send-for-signature", nil, ""); w.Code == http.StatusLocked {
		t.Fatalf("other entity contained: %d", w.Code)
	}
}
