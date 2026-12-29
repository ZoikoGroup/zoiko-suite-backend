package handler_test

// FX_RATE_SOURCE_MODE=registry: BNK-10 translates exposure at REF-03's approved SPOT rate, records which REF-03
// observation it used, and treasury's own fx_rates take no new rates.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

type stubREF03 struct {
	rate  *domain.FXRate
	err   error
	asked []string
}

func (s *stubREF03) Latest(_ context.Context, tenant, base, quote string) (*domain.FXRate, error) {
	s.asked = append(s.asked, tenant+"|"+base+"/"+quote)
	return s.rate, s.err
}

func registryRouter(s *mockStore, c *mockClients, rates handler.FXRates) chi.Router {
	h := newTestHandler(s, &mockAuthz{allowed: true}, c, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency()).WithFXRates(rates)
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	return r
}

func send(r chi.Router, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	return rr
}

func TestRegistryMode_RecordFXRateRefused(t *testing.T) {
	s := newMockStore()
	rr := send(registryRouter(s, &mockClients{}, &stubREF03{}), http.MethodPost, "/v1/treasury/fx/rates", `{"currency_pair":"EUR/USD","rate":1.1}`)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "fx_rates_owned_by_ref03") {
		t.Fatalf("want 409 fx_rates_owned_by_ref03, got %d %s", rr.Code, rr.Body.String())
	}
	if len(s.fxRates) != 0 {
		t.Fatal("nothing may be recorded locally")
	}
}

func TestRegistryMode_SnapshotUsesAndRecordsTheREF03Rate(t *testing.T) {
	now := time.Now().UTC()
	s := newMockStore()
	// A local rate exists and must be ignored in registry mode.
	s.fxRates = map[string]*domain.FXRate{"EUR/USD": {RateID: "local-1", CurrencyPair: "EUR/USD", Rate: "9.99", EffectiveAt: now}}
	c := &mockClients{
		inflowsData:  []domain.ExpectedCashFlow{{Amount: "1000", DueDate: now.AddDate(0, 0, 10), Category: "RECEIVABLE"}},
		outflowsData: []domain.ExpectedCashFlow{{Amount: "400", DueDate: now.AddDate(0, 0, 10), Category: "PAYABLE"}},
	}
	ref := &stubREF03{rate: &domain.FXRate{RateID: "ref03:obs-1", CurrencyPair: "EUR/USD", Rate: "1.10000000", EffectiveAt: now.Truncate(24 * time.Hour)}}
	rr := send(registryRouter(s, c, ref), http.MethodPost, "/v1/treasury/fx/exposure-snapshot/calculate",
		`{"legal_entity_id":"ent-123","exposure_currency":"EUR","functional_currency":"USD","correlation_id":"corr-1"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("calculate: %d %s", rr.Code, rr.Body.String())
	}
	var snap domain.FXExposureSnapshot
	_ = json.Unmarshal(rr.Body.Bytes(), &snap)
	if snap.RateVersion != "ref03:obs-1" || snap.NetExposureAmount != domain.Decimal("660") {
		t.Fatalf("snapshot must use and name the REF-03 rate: version %q net %v", snap.RateVersion, snap.NetExposureAmount)
	}
	if len(ref.asked) != 1 || ref.asked[0] != "tenant-abc|EUR/USD" {
		t.Fatalf("asked %v", ref.asked)
	}
}

func TestRegistryMode_MissingAndUnavailableAreDistinct(t *testing.T) {
	path := "/v1/treasury/fx/exposure?legal_entity_id=ent-123&exposure_currency=EUR&functional_currency=USD"
	missing := send(registryRouter(newMockStore(), &mockClients{}, &stubREF03{err: domain.ErrFXRateNotFound}), http.MethodGet, path, "")
	if missing.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing: %d %s", missing.Code, missing.Body.String())
	}
	down := send(registryRouter(newMockStore(), &mockClients{}, &stubREF03{err: errors.New("REF-03 exchange rates could not be read")}), http.MethodGet, path, "")
	if down.Code != http.StatusServiceUnavailable || !strings.Contains(down.Body.String(), "fx_rate_source_unavailable") {
		t.Fatalf("unavailable: %d %s", down.Code, down.Body.String())
	}
}
