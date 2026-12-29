package ref03_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"zoiko.io/general-ledger-svc/internal/kernel"
	"zoiko.io/general-ledger-svc/internal/ref03"
)

// fakeREF03 serves GET /v1/fx/rates:latest from approved rates keyed "BASE/QUOTE/TYPE" -> market date -> rate.
type fakeREF03 struct {
	*httptest.Server
	mu     sync.Mutex
	rates  map[string]map[string]string
	calls  []url.Values
	header http.Header
	status int
}

func newFake(t *testing.T, rates map[string]map[string]string) *fakeREF03 {
	f := &fakeREF03{rates: rates}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		q := r.URL.Query()
		f.calls, f.header = append(f.calls, q), r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/v1/fx/rates:latest" {
			w.WriteHeader(404)
			_ = json.NewEncoder(w).Encode(map[string]string{"code": "NOT_FOUND"})
			return
		}
		if f.status != 0 {
			w.WriteHeader(f.status)
			_ = json.NewEncoder(w).Encode(map[string]string{"code": "DEPENDENCY_UNAVAILABLE"})
			return
		}
		end, _ := time.Parse("2006-01-02", q.Get("market_date"))
		age, _ := strconv.Atoi(q.Get("max_age_days"))
		best := ""
		for d := range f.rates[q.Get("base")+"/"+q.Get("quote")+"/"+q.Get("rate_type")] {
			day, _ := time.Parse("2006-01-02", d)
			if !day.After(end) && !day.Before(end.AddDate(0, 0, -age)) && d > best {
				best = d
			}
		}
		if best == "" {
			w.WriteHeader(404)
			_ = json.NewEncoder(w).Encode(map[string]string{"code": "FX_RATE_MISSING"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"rate": f.rates[q.Get("base")+"/"+q.Get("quote")+"/"+q.Get("rate_type")][best], "market_date": best,
			"components": []map[string]any{{"observation_id": "obs-" + q.Get("base") + q.Get("quote") + best, "set_id": "set-" + best, "set_version": 2}}})
	}))
	t.Cleanup(f.Close)
	return f
}

var conv = time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)

func source(f *fakeREF03) ref03.Source {
	return ref03.Source{Registry: ref03.NewClient(f.URL, nil), Tenant: "tenant-1"}
}

func code(err error) string {
	var ex *kernel.Exception
	if errors.As(err, &ex) {
		return ex.Code
	}
	return ""
}

func TestSource_UsesThePolicyTypeAndWindow(t *testing.T) {
	f := newFake(t, map[string]map[string]string{"EUR/USD/SPOT": {"2026-09-13": "1.1", "2026-09-10": "1.0"}})
	b, err := source(f).Basis(context.Background(), "SPOT_ON_DATE", "EUR", "USD", conv)
	if err != nil {
		t.Fatal(err)
	}
	if b.Rate != "1.1" || b.AsOf != "2026-09-13" || b.RateType != "SPOT" || b.Source != "REF-03" || b.RateID != "ref03:obs-EURUSD2026-09-13@set-2026-09-13.v2" {
		t.Fatalf("basis %+v", b)
	}
	q := f.calls[0]
	if q.Get("rate_type") != "SPOT" || q.Get("market_date") != "2026-09-15" || q.Get("max_age_days") != "3" {
		t.Fatalf("asked %v; SPOT_ON_DATE is SPOT, up to 3 days old", q)
	}
	if f.header.Get("X-Tenant-Id") != "tenant-1" || f.header.Get("X-Workload-Id") != "general-ledger-svc" || f.header.Get("X-Principal-Id") != "" {
		t.Fatalf("headers %v", f.header)
	}
}

