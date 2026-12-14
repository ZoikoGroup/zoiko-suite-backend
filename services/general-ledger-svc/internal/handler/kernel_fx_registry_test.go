package handler_test

// FX step 3d (FX_RATE_SOURCE_MODE=registry): REF-03 is the only exchange-rate source. GL's own rate store takes no
// new rates (a rate keyed there would be stored but never used), and every resolution comes from REF-03.

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	svcmiddleware "zoiko.io/general-ledger-svc/internal/middleware"

	"zoiko.io/general-ledger-svc/internal/handler"
	"zoiko.io/general-ledger-svc/internal/kernel"
	"zoiko.io/general-ledger-svc/internal/ref03"
)

type stubREF03 struct{ asked []string }

func (s *stubREF03) Latest(_ context.Context, tenant, base, quote, typ, day string, age int) (*ref03.Latest, error) {
	s.asked = append(s.asked, tenant+"|"+base+"/"+quote+"|"+typ+"|"+day)
	if base+quote != "EURUSD" {
		return nil, ref03.ErrMissing
	}
	return &ref03.Latest{Rate: big.NewRat(1105, 1000), MarketDate: day, ObservationID: "obs-1", SetID: "set-1", SetVersion: 1}, nil
}

func kernelRouter(reg ref03.Registry) chi.Router {
	h := handler.NewKernel(&kernel.Service{}, nil, nil, nil, nil, &recordingAuthZ{}, zap.NewNop())
	if reg != nil {
		h.WithFXRegistry(reg)
	}
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	handler.RegisterKernelRoutes(r, h)
	return r
}

func kernelReq(r chi.Router, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", "11111111-1111-1111-1111-111111111111")
	req.Header.Set("X-Principal-Id", "principal-1")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestRegistryMode_GLRateStoreTakesNoNewRates(t *testing.T) {
	r := kernelRouter(&stubREF03{})
	rate := `{"base_currency":"EUR","quote_currency":"USD","rate":"1.1","rate_type":"SPOT","effective_at":"2026-09-15","rate_date":"2026-09-15","source":"ECB","source_rate_id":"x","reason":"r"}`
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/fx-rates", rate},
		{http.MethodPost, "/v1/fx-rate-overrides", rate},
		{http.MethodPost, "/v1/fx-rate-overrides/ovr-1/approve", `{"note":"ok"}`},
		{http.MethodPost, "/v1/fx-rate-overrides/ovr-1/reject", `{"note":"no"}`},
	} {
		rec := kernelReq(r, c.method, c.path, c.body)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "fx_rates_owned_by_ref03") {
			t.Errorf("%s %s: want 409 fx_rates_owned_by_ref03, got %d %s", c.method, c.path, rec.Code, rec.Body.String())
		}
	}
}

func TestRegistryMode_ResolutionComesFromREF03(t *testing.T) {
	reg := &stubREF03{}
	r := kernelRouter(reg)
	rec := kernelReq(r, http.MethodGet, "/v1/fx-rate-resolutions?from=EUR&to=USD&date=2026-09-15&policy_id=SPOT_ON_DATE", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	var b kernel.FXBasis
	_ = json.Unmarshal(rec.Body.Bytes(), &b)
	if b.Rate != "1.105" || b.Source != "REF-03" || !strings.HasPrefix(b.RateID, "ref03:obs-1@set-1.v1") {
		t.Fatalf("basis %+v", b)
	}
	if len(reg.asked) != 1 || reg.asked[0] != "11111111-1111-1111-1111-111111111111|EUR/USD|SPOT|2026-09-15" {
		t.Fatalf("asked %v", reg.asked)
	}
	// Missing in REF-03 is refused, not answered from GL's table.
	rec = kernelReq(r, http.MethodGet, "/v1/fx-rate-resolutions?from=GBP&to=USD&date=2026-09-15&policy_id=SPOT_ON_DATE", "")
	if rec.Code == http.StatusOK || !strings.Contains(rec.Body.String(), "RATE_MISSING") {
		t.Fatalf("want RATE_MISSING, got %d %s", rec.Code, rec.Body.String())
	}
}

// Without registry mode the GL store still takes rates (the request reaches the store, which this router has none of).
func TestOtherModes_GLRateStoreStillOpen(t *testing.T) {
	rec := kernelReq(kernelRouter(nil), http.MethodPost, "/v1/fx-rates",
		`{"base_currency":"EUR","quote_currency":"USD","rate":"1.1","rate_type":"SPOT","effective_at":"2026-09-15","rate_date":"2026-09-15","source":"ECB","source_rate_id":"x"}`)
	if rec.Code == http.StatusConflict {
		t.Fatalf("only registry mode refuses: %d %s", rec.Code, rec.Body.String())
	}
}
