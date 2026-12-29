package handler_test

// TR-17b1 (SPEC_DEVIATIONS B56): an FX exposure is measured against the legal entity's functional currency from REF-01,
// translated into the reporting currency the caller asks for, and lists its coverage and rate basis.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
)

// stubREF01 is REF-01 answering one functional currency (or an error) for every entity, and counting the questions.
type stubREF01 struct {
	fc    *domain.EntityFunctionalCurrency
	err   error
	asked []string
}

func (s *stubREF01) FunctionalCurrency(_ context.Context, tenantID, legalEntityID string) (*domain.EntityFunctionalCurrency, error) {
	s.asked = append(s.asked, tenantID+"|"+legalEntityID)
	return s.fc, s.err
}

func gbpEntity() *stubREF01 {
	return &stubREF01{fc: &domain.EntityFunctionalCurrency{Currency: "GBP", EntityVersion: 12}}
}

// tr17b1Fixture: EUR exposure of ent-123, EUR/USD recorded at 1.10, one receivable and one payable.
func tr17b1Fixture() (*mockStore, *mockClients) {
	now := time.Now().UTC()
	s := newMockStore()
	s.fxRates = map[string]*domain.FXRate{"EUR/USD": {RateID: "rate-1", CurrencyPair: "EUR/USD", Rate: "1.10", EffectiveAt: now}}
	c := &mockClients{
		inflowsData:  []domain.ExpectedCashFlow{{Amount: "1000", DueDate: now.AddDate(0, 0, 10), Category: "RECEIVABLE"}},
		outflowsData: []domain.ExpectedCashFlow{{Amount: "400", DueDate: now.AddDate(0, 0, 40), Category: "PAYABLE"}},
	}
	return s, c
}

