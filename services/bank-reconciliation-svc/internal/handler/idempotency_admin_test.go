package handler_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/close"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/handler"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
	"zoiko.io/bank-reconciliation-svc/internal/store"
)

type stubIdemAdmin struct {
	placeRoute, placeReason, releaseID string
	placeErr, releaseErr, verifyErr    error
	diffs                              []string
	verifyLimit                        int
	tenant                             string
}

func (s *stubIdemAdmin) PlaceLegalHold(_ context.Context, tenant, route, reason, _ string) (string, error) {
	s.tenant, s.placeRoute, s.placeReason = tenant, route, reason
	if s.placeErr != nil {
		return "", s.placeErr
	}
	return "hold-1", nil
}
func (s *stubIdemAdmin) ReleaseLegalHold(_ context.Context, tenant, id, _ string) error {
	s.tenant, s.releaseID = tenant, id
	return s.releaseErr
}
func (s *stubIdemAdmin) VerifyCommandArchive(_ context.Context, _ string, limit int) ([]string, error) {
	s.verifyLimit = limit
	return s.diffs, s.verifyErr
}
func (s *stubIdemAdmin) IdempotencyStats(context.Context, string) (*store.IdempotencyStats, error) {
	return &store.IdempotencyStats{HotClaims: 5, ArchivedClaims: 3, UnfinishedClaims: 0, ActiveLegalHolds: 1}, nil
}

type recAuthz struct {
	err    error
	action string
}

func (a *recAuthz) CheckAllowed(_ context.Context, _, _, action string) error {
	a.action = action
	return a.err
}

func idemAdminRouter(s handler.IdempotencyAdminStore, az handler.AuthZClient) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(newStubStore(), az, &stubLedger{}, nil, close.Client(&stubClose{}), zap.NewNop()).
		WithBookSource(&stubBook{}).WithAccountRegistry(&stubRegistry{})
	if s != nil {
		h.WithIdempotencyAdmin(s)
	}
	handler.RegisterRoutes(r, h)
	return r
}

const idemBase = "/v1/idempotency-admin"

func TestIdempotencyAdmin_OffByDefault(t *testing.T) {
	r := idemAdminRouter(nil, &stubAuthZ{})
	for _, req := range []struct{ method, path string }{
		{http.MethodPost, idemBase + "/legal-holds"}, {http.MethodGet, idemBase + "/stats?legal_entity_id=e1"},
		{http.MethodGet, idemBase + "/archive-verification?legal_entity_id=e1"},
	} {
		rec := doRequest(r, req.method, req.path, map[string]string{"legal_entity_id": "e1", "reason": "x"}, "admin-1")
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "idempotency_admin_not_enabled") {
			t.Fatalf("%s %s: got %d %s", req.method, req.path, rec.Code, rec.Body.String())
		}
	}
}

func TestIdempotencyAdmin_NeedsTheEntityAndThePermission(t *testing.T) {
	s := &stubIdemAdmin{}
	r := idemAdminRouter(s, &stubAuthZ{})
	if rec := doRequest(r, http.MethodPost, idemBase+"/legal-holds", map[string]string{"reason": "x"}, "admin-1"); rec.Code != http.StatusBadRequest {
		t.Fatalf("no legal_entity_id: got %d", rec.Code)
	}
	az := &recAuthz{err: domain.ErrAuthorizationDenied}
	denied := idemAdminRouter(s, az)
	if rec := doRequest(denied, http.MethodPost, idemBase+"/legal-holds", map[string]string{"legal_entity_id": "e1", "reason": "x"}, "admin-1"); rec.Code != http.StatusForbidden {
		t.Fatalf("denied: got %d %s", rec.Code, rec.Body.String())
	}
	if s.placeReason != "" {
		t.Fatal("a refused request must not reach the store")
	}
	if az.action != "BANKREC_IDEMPOTENCY_ADMIN" {
		t.Fatalf("checked the wrong permission: %q", az.action)
	}
}

func TestIdempotencyAdmin_HoldLifecycleAndReads(t *testing.T) {
	s := &stubIdemAdmin{}
	r := idemAdminRouter(s, &stubAuthZ{})
	rec := doRequest(r, http.MethodPost, idemBase+"/legal-holds", map[string]string{"legal_entity_id": "e1", "route_template": " /v1/a ", "reason": "litigation"}, "admin-1")
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), "hold-1") || s.placeRoute != "/v1/a" || s.tenant != testTenant {
		t.Fatalf("place: %d %s route=%q tenant=%q", rec.Code, rec.Body.String(), s.placeRoute, s.tenant)
	}
	s.placeErr = store.ErrLegalHoldReasonRequired
	if rec := doRequest(r, http.MethodPost, idemBase+"/legal-holds", map[string]string{"legal_entity_id": "e1", "reason": " "}, "admin-1"); rec.Code != http.StatusBadRequest {
		t.Fatalf("reason: got %d", rec.Code)
	}
	if rec := doRequest(r, http.MethodPost, idemBase+"/legal-holds/hold-1/release", map[string]string{"legal_entity_id": "e1"}, "admin-1"); rec.Code != http.StatusOK || s.releaseID != "hold-1" {
		t.Fatalf("release: %d %s", rec.Code, rec.Body.String())
	}
	s.releaseErr = store.ErrLegalHoldNotFound
	if rec := doRequest(r, http.MethodPost, idemBase+"/legal-holds/hold-1/release", map[string]string{"legal_entity_id": "e1"}, "admin-1"); rec.Code != http.StatusNotFound {
		t.Fatalf("release unknown: got %d", rec.Code)
	}
	rec = doRequest(r, http.MethodGet, idemBase+"/stats?legal_entity_id=e1", nil, "admin-1")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"hot_claims":5`) || !strings.Contains(rec.Body.String(), `"unfinished_claims":0`) {
		t.Fatalf("stats: %d %s", rec.Code, rec.Body.String())
	}
}

func TestIdempotencyAdmin_VerificationReportsDifferences(t *testing.T) {
	s := &stubIdemAdmin{}
	r := idemAdminRouter(s, &stubAuthZ{})
	rec := doRequest(r, http.MethodGet, idemBase+"/archive-verification?legal_entity_id=e1&limit=50", nil, "admin-1")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"clean":true`) || !strings.Contains(rec.Body.String(), `"differences":[]`) || s.verifyLimit != 50 {
		t.Fatalf("clean: %d %s limit=%d", rec.Code, rec.Body.String(), s.verifyLimit)
	}
	s.diffs = []string{"p|/v1/a|k1"}
	rec = doRequest(r, http.MethodGet, idemBase+"/archive-verification?legal_entity_id=e1", nil, "admin-1")
	if !strings.Contains(rec.Body.String(), `"clean":false`) || !strings.Contains(rec.Body.String(), "k1") {
		t.Fatalf("differences must be shown: %s", rec.Body.String())
	}
	for _, bad := range []string{"0", "-1", "x", "10001"} {
		if rec := doRequest(r, http.MethodGet, idemBase+"/archive-verification?legal_entity_id=e1&limit="+bad, nil, "admin-1"); rec.Code != http.StatusBadRequest {
			t.Fatalf("limit %q: got %d", bad, rec.Code)
		}
	}
}
