package handler

import (
	"errors"
	"net/http"
	"testing"

	"go.uber.org/zap"

	"github.com/go-chi/chi/v5"

	"zoiko.io/filing-tracker-svc/internal/authz"
	"zoiko.io/filing-tracker-svc/internal/containment"
	"zoiko.io/filing-tracker-svc/internal/middleware"
)

// L21 at the handler: the tenant-wide routes authorize their own action on the tenant, are never gated by containment (a
// contained tenant can still run the restore flow) and fail closed when authorization is unavailable.

const tenantRestorePath = "/v1/tenant-containment/tcsw-1/restore"
const tenantRestoreBody = `{"expected_version":1,"confirm_tenant_id":"t1","reconciliation_ref":"recon-1"}`

func tenantRig(az *recordingAuthz, g containment.Guard) http.Handler {
	h := New(newMockStore(), az, zap.NewNop())
	// A nil store is "no database": whatever the routes do past authorization must fail closed (503), never succeed.
	h.WithContainment(nil)
	if g != nil {
		h.WithContainmentGuard(g)
	}
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	RegisterRoutes(r, h)
	return r
}

func TestTenantContainment_RoutesAuthorizeTheTenantScope(t *testing.T) {
	az := &recordingAuthz{}
	w := do(t, tenantRig(az, nil), http.MethodPost, tenantRestorePath, "p1", tenantRestoreBody)
	if len(az.actions) != 1 || az.actions[0] != containment.ActionTenantRestore || az.scopes[0] != "t1" {
		t.Fatalf("authorized %v on %v", az.actions, az.scopes)
	}
	if w.Code != http.StatusServiceUnavailable || code(t, w) != "containment_unavailable" {
		t.Fatalf("with no database the restore must fail closed: %d %s", w.Code, w.Body.String())
	}
}

func TestTenantContainment_RestoreReachableWhileContained_ButFailsClosedWithoutAuthorization(t *testing.T) {
	// gated commands are refused 423 while the tenant is contained (next test); the restore route is not one of them: it
	// reaches authorization and the store, never a containment 423
	az := &recordingAuthz{}
	w := do(t, tenantRig(az, &containEverything{}), http.MethodPost, tenantRestorePath, "p1", tenantRestoreBody)
	if w.Code == http.StatusLocked || len(az.actions) != 1 || az.actions[0] != containment.ActionTenantRestore {
		t.Fatalf("restore route was gated by containment: %d (authorized %v)", w.Code, az.actions)
	}
	for name, tc := range map[string]struct {
		err  error
		want int
	}{"denied": {authz.ErrAuthorizationDenied, http.StatusForbidden}, "authz down": {errors.New("connection refused"), http.StatusServiceUnavailable}} {
		w = do(t, tenantRig(&recordingAuthz{err: tc.err}, &containEverything{}), http.MethodPost, tenantRestorePath, "p1", tenantRestoreBody)
		if w.Code != tc.want {
			t.Fatalf("%s: %d, want %d", name, w.Code, tc.want)
		}
	}
}

func TestTenantContainment_TenantWideRefusalIsDistinguishableAndGatedCommandsStillRefused(t *testing.T) {
	_, _, h := containRig(&containEverything{})
	for name, c := range map[string][2]string{"verify": {verifyPath, verifyBody}, "resolve": {resolvePath, resolveBody}} {
		w := do(t, h, http.MethodPost, c[0], "p1", c[1])
		if w.Code != http.StatusLocked || code(t, w) != "containment_active" {
			t.Fatalf("%s while contained: %d %s", name, w.Code, w.Body.String())
		}
	}
}

func TestTenantContainment_PerEntityGateUntouched(t *testing.T) {
	g := &scopedGuard{entity: "le-1", class: containment.ClassPermitEvidenceVerification}
	f, _, h := containRig(g)
	w := do(t, h, http.MethodPost, verifyPath, "p1", verifyBody)
	if w.Code != http.StatusLocked || code(t, w) != "containment_active" || f.verified != "" {
		t.Fatalf("per-entity gate: %d %s", w.Code, w.Body.String())
	}
}