func tr17b1Router(s *mockStore, c *mockClients, ref01 handler.EntityFunctionalCurrencies, authzAllowed bool, rates handler.FXRates) chi.Router {
	h := newTestHandler(s, &mockAuthz{allowed: authzAllowed}, c, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	h.WithEntityFunctionalCurrencies(ref01)
	if rates != nil {
		h.WithFXRates(rates)
	}
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	return r
}

const tr17b1Live = "/v1/treasury/fx/exposure?legal_entity_id=ent-123&exposure_currency=EUR&reporting_currency=USD"

func TestTR17b1_ExposureRecordsItsBasis(t *testing.T) {
	s, c := tr17b1Fixture()
	ref := gbpEntity()
	rr := send(tr17b1Router(s, c, ref, true, nil), http.MethodGet, tr17b1Live, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("exposure: %d %s", rr.Code, rr.Body.String())
	}
	var resp domain.FXExposureResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.EntityFunctionalCurrency != "GBP" || resp.EntityFunctionalCurrencySource != "REF-01" || resp.EntityFunctionalCurrencyVersion != 12 {
		t.Fatalf("functional currency: %q %q %d", resp.EntityFunctionalCurrency, resp.EntityFunctionalCurrencySource, resp.EntityFunctionalCurrencyVersion)
	}
	// Translated into the reporting currency; functional_currency keeps its former meaning (the same currency).
	if resp.ReportingCurrency != "USD" || resp.FunctionalCurrency != "USD" || resp.TotalFunctionalAmount != "660" {
		t.Fatalf("reporting %q functional %q total %s", resp.ReportingCurrency, resp.FunctionalCurrency, resp.TotalFunctionalAmount)
	}
	if !reflect.DeepEqual(resp.Coverage, domain.FXCoverage()) {
		t.Fatalf("coverage %+v", resp.Coverage)
	}
	if resp.RateBasis != domain.FXRateBasisTreasuryRecorded || !strings.Contains(resp.RateBasisNote, "not a forward valuation") {
		t.Fatalf("rate basis %q note %q", resp.RateBasis, resp.RateBasisNote)
	}
	if len(ref.asked) != 1 || ref.asked[0] != "tenant-abc|ent-123" {
		t.Fatalf("REF-01 asked %v", ref.asked)
	}
}

func TestTR17b1_RateBasisFollowsTheRateSource(t *testing.T) {
	s, c := tr17b1Fixture()
	ref03 := &stubREF03{rate: &domain.FXRate{RateID: "ref03:obs-1", CurrencyPair: "EUR/USD", Rate: "1.10000000", EffectiveAt: time.Now().UTC()}}
	rr := send(tr17b1Router(s, c, gbpEntity(), true, ref03), http.MethodGet, tr17b1Live, "")
	var resp domain.FXExposureResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if rr.Code != http.StatusOK || resp.RateBasis != domain.FXRateBasisREF03Spot || !strings.Contains(resp.RateBasisNote, "SPOT") {
		t.Fatalf("registry mode: %d basis %q note %q", rr.Code, resp.RateBasis, resp.RateBasisNote)
	}

	// Exposure currency = reporting currency (EUR exposure of a GBP entity, shown in EUR): nothing is translated.
	s2, c2 := tr17b1Fixture()
	rr = send(tr17b1Router(s2, c2, gbpEntity(), true, nil), http.MethodGet,
		"/v1/treasury/fx/exposure?legal_entity_id=ent-123&exposure_currency=EUR&reporting_currency=EUR", "")
	resp = domain.FXExposureResponse{}
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if rr.Code != http.StatusOK || resp.RateBasis != domain.FXRateBasisIdentity || resp.RateUsed != "1" || resp.TotalFunctionalAmount != "600" {
		t.Fatalf("identity: %d basis %q rate %s total %s", rr.Code, resp.RateBasis, resp.RateUsed, resp.TotalFunctionalAmount)
	}
	// In registry mode too: no rate is asked for, and none is claimed.
	s3, c3 := tr17b1Fixture()
	ref03 = &stubREF03{rate: &domain.FXRate{RateID: "ref03:obs-1", CurrencyPair: "EUR/EUR", Rate: "1", EffectiveAt: time.Now().UTC()}}
	rr = send(tr17b1Router(s3, c3, gbpEntity(), true, ref03), http.MethodGet,
		"/v1/treasury/fx/exposure?legal_entity_id=ent-123&exposure_currency=EUR&reporting_currency=EUR", "")
	resp = domain.FXExposureResponse{}
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if rr.Code != http.StatusOK || resp.RateBasis != domain.FXRateBasisIdentity || len(ref03.asked) != 0 {
		t.Fatalf("identity in registry mode: %d basis %q, REF-03 asked %v", rr.Code, resp.RateBasis, ref03.asked)
	}
}

// T15a: an exposure in the entity's own functional currency is not an FX exposure, on every calculating route, and
// nothing is read or stored for it.
func TestTR17b1_ExposureInTheFunctionalCurrencyIsRefused(t *testing.T) {
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/v1/treasury/fx/exposure?legal_entity_id=ent-123&exposure_currency=GBP&reporting_currency=USD", ""},
		{http.MethodPost, "/v1/treasury/fx/scenario", `{"legal_entity_id":"ent-123","exposure_currency":"GBP","reporting_currency":"USD","hypothetical_rate":1.2}`},
		{http.MethodPost, "/v1/treasury/fx/exposure-snapshot/calculate", `{"legal_entity_id":"ent-123","exposure_currency":"GBP","reporting_currency":"USD"}`},
		{http.MethodPost, "/v1/treasury/fx/exposure-snapshot/refresh", `{"legal_entity_id":"ent-123","exposure_currency":"GBP","functional_currency":"GBP"}`},
	} {
		s, c := tr17b1Fixture()
		rr := send(tr17b1Router(s, c, gbpEntity(), true, nil), tc.method, tc.path, tc.body)
		if rr.Code != http.StatusUnprocessableEntity || !strings.Contains(rr.Body.String(), "not_a_foreign_currency") {
			t.Errorf("%s %s: want 422 not_a_foreign_currency, got %d %s", tc.method, tc.path, rr.Code, rr.Body.String())
		}
		if len(c.forecastAsked) != 0 || len(s.fxExposures) != 0 {
			t.Errorf("%s %s: flows read %v, snapshots %d", tc.method, tc.path, c.forecastAsked, len(s.fxExposures))
		}
	}
}

