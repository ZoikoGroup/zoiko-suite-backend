package handler_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/domain"
	"zoiko.io/financial-close-svc/internal/handler"
	"zoiko.io/financial-close-svc/internal/middleware"
)

// ACC-14 period reperform grants for BNK-05 BR-17h (CTO directive D3): the HTTP surface.

type stubGrants struct {
	grant       domain.ReperformGrant
	err         error
	consumeErr  error
	replayed    bool
	ttlSeen     time.Duration
	consumeSeen domain.ConsumeReperformGrantRequest
}

func (g *stubGrants) IssueReperformGrant(_ context.Context, _ string, _ domain.IssueReperformGrantRequest, _, _ string, ttl time.Duration) (*domain.ReperformGrant, error) {
	g.ttlSeen = ttl
	return &g.grant, g.err
}
func (g *stubGrants) GetReperformGrant(_ context.Context, _ string) (*domain.ReperformGrant, error) {
	return &g.grant, g.err
}
func (g *stubGrants) RevokeReperformGrant(_ context.Context, _, _, _, _ string) (*domain.ReperformGrant, error) {
	return &g.grant, g.err
}
func (g *stubGrants) ConsumeReperformGrant(_ context.Context, _ string, req domain.ConsumeReperformGrantRequest, _, _ string) (*domain.ReperformGrantConsumption, error) {
	g.consumeSeen = req
	if g.consumeErr != nil {
		return nil, g.consumeErr
	}
	return &domain.ReperformGrantConsumption{Reference: "grant-1", GrantID: "grant-1", Replayed: g.replayed}, nil
}

func grantRouter(s *stubStore, a *stubAuthZ, g *stubGrants) chi.Router {
	r := chi.NewRouter()
	r.Use(middleware.TenantContext())
	h := handler.New(s, a, &stubClients{}, testSigningKey, zap.NewNop()).SetSubledgerControlGateEnforced(false)
	if g != nil {
		h.SetReperformGrants(g)
	}
	handler.RegisterRoutes(r, h)
	return r
}

func grantStore() *stubStore {
	s := newStubStore()
	s.periods["p1"] = &domain.FiscalPeriod{FiscalPeriodID: "p1", LegalEntityID: "e1", CloseStatus: domain.PeriodOpen}
	return s
}

const issuePath = "/v1/close/periods/p1/reperform-grants"

func TestReperformGrant_OffByDefault(t *testing.T) {
	r := grantRouter(grantStore(), &stubAuthZ{}, nil)
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, issuePath}, {http.MethodGet, "/v1/close/reperform-grants/g1"},
		{http.MethodPost, "/v1/close/reperform-grants/g1/revoke"}, {http.MethodPost, "/v1/close/reperform-grants/g1/consume"},
	} {
		rec := doReq(r, c.method, c.path, map[string]string{"reason": "x"}, "p")
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "reperform_grants_not_enabled") {
			t.Errorf("%s %s: got %d %s", c.method, c.path, rec.Code, rec.Body.String())
		}
	}
}

func TestReperformGrant_IssueValidationAndAuthorization(t *testing.T) {
	g := &stubGrants{grant: domain.ReperformGrant{GrantID: "g1", LegalEntityID: "e1"}}
	ok := map[string]any{"bank_account_id": "a1", "run_id": "r1", "reason": "late file"}

	rec := doReq(grantRouter(grantStore(), &stubAuthZ{}, g), http.MethodPost, issuePath, map[string]any{"run_id": "r1"}, "close-lead")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("missing fields: got %d", rec.Code)
	}
	bad := map[string]any{"bank_account_id": "a1", "run_id": "r1", "reason": "x", "ttl_seconds": 7200}
	if rec := doReq(grantRouter(grantStore(), &stubAuthZ{}, g), http.MethodPost, issuePath, bad, "close-lead"); rec.Code != http.StatusBadRequest {
		t.Errorf("ttl over an hour: got %d", rec.Code)
	}
	if rec := doReq(grantRouter(grantStore(), &stubAuthZ{err: domain.ErrAuthorizationDenied}, g), http.MethodPost, issuePath, ok, "close-lead"); rec.Code != http.StatusForbidden {
		t.Errorf("denied: got %d", rec.Code)
	}
	if rec := doReq(grantRouter(grantStore(), &stubAuthZ{}, g), http.MethodPost, issuePath, ok, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no principal: got %d", rec.Code)
	}
	rec = doReq(grantRouter(grantStore(), &stubAuthZ{}, g), http.MethodPost, issuePath, ok, "close-lead")
	if rec.Code != http.StatusCreated || g.ttlSeen != domain.DefaultReperformGrantTTL {
		t.Errorf("issue: got %d, ttl %v (want the %v default)", rec.Code, g.ttlSeen, domain.DefaultReperformGrantTTL)
	}
}

