package clients

// BNK-08 / BNK-10: an unavailable AR, AP or obligations source is an error, never an empty population
// (SPEC_DEVIATIONS A38). A 200 with an empty list is a real empty population.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
)

type source struct {
	status int    // 0 = 200
	body   string // response body when 200
}

func liquidityServers(t *testing.T, ar, ap, ob source) *Clients {
	t.Helper()
	serve := func(s source) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if s.status != 0 {
				w.WriteHeader(s.status)
				_, _ = w.Write([]byte(`{"error":"down"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(s.body))
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	return New(serve(ap).URL, serve(ar).URL, serve(ob).URL, zap.NewNop())
}

const (
	arBody = `[{"invoice_id":"ar-1","amount":"100.00","currency_code":"EUR","status":"ISSUED","due_date":"2026-12-01T00:00:00Z"},
	          {"invoice_id":"ar-2","amount":"50.00","currency_code":"USD","status":"ISSUED","due_date":"2026-12-01T00:00:00Z"}]`
	apBody = `[{"invoice_id":"ap-1","amount":"40.00","currency_code":"EUR","status":"APPROVED","due_date":"2026-12-05T00:00:00Z"}]`
	obBody = `[{"obligation_id":"ob-1","obligation_status":"OPEN","due_date":"2026-12-10T00:00:00Z"}]`
)

func TestLiquidity_AllSourcesAnswer(t *testing.T) {
	c := liquidityServers(t, source{body: arBody}, source{body: apBody}, source{body: obBody})
	in, out, err := c.GetLiquidityForecastData(context.Background(), "t", "le", "EUR")
	if err != nil {
		t.Fatal(err)
	}
	if len(in) != 1 || in[0].Amount != "100" || len(out) != 2 {
		t.Fatalf("inflows %+v outflows %+v", in, out)
	}
}

// An empty population answered with 200 is real, not an outage.
func TestLiquidity_EmptyListsAreValid(t *testing.T) {
	c := liquidityServers(t, source{body: `[]`}, source{body: `[]`}, source{body: `[]`})
	in, out, err := c.GetLiquidityForecastData(context.Background(), "t", "le", "EUR")
	if err != nil || len(in) != 0 || len(out) != 0 {
		t.Fatalf("%v %v %v", in, out, err)
	}
}

func TestLiquidity_AnUnavailableSourceIsAnErrorNotAnEmptyList(t *testing.T) {
	ok := func() (source, source, source) {
		return source{body: arBody}, source{body: apBody}, source{body: obBody}
	}
	for _, c := range []struct {
		name string
		set  func(ar, ap, ob *source)
		want error
	}{
		{"AR 503", func(ar, _, _ *source) { ar.status = 503 }, domain.ErrARServiceUnavailable},
		{"AR 404 (misrouted)", func(ar, _, _ *source) { ar.status = 404 }, domain.ErrARServiceUnavailable},
		{"AR undecodable", func(ar, _, _ *source) { ar.body = `{"not":"a list"` }, domain.ErrARServiceUnavailable},
		{"AP 500", func(_, ap, _ *source) { ap.status = 500 }, domain.ErrAPServiceUnavailable},
		{"AP 403", func(_, ap, _ *source) { ap.status = 403 }, domain.ErrAPServiceUnavailable},
		{"obligations 503", func(_, _, ob *source) { ob.status = 503 }, domain.ErrObligationsUnavailable},
		{"obligations undecodable", func(_, _, ob *source) { ob.body = `<html>` }, domain.ErrObligationsUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			ar, ap, ob := ok()
			c.set(&ar, &ap, &ob)
			in, out, err := liquidityServers(t, ar, ap, ob).GetLiquidityForecastData(context.Background(), "t", "le", "EUR")
			if !errors.Is(err, c.want) {
				t.Fatalf("want %v, got %v", c.want, err)
			}
			if in != nil || out != nil {
				t.Fatalf("no partial population may be returned with an error: %v %v", in, out)
			}
		})
	}
}

func TestLiquidity_UnreachableSourceIsUnavailable(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	url := down.URL
	down.Close()
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`[]`)) }))
	t.Cleanup(ok.Close)
	c := New(ok.URL, url, ok.URL, zap.NewNop())
	if _, _, err := c.GetLiquidityForecastData(context.Background(), "t", "le", "EUR"); !errors.Is(err, domain.ErrARServiceUnavailable) {
		t.Fatalf("got %v", err)
	}
}

func TestLiquidity_InvalidAmountIsRefused(t *testing.T) {
	bad := `[{"invoice_id":"ar-x","amount":"12.345678","currency_code":"EUR","status":"ISSUED","due_date":"2026-12-01T00:00:00Z"}]`
	c := liquidityServers(t, source{body: bad}, source{body: `[]`}, source{body: `[]`})
	if _, _, err := c.GetLiquidityForecastData(context.Background(), "t", "le", "EUR"); err == nil {
		t.Fatal("an invalid amount must refuse the composition")
	}
}

// GetOutstandingObligations (effective cash, cash position): obligations-svc must answer; a 404 is not "none"
// (SPEC_DEVIATIONS A39). A 200 with an empty list is.
func TestOutstandingObligations_FailsClosed(t *testing.T) {
	for _, c := range []struct {
		name   string
		src    source
		wantOK bool
	}{
		{"list", source{body: obBody}, true},
		{"empty list", source{body: `[]`}, true},
		{"404 (misrouted)", source{status: 404}, false},
		{"503", source{status: 503}, false},
		{"undecodable", source{body: `{"oops"`}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got url.Values
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.URL.Query()
				if r.Header.Get("X-Tenant-Id") != "t" {
					w.WriteHeader(400)
					return
				}
				if c.src.status != 0 {
					w.WriteHeader(c.src.status)
					return
				}
				_, _ = w.Write([]byte(c.src.body))
			}))
			t.Cleanup(srv.Close)
			payroll, tax, err := New("", "", srv.URL, zap.NewNop()).GetOutstandingObligations(context.Background(), "t", "le", "EUR")
			if c.wantOK {
				if err != nil || payroll != "0" || tax != "0" {
					t.Fatalf("%q %q %v", payroll, tax, err)
				}
				if got.Get("legal_entity_id") != "le" || got.Get("status") != "OPEN" {
					t.Fatalf("query %v", got)
				}
				return
			}
			if !errors.Is(err, domain.ErrObligationsUnavailable) {
				t.Fatalf("want ErrObligationsUnavailable, got %q %q %v", payroll, tax, err)
			}
		})
	}
	down := httptest.NewServer(http.NotFoundHandler())
	u := down.URL
	down.Close()
	if _, _, err := New("", "", u, zap.NewNop()).GetOutstandingObligations(context.Background(), "t", "le", "EUR"); !errors.Is(err, domain.ErrObligationsUnavailable) {
		t.Fatalf("unreachable: %v", err)
	}
}