// The functional currency is never the caller's in REF-01's place: unknown entity 422, unreadable registry 503.
func TestTR17b1_RegistryAnswersDecide(t *testing.T) {
	cases := []struct {
		name string
		ref  handler.EntityFunctionalCurrencies
		code int
		want string
	}{
		{"unknown entity", &stubREF01{err: domain.ErrLegalEntityNotInRegistry}, http.StatusUnprocessableEntity, "legal_entity_not_found"},
		{"registry down", &stubREF01{err: errors.New("REF-01 legal entity could not be read")}, http.StatusServiceUnavailable, "functional_currency_unavailable"},
		{"no answer", &stubREF01{}, http.StatusServiceUnavailable, "functional_currency_unavailable"},
		{"malformed currency", &stubREF01{fc: &domain.EntityFunctionalCurrency{Currency: "gbp"}}, http.StatusServiceUnavailable, "functional_currency_unavailable"},
		{"not configured", nil, http.StatusServiceUnavailable, "functional_currency_unavailable"},
	}
	for _, tc := range cases {
		for _, route := range []struct{ method, path, body string }{
			{http.MethodGet, tr17b1Live, ""},
			{http.MethodPost, "/v1/treasury/fx/scenario", `{"legal_entity_id":"ent-123","exposure_currency":"EUR","reporting_currency":"USD","hypothetical_rate":1.2}`},
			{http.MethodPost, "/v1/treasury/fx/exposure-snapshot/calculate", `{"legal_entity_id":"ent-123","exposure_currency":"EUR","reporting_currency":"USD"}`},
			{http.MethodPost, "/v1/treasury/fx/exposure-snapshot/refresh", `{"legal_entity_id":"ent-123","exposure_currency":"EUR","reporting_currency":"USD"}`},
		} {
			s, c := tr17b1Fixture()
			h := newTestHandler(s, &mockAuthz{allowed: true}, c, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
			h.WithEntityFunctionalCurrencies(tc.ref) // nil: not configured
			r := chi.NewRouter()
			handler.RegisterRoutes(r, h)
			rr := send(r, route.method, route.path, route.body)
			if rr.Code != tc.code || !strings.Contains(rr.Body.String(), tc.want) {
				t.Errorf("%s, %s %s: want %d %s, got %d %s", tc.name, route.method, route.path, tc.code, tc.want, rr.Code, rr.Body.String())
			}
			if len(s.fxExposures) != 0 || len(c.forecastAsked) != 0 {
				t.Errorf("%s, %s: something was read or stored", tc.name, route.path)
			}
		}
	}
}

// Authorization comes first: a caller without permission learns nothing of the entity from the registry.
func TestTR17b1_RegistryNotAskedBeforeAuthorization(t *testing.T) {
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, tr17b1Live, ""},
		{http.MethodPost, "/v1/treasury/fx/scenario", `{"legal_entity_id":"ent-123","exposure_currency":"EUR","reporting_currency":"USD","hypothetical_rate":1.2}`},
		{http.MethodPost, "/v1/treasury/fx/exposure-snapshot/calculate", `{"legal_entity_id":"ent-123","exposure_currency":"EUR","reporting_currency":"USD"}`},
		{http.MethodPost, "/v1/treasury/fx/exposure-snapshot/refresh", `{"legal_entity_id":"ent-123","exposure_currency":"EUR","reporting_currency":"USD"}`},
	} {
		s, c := tr17b1Fixture()
		ref := gbpEntity()
		rr := send(tr17b1Router(s, c, ref, false, nil), tc.method, tc.path, tc.body)
		if rr.Code != http.StatusForbidden || len(ref.asked) != 0 {
			t.Errorf("%s %s: want 403 with REF-01 not asked, got %d, asked %v", tc.method, tc.path, rr.Code, ref.asked)
		}
	}
}

