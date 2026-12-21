package handler_test

// CTO directive ZS-FIN-CTO-003 P0 containment: as production is wired (no live provider, stub not allowed), nothing is
// recorded as sent, and an unknown outcome is never resent from the legacy path.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
	"zoiko.io/payment-initiation-adapter-svc/internal/handler"
	"zoiko.io/payment-initiation-adapter-svc/internal/middleware"
	"zoiko.io/payment-initiation-adapter-svc/internal/provideradapter"
)

// countingProvider is the stub that counts what reaches it.
type countingProvider struct {
	*provideradapter.StubProviderAdapter
	calls int
}

func (c *countingProvider) Submit(ctx context.Context, req provideradapter.SubmitRequest) (*provideradapter.SubmitResult, error) {
	c.calls++
	return c.StubProviderAdapter.Submit(ctx, req)
}

func productionRouter(st *stubStore, p provideradapter.Client) chi.Router {
	h := handler.New(st, &stubAuthz{}, p, &stubTreasury{}, &stubAuthorization{}, zap.NewNop()).WithCurrency(&stubCurrency{})
	r := chi.NewRouter()
	r.Use(middleware.TenantContext())
	handler.RegisterRoutes(r, h)
	return r
}

func TestR3_TheStubNeverSendsInProduction(t *testing.T) {
	st := newStubStore()
	p := &countingProvider{StubProviderAdapter: provideradapter.NewStubProviderAdapter()}
	r := productionRouter(st, p)
	a := prepareAttempt(t, r, newPrepareReq("idem-r3-1", "invoice-payment"))
	w := doRequest(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/submit", nil, testTenant)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"no_payment_provider"`) {
		t.Fatalf("submit: %d %s", w.Code, w.Body.String())
	}
	if p.calls != 0 {
		t.Fatalf("the stub was called %d times", p.calls)
	}
	g := doRequest(r, http.MethodGet, "/bnk06/attempts/"+a.AttemptID, nil, testTenant)
	var still domain.PaymentInitiationAttempt
	_ = json.Unmarshal(g.Body.Bytes(), &still)
	if still.Status != domain.StatusPrepared {
		t.Fatalf("attempt after a refused submit: %s", still.Status)
	}
}

// An attempt left PENDING_UNKNOWN (here by a timeout recorded where the stub is allowed) is never resent from the
// legacy path, in production or not; the provider is not called again.
func TestR3_AnUnknownOutcomeIsNeverResentBlindly(t *testing.T) {
	st := newStubStore()
	p := &countingProvider{StubProviderAdapter: provideradapter.NewStubProviderAdapter()}
	dev := chi.NewRouter()
	dev.Use(middleware.TenantContext())
	handler.RegisterRoutes(dev, handler.New(st, &stubAuthz{}, p, &stubTreasury{}, &stubAuthorization{}, zap.NewNop()).WithStubProviderAllowed(true).WithCurrency(&stubCurrency{}))
	a := prepareAttempt(t, dev, newPrepareReq("idem-r3-2", "SIMULATE_TIMEOUT-invoice-payment"))
	doRequest(dev, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/submit", nil, testTenant)
	sent := p.calls
	for name, r := range map[string]chi.Router{"development": dev, "production": productionRouter(st, p)} {
		w := doRequest(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/retry", nil, testTenant)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"unknown_outcome_requires_resolution"`) {
			t.Fatalf("%s retry: %d %s", name, w.Code, w.Body.String())
		}
	}
	if p.calls != sent {
		t.Fatalf("a retry reached the provider (%d calls, %d before)", p.calls, sent)
	}
}
