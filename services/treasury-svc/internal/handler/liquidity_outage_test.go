package handler_test

// BNK-08 / BNK-10 (SPEC_DEVIATIONS A38): when AR, AP or obligations-svc cannot answer, FX exposure and the liquidity
// forecast are refused (503), never composed as if the missing population were empty, and no snapshot is stored.

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

func outageRouter(s *mockStore) chi.Router {
	c := &mockClients{fcErr: domain.ErrARServiceUnavailable}
	h := newTestHandler(s, &mockAuthz{allowed: true}, c, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	return r
}

func outageReq(r chi.Router, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	return rr
}

func storeWithRate() *mockStore {
	s := newMockStore()
	s.fxRates = map[string]*domain.FXRate{"EUR/USD": {RateID: "r-1", CurrencyPair: "EUR/USD", Rate: "1.1", EffectiveAt: time.Now().UTC()}}
	return s
}

func TestLiquidityOutage_FXExposureRefusedNotZero(t *testing.T) {
	s := storeWithRate()
	r := outageRouter(s)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/v1/treasury/fx/exposure?legal_entity_id=ent-1&exposure_currency=EUR&functional_currency=USD", ""},
		{http.MethodPost, "/v1/treasury/fx/scenario", `{"legal_entity_id":"ent-1","exposure_currency":"EUR","functional_currency":"USD","hypothetical_rate":1.2}`},
		{http.MethodPost, "/v1/treasury/fx/exposure-snapshot/calculate", `{"legal_entity_id":"ent-1","exposure_currency":"EUR","functional_currency":"USD","correlation_id":"c-1"}`},
	} {
		rr := outageReq(r, c.method, c.path, c.body)
		if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "upstream_dependency_unavailable") {
			t.Errorf("%s %s: want 503 upstream_dependency_unavailable, got %d %s", c.method, c.path, rr.Code, rr.Body.String())
		}
	}
	if len(s.fxExposures) != 0 {
		t.Fatalf("no exposure snapshot may be stored from a partial population, got %d", len(s.fxExposures))
	}
}

func TestLiquidityOutage_ForecastRefused(t *testing.T) {
	rr := outageReq(outageRouter(newMockStore()), http.MethodGet, "/v1/treasury/forecasts?legal_entity_id=ent-1&currency_code=EUR", "")
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "forecast_failed") {
		t.Fatalf("want 503 forecast_failed, got %d %s", rr.Code, rr.Body.String())
	}
}

// Effective cash and the cash position fail closed when obligations-svc cannot answer (SPEC_DEVIATIONS A39); no
// cash-position snapshot is stored.
func TestObligationsOutage_EffectiveCashAndCashPositionRefused(t *testing.T) {
	s := newMockStore()
	c := &mockClients{obErr: domain.ErrObligationsUnavailable}
	h := newTestHandler(s, &mockAuthz{allowed: true}, c, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	rr := outageReq(r, http.MethodGet, "/v1/treasury/effective-cash?legal_entity_id=ent-1&currency_code=EUR", "")
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "upstream_dependency_unavailable") {
		t.Errorf("effective cash: want 503 upstream_dependency_unavailable, got %d %s", rr.Code, rr.Body.String())
	}
	rr = outageReq(r, http.MethodPost, "/v1/treasury/cash-position/calculate", `{"legal_entity_id":"ent-1","reporting_currency":"EUR","correlation_id":"c-1"}`)
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "upstream_dependency_unavailable") {
		t.Errorf("cash position: want 503 upstream_dependency_unavailable, got %d %s", rr.Code, rr.Body.String())
	}
	if len(s.cashPositions) != 0 {
		t.Fatalf("no cash-position snapshot may be stored without obligations, got %d", len(s.cashPositions))
	}
}