// reporting_currency, or functional_currency (its former name), alone or agreeing; ISO codes on calculation.
func TestTR17b1_ReportingCurrencyParameter(t *testing.T) {
	cases := []struct {
		query string
		code  int
		want  string
	}{
		{"exposure_currency=EUR&reporting_currency=USD", http.StatusOK, ""},
		{"exposure_currency=EUR&functional_currency=USD", http.StatusOK, ""},
		{"exposure_currency=EUR&reporting_currency=USD&functional_currency=USD", http.StatusOK, ""},
		{"exposure_currency=EUR&reporting_currency=USD&functional_currency=GBP", http.StatusBadRequest, "conflicting_fields"},
		{"exposure_currency=EUR", http.StatusBadRequest, "missing_fields"},
		{"reporting_currency=USD", http.StatusBadRequest, "missing_fields"},
		{"exposure_currency=eur&reporting_currency=USD", http.StatusBadRequest, "invalid_currency"},
		{"exposure_currency=EUR&reporting_currency=usd", http.StatusBadRequest, "invalid_currency"},
		{"exposure_currency=EURO&reporting_currency=USD", http.StatusBadRequest, "invalid_currency"},
	}
	for _, tc := range cases {
		s, c := tr17b1Fixture()
		ref := gbpEntity()
		rr := send(tr17b1Router(s, c, ref, true, nil), http.MethodGet, "/v1/treasury/fx/exposure?legal_entity_id=ent-123&"+tc.query, "")
		if rr.Code != tc.code || !strings.Contains(rr.Body.String(), tc.want) {
			t.Errorf("%s: want %d %s, got %d %s", tc.query, tc.code, tc.want, rr.Code, rr.Body.String())
		}
		if tc.code == http.StatusBadRequest && len(ref.asked) != 0 {
			t.Errorf("%s: REF-01 asked for a refused request", tc.query)
		}
	}
	// The body fields of calculate follow the same rule.
	s, c := tr17b1Fixture()
	rr := send(tr17b1Router(s, c, gbpEntity(), true, nil), http.MethodPost, "/v1/treasury/fx/exposure-snapshot/calculate",
		`{"legal_entity_id":"ent-123","exposure_currency":"EUR","reporting_currency":"USD","functional_currency":"EUR"}`)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "conflicting_fields") || len(s.fxExposures) != 0 {
		t.Fatalf("calculate with two reporting currencies: %d %s", rr.Code, rr.Body.String())
	}
}