func TestReperformGrant_IssueRefusals(t *testing.T) {
	ok := map[string]any{"bank_account_id": "a1", "run_id": "r1", "reason": "late file"}
	for err, want := range map[error][2]any{
		domain.ErrGrantAlreadyIssued: {http.StatusConflict, "grant_already_issued"},
		domain.ErrGrantNotIssuable:   {http.StatusConflict, "period_not_open_for_reperform"},
	} {
		rec := doReq(grantRouter(grantStore(), &stubAuthZ{}, &stubGrants{err: err}), http.MethodPost, issuePath, ok, "close-lead")
		if rec.Code != want[0].(int) || !strings.Contains(rec.Body.String(), want[1].(string)) {
			t.Errorf("%v: got %d %s", err, rec.Code, rec.Body.String())
		}
	}
}

func TestReperformGrant_ConsumeFailsClosed(t *testing.T) {
	body := map[string]any{"request_id": "req-1", "legal_entity_id": "e1", "bank_account_id": "a1", "run_id": "r1",
		"requested_by": "u1", "approved_by": "u2"}
	path := "/v1/close/reperform-grants/g1/consume"

	if rec := doReq(grantRouter(grantStore(), &stubAuthZ{}, &stubGrants{}), http.MethodPost, path, map[string]any{"request_id": "x"}, "svc"); rec.Code != http.StatusBadRequest {
		t.Errorf("missing fields: got %d", rec.Code)
	}
	if rec := doReq(grantRouter(grantStore(), &stubAuthZ{err: domain.ErrAuthorizationDenied}, &stubGrants{}), http.MethodPost, path, body, "svc"); rec.Code != http.StatusForbidden {
		t.Errorf("service identity without the consume action: got %d", rec.Code)
	}
	cases := map[error][2]any{
		domain.ErrGrantNotFound:             {http.StatusNotFound, "grant_not_found"},
		domain.ErrGrantExpired:              {http.StatusConflict, "grant_expired"},
		domain.ErrGrantConsumed:             {http.StatusConflict, "grant_consumed"},
		domain.ErrGrantRevoked:              {http.StatusConflict, "grant_revoked"},
		domain.ErrGrantScopeMismatch:        {http.StatusConflict, "grant_scope_mismatch"},
		domain.ErrGrantPeriodChanged:        {http.StatusConflict, "grant_period_changed"},
		domain.ErrGrantIssuerNotIndependent: {http.StatusForbidden, "grant_issuer_not_independent"},
	}
	for err, want := range cases {
		g := &stubGrants{consumeErr: err}
		rec := doReq(grantRouter(grantStore(), &stubAuthZ{}, g), http.MethodPost, path, body, "svc")
		if rec.Code != want[0].(int) || !strings.Contains(rec.Body.String(), want[1].(string)) {
			t.Errorf("%v: got %d %s", err, rec.Code, rec.Body.String())
		}
	}
}

func TestReperformGrant_ConsumeAnswersCreatedThenOK(t *testing.T) {
	body := map[string]any{"request_id": "req-1", "legal_entity_id": "e1", "bank_account_id": "a1", "run_id": "r1",
		"requested_by": "u1", "approved_by": "u2"}
	g := &stubGrants{}
	rec := doReq(grantRouter(grantStore(), &stubAuthZ{}, g), http.MethodPost, "/v1/close/reperform-grants/g1/consume", body, "svc")
	if rec.Code != http.StatusCreated || g.consumeSeen.Action != domain.ReperformGrantAction {
		t.Fatalf("first consume: got %d, action %q", rec.Code, g.consumeSeen.Action)
	}
	g.replayed = true
	rec = doReq(grantRouter(grantStore(), &stubAuthZ{}, g), http.MethodPost, "/v1/close/reperform-grants/g1/consume", body, "svc")
	if rec.Code != http.StatusOK {
		t.Fatalf("replay: got %d", rec.Code)
	}
}