// 3b mapping: TRANSACTION is SPOT on the transaction date exactly (policy max age 0).
func TestSource_TransactionIsSpotOnThatDateOnly(t *testing.T) {
	f := newFake(t, map[string]map[string]string{"EUR/USD/SPOT": {"2026-09-14": "1.1"}})
	_, err := source(f).Basis(context.Background(), "TRANSACTION_ON_DATE", "EUR", "USD", conv)
	if code(err) != "RATE_MISSING" {
		t.Fatalf("yesterday's SPOT is not today's transaction rate: %v", err)
	}
	if q := f.calls[0]; q.Get("rate_type") != "SPOT" || q.Get("max_age_days") != "0" {
		t.Fatalf("asked %v", q)
	}
	f.rates["EUR/USD/SPOT"]["2026-09-15"] = "1.12"
	b, err := source(f).Basis(context.Background(), "TRANSACTION_ON_DATE", "EUR", "USD", conv)
	if err != nil || b.Rate != "1.12" || b.RateType != "TRANSACTION" {
		t.Fatalf("%+v %v", b, err)
	}
}

// Like the kernel's resolver: the direct pair first, the opposite pair inverted only when there is no direct rate.
func TestSource_InvertsOnlyWithoutADirectRate(t *testing.T) {
	f := newFake(t, map[string]map[string]string{"USD/JPY/SPOT": {"2026-09-15": "150"}})
	b, err := source(f).Basis(context.Background(), "SPOT_ON_DATE", "JPY", "USD", conv)
	if err != nil || b.Rate != "0.006666666667" || b.RateID != "ref03:obs-USDJPY2026-09-15@set-2026-09-15.v2:inverse" {
		t.Fatalf("%+v %v", b, err)
	}
	f.rates["JPY/USD/SPOT"] = map[string]string{"2026-09-13": "0.0067"}
	b, err = source(f).Basis(context.Background(), "SPOT_ON_DATE", "JPY", "USD", conv)
	if err != nil || b.Rate != "0.0067" {
		t.Fatalf("a direct rate wins even when older: %+v %v", b, err)
	}
}

// No fallback: REF-03 down is a refused conversion, never GL's own table.
func TestSource_FailsClosed(t *testing.T) {
	f := newFake(t, map[string]map[string]string{})
	if _, err := source(f).Basis(context.Background(), "SPOT_ON_DATE", "EUR", "USD", conv); code(err) != "RATE_MISSING" {
		t.Fatalf("missing: %v", err)
	}
	f.status = 503
	if _, err := source(f).Basis(context.Background(), "SPOT_ON_DATE", "EUR", "USD", conv); code(err) != "RATE_SOURCE_UNAVAILABLE" {
		t.Fatalf("5xx: %v", err)
	}
	f.Close()
	if _, err := source(f).Basis(context.Background(), "SPOT_ON_DATE", "EUR", "USD", conv); code(err) != "RATE_SOURCE_UNAVAILABLE" {
		t.Fatalf("down: %v", err)
	}
	if _, err := source(f).Basis(context.Background(), "NO_SUCH", "EUR", "USD", conv); code(err) != "POLICY_UNKNOWN" {
		t.Fatalf("policy: %v", err)
	}
}

// A misrouted 404 (no FX_RATE_MISSING code) is not "missing": it must not read as a legitimate absence.
func TestClient_MisroutedIsAnErrorNotMissing(t *testing.T) {
	f := newFake(t, nil)
	c := ref03.NewClient(f.URL+"/wrong-prefix", nil)
	_, err := c.Latest(context.Background(), "t", "EUR", "USD", "SPOT", "2026-09-15", 3)
	if err == nil || errors.Is(err, ref03.ErrMissing) {
		t.Fatalf("got %v", err)
	}
}

func TestClient_BreakerFailsFastAfterRepeatedErrors(t *testing.T) {
	f := newFake(t, nil)
	f.status = 503
	c := ref03.NewClient(f.URL, nil)
	for i := 0; i < 5; i++ {
		_, _ = c.Latest(context.Background(), "t", "EUR", "USD", "SPOT", "2026-09-15", 3)
	}
	before := len(f.calls)
	_, err := c.Latest(context.Background(), "t", "EUR", "USD", "SPOT", "2026-09-15", 3)
	if !errors.Is(err, ref03.ErrCircuitOpen) || len(f.calls) != before {
		t.Fatalf("breaker: %v, %d new calls", err, len(f.calls)-before)
	}
}