// A snapshot records the basis; refresh and lineage carry it; the maturity profile names the rate basis.
func TestTR17b1_SnapshotStoresAndShowsItsBasis(t *testing.T) {
	s, c := tr17b1Fixture()
	r := tr17b1Router(s, c, gbpEntity(), true, nil)
	rr := send(r, http.MethodPost, "/v1/treasury/fx/exposure-snapshot/calculate", `{"legal_entity_id":"ent-123","exposure_currency":"EUR","reporting_currency":"USD"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("calculate: %d %s", rr.Code, rr.Body.String())
	}
	var snap domain.FXExposureSnapshot
	_ = json.Unmarshal(rr.Body.Bytes(), &snap)
	stored := s.fxExposures[snap.SnapshotID]
	if stored == nil || stored.FunctionalCurrency != "USD" || stored.EntityFunctionalCurrency != "GBP" || stored.RateBasis != domain.FXRateBasisTreasuryRecorded ||
		!reflect.DeepEqual(stored.Coverage, domain.FXCoverage()) || stored.EntityFunctionalCurrencyVersion == nil || *stored.EntityFunctionalCurrencyVersion != 12 {
		t.Fatalf("stored %+v", stored)
	}

	refreshed := send(r, http.MethodPost, "/v1/treasury/fx/exposure-snapshot/refresh",
		`{"legal_entity_id":"ent-123","exposure_currency":"EUR","reporting_currency":"USD","prior_snapshot_id":"`+snap.SnapshotID+`"}`)
	var next domain.FXExposureSnapshot
	_ = json.Unmarshal(refreshed.Body.Bytes(), &next)
	if refreshed.Code != http.StatusCreated || next.EntityFunctionalCurrency != "GBP" || s.fxExposures[snap.SnapshotID].Status != domain.FXExposureSuperseded {
		t.Fatalf("refresh: %d %s", refreshed.Code, refreshed.Body.String())
	}

	lineage := send(r, http.MethodGet, "/v1/treasury/fx/exposure-snapshot/"+next.SnapshotID+"/lineage", "")
	var lin map[string]any
	_ = json.Unmarshal(lineage.Body.Bytes(), &lin)
	if lineage.Code != http.StatusOK || lin["entity_functional_currency"] != "GBP" || lin["reporting_currency"] != "USD" ||
		lin["rate_basis"] != domain.FXRateBasisTreasuryRecorded || lin["entity_functional_currency_source"] != "REF-01" {
		t.Fatalf("lineage: %d %v", lineage.Code, lin)
	}
	if cov, ok := lin["coverage"].([]any); !ok || len(cov) != len(domain.FXCoverage()) {
		t.Fatalf("lineage coverage %v", lin["coverage"])
	}

	profile := send(r, http.MethodGet, "/v1/treasury/fx/exposure-snapshot/maturity-profile?legal_entity_id=ent-123&exposure_currency=EUR&reporting_currency=USD", "")
	var prof map[string]any
	_ = json.Unmarshal(profile.Body.Bytes(), &prof)
	if profile.Code != http.StatusOK || prof["rate_basis"] != domain.FXRateBasisTreasuryRecorded || prof["reporting_currency"] != "USD" {
		t.Fatalf("maturity profile: %d %v", profile.Code, prof)
	}
}

// Reads of stored snapshots take reporting_currency too, and do not hold a snapshot stored before TR-17b1 to the ISO
// form; such a snapshot shows no basis.
func TestTR17b1_ReadsFindSnapshotsStoredBefore(t *testing.T) {
	s := newMockStore()
	s.fxExposures = map[string]*domain.FXExposureSnapshot{
		"legacy": {SnapshotID: "legacy", TenantID: "tenant-abc", LegalEntityID: "ent-123", ExposureCurrency: "eur", FunctionalCurrency: "usd", CreatedAt: time.Now().UTC()},
	}
	r := tr17b1Router(s, &mockClients{}, gbpEntity(), true, nil)
	for _, path := range []string{
		"/v1/treasury/fx/exposure-snapshot?legal_entity_id=ent-123&exposure_currency=eur&reporting_currency=usd",
		"/v1/treasury/fx/exposure-snapshot?legal_entity_id=ent-123&exposure_currency=eur&functional_currency=usd",
		"/v1/treasury/fx/exposure-snapshot/as-of?legal_entity_id=ent-123&exposure_currency=eur&reporting_currency=usd",
	} {
		rr := send(r, http.MethodGet, path, "")
		var snap domain.FXExposureSnapshot
		_ = json.Unmarshal(rr.Body.Bytes(), &snap)
		if rr.Code != http.StatusOK || snap.SnapshotID != "legacy" || snap.EntityFunctionalCurrency != "" || snap.Coverage != nil {
			t.Errorf("%s: %d %s", path, rr.Code, rr.Body.String())
		}
	}
	rr := send(r, http.MethodGet, "/v1/treasury/fx/exposure-snapshot?legal_entity_id=ent-123&exposure_currency=eur&reporting_currency=usd&functional_currency=gbp", "")
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "conflicting_fields") {
		t.Fatalf("read with two reporting currencies: %d %s", rr.Code, rr.Body.String())
	}
}

// The scenario's current side is translated at the recorded rate; its scenario side says it is hypothetical.
func TestTR17b1_ScenarioLabelsBothSides(t *testing.T) {
	s, c := tr17b1Fixture()
	rr := send(tr17b1Router(s, c, gbpEntity(), true, nil), http.MethodPost, "/v1/treasury/fx/scenario",
		`{"legal_entity_id":"ent-123","exposure_currency":"EUR","reporting_currency":"USD","hypothetical_rate":1.2}`)
	var resp domain.FXScenarioResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if rr.Code != http.StatusOK || resp.Current.RateBasis != domain.FXRateBasisTreasuryRecorded || resp.Scenario.RateBasis != domain.FXRateBasisHypothetical ||
		resp.Scenario.EntityFunctionalCurrency != "GBP" || resp.FunctionalAmountDelta != "60" {
		t.Fatalf("scenario: %d current %q scenario %q delta %s", rr.Code, resp.Current.RateBasis, resp.Scenario.RateBasis, resp.FunctionalAmountDelta)
	}
}

// A flow of a class the coverage does not count is refused, never counted unlisted.
func TestTR17b1_UncountedFlowClassIsRefused(t *testing.T) {
	for _, category := range []string{"OBLIGATION", "INTERCOMPANY", "FORECAST", ""} {
		s, c := tr17b1Fixture()
		c.outflowsData = append(c.outflowsData, domain.ExpectedCashFlow{Amount: "0", DueDate: time.Now().UTC().AddDate(0, 0, 5), Category: category})
		r := tr17b1Router(s, c, gbpEntity(), true, nil)
		if rr := send(r, http.MethodGet, tr17b1Live, ""); rr.Code != http.StatusServiceUnavailable {
			t.Errorf("live, class %q: %d %s", category, rr.Code, rr.Body.String())
		}
		if rr := send(r, http.MethodPost, "/v1/treasury/fx/exposure-snapshot/calculate", `{"legal_entity_id":"ent-123","exposure_currency":"EUR","reporting_currency":"USD"}`); rr.Code != http.StatusServiceUnavailable || len(s.fxExposures) != 0 {
			t.Errorf("calculate, class %q: %d %s", category, rr.Code, rr.Body.String())
		}
	}
}
