package handler_test

// The read gate (9 Dec 2026, doc 05 §3.1): a person reads a register only with
// the read action; a service reading on its own account is admitted without a
// grant check, because the gate's peer allow-list already decides which
// services connect. Before this, a principal holding no role at all read the
// whole catalogue, every bundle and every assignment request.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/access-control-svc/internal/domain"
	"zoiko.io/access-control-svc/internal/handler"
	"zoiko.io/access-control-svc/internal/middleware"
	"zoiko.io/access-control-svc/internal/telemetry"
)

const (
	readerPerson = "01M9D1RYDDRFH8V7AZH2Z986KS"
	readerEntity = "22222222-2222-2222-2222-222222222222"
)

// gateAuthZ records each question and answers from a fixed verdict.
type gateAuthZ struct {
	err   error
	asked []string // "principal|entity|action"
}

func (a *gateAuthZ) CheckAllowed(_ context.Context, principalID, legalEntityID, action string) error {
	a.asked = append(a.asked, principalID+"|"+legalEntityID+"|"+action)
	return a.err
}

func newGateRouter(authz *gateAuthZ) chi.Router {
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(middleware.WithTenant(req.Context(), "tenant-abc")))
		})
	})
	metrics := telemetry.NewDomainWith(telemetry.NewRegistry(), "access-control-svc")
	base := newStubStore()
	h := handler.New(base, authz, &stubAuthzAdmin{}, &stubSoD{}, &stubProtectedActions{actions: []string{"PLATFORM_ADMIN"}}, &stubTaxonomy{}, metrics, zap.NewNop())
	handler.RegisterRoutes(r, h)
	gv := handler.NewGov(h, newStubGovStore(base), &stubAssignAdmin{})
	handler.RegisterGovernanceRoutes(r, gv)
	return r
}

// read sends a GET with the identity headers the gate would have stamped.
func read(r chi.Router, path, basis, principal, workload string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if basis != "" {
		req.Header.Set("X-Identity-Basis", basis)
	}
	if principal != "" {
		req.Header.Set("X-Principal-Id", principal)
	}
	if workload != "" {
		req.Header.Set("X-Workload-Id", workload)
	}
	req.Header.Set("X-Legal-Entity-Id", readerEntity)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	return rr
}

func TestReadGate_PersonWithoutTheReadActionIsRefused(t *testing.T) {
	for _, c := range []struct{ path, action string }{
		{"/v1/role-definitions/", "iam.role.read"},
		{"/v1/permission-bundles/", "iam.role.read"},
		{"/v1/permission-definitions", "iam.role.read"},
		{"/v1/role-templates/", "iam.role.read"},
		{"/v1/iam/access-assignments/", "iam.assignment.read"},
		{"/v1/access-review-campaigns/", "iam.access_review.read"},
	} {
		t.Run(c.path, func(t *testing.T) {
			authz := &gateAuthZ{err: domain.ErrAuthorizationDenied}
			rr := read(newGateRouter(authz), c.path, "verified_envelope", readerPerson, "")
			if rr.Code != http.StatusForbidden {
				t.Fatalf("person without %s: got %d, want 403: %s", c.action, rr.Code, rr.Body.String())
			}
			want := readerPerson + "|" + readerEntity + "|" + c.action
			if len(authz.asked) != 1 || authz.asked[0] != want {
				t.Fatalf("authorization asked %v, want [%s]", authz.asked, want)
			}
		})
	}
}

func TestReadGate_PersonWithTheReadActionReads(t *testing.T) {
	authz := &gateAuthZ{}
	rr := read(newGateRouter(authz), "/v1/role-definitions/", "verified_envelope", readerPerson, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("granted person: got %d, want 200: %s", rr.Code, rr.Body.String())
	}
}

func TestReadGate_ServicesAreAdmittedWithoutAGrantCheck(t *testing.T) {
	for _, c := range []struct{ name, basis, principal, workload string }{
		// identity-context-svc reads permission bundles while resolving a session.
		{"verified mTLS peer", "mtls_peer", "", "identity-context-svc"},
		// A peer acting for a user is still the service reading.
		{"verified peer acting for a person", "mtls_peer", readerPerson, "some-svc"},
		// Warn mode: nothing verified, a bare workload reads as a service.
		{"asserted workload", "asserted", "", "identity-context-svc"},
	} {
		t.Run(c.name, func(t *testing.T) {
			authz := &gateAuthZ{err: domain.ErrAuthorizationDenied}
			rr := read(newGateRouter(authz), "/v1/role-definitions/", c.basis, c.principal, c.workload)
			if rr.Code != http.StatusOK {
				t.Fatalf("got %d, want 200: %s", rr.Code, rr.Body.String())
			}
			if len(authz.asked) != 0 {
				t.Fatalf("a service read asked authorization-svc: %v", authz.asked)
			}
		})
	}
}

func TestReadGate_WarnModePrincipalIsStillChecked(t *testing.T) {
	authz := &gateAuthZ{err: domain.ErrAuthorizationDenied}
	rr := read(newGateRouter(authz), "/v1/role-definitions/", "asserted", readerPerson, "")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("asserted principal without grant: got %d, want 403", rr.Code)
	}
}

func TestReadGate_FailsClosedWhenAuthorizationIsDown(t *testing.T) {
	authz := &gateAuthZ{err: errors.New("authorization-svc unreachable")}
	rr := read(newGateRouter(authz), "/v1/role-definitions/", "verified_envelope", readerPerson, "")
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("authorization down: got %d, want 503", rr.Code)
	}
}

func TestReadGate_NobodyIsRefused(t *testing.T) {
	rr := read(newGateRouter(&gateAuthZ{}), "/v1/role-definitions/", "", "", "")
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("no identity: got %d, want 401", rr.Code)
	}
}

func TestReadGate_MyReviewItemsStayTheCallersOwn(t *testing.T) {
	authz := &gateAuthZ{err: domain.ErrAuthorizationDenied}
	rr := read(newGateRouter(authz), "/v1/iam/access-reviews", "verified_envelope", readerPerson, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("own review items: got %d, want 200: %s", rr.Code, rr.Body.String())
	}
	if len(authz.asked) != 0 {
		t.Fatalf("own review items asked authorization-svc: %v", authz.asked)
	}
}
