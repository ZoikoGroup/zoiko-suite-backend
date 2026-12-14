package fxshadow_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"zoiko.io/general-ledger-svc/internal/fxshadow"
	"zoiko.io/general-ledger-svc/internal/kernel"
)

// ── fakes ────────────────────────────────────────────────────────────────────

// glSource is the kernel's own resolver as the shadow sees it.
type glSource struct {
	basis *kernel.FXBasis
	err   error
}

func (g glSource) Basis(context.Context, string, string, string, time.Time) (*kernel.FXBasis, error) {
	return g.basis, g.err
}

// registry serves GET /v1/fx/rates from a map keyed "BASE/QUOTE/TYPE/DATE" -> rate.
type registry struct {
	*httptest.Server
	mu     sync.Mutex
	rates  map[string]string
	calls  []url.Values
	header http.Header
	status int // non-zero: answer every call with this status and code
	code   string
	delay  time.Duration
}

func newRegistry(t *testing.T, rates map[string]string) *registry {
	g := &registry{rates: rates}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.delay > 0 {
			select {
			case <-time.After(g.delay):
			case <-r.Context().Done():
				return
			}
		}
		g.mu.Lock()
		q := r.URL.Query()
		g.calls, g.header = append(g.calls, q), r.Header.Clone()
		g.mu.Unlock()
		w.Header().Set("Content-Type", "application/problem+json")
		if r.URL.Path != "/v1/fx/rates" {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"code":"NOT_FOUND"}`)
			return
		}
		if g.status != 0 {
			w.WriteHeader(g.status)
			fmt.Fprintf(w, `{"code":%q}`, g.code)
			return
		}
		rate, ok := g.rates[q.Get("base")+"/"+q.Get("quote")+"/"+q.Get("rate_type")+"/"+q.Get("market_date")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"code":"FX_RATE_MISSING","status":404}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"base_currency":%q,"quote_currency":%q,"rate_type":%q,"market_date":%q,"rate":%q,"method":"DIRECT"}`,
			q.Get("base"), q.Get("quote"), q.Get("rate_type"), q.Get("market_date"), rate)
	}))
	t.Cleanup(g.Close)
	return g
}

func (g *registry) queries() []url.Values {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]url.Values(nil), g.calls...)
}

type env struct {
	shadow *fxshadow.Shadow
	reg    *prometheus.Registry
	logs   *observer.ObservedLogs
}

func newEnv(t *testing.T, registryURL string, timeout time.Duration) *env {
	t.Helper()
	reg := prometheus.NewRegistry()
	core, logs := observer.New(zapcore.WarnLevel)
	s := fxshadow.New(fxshadow.NewClient(registryURL, nil), fxshadow.NewMetrics(reg), zap.New(core), timeout)
	return &env{shadow: s, reg: reg, logs: logs}
}

func (e *env) count(name string, labels map[string]string) float64 {
	mfs, _ := e.reg.Gather()
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if matches(m, labels) {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func matches(m *dto.Metric, labels map[string]string) bool {
	n := 0
	for _, lp := range m.GetLabel() {
		if want, ok := labels[lp.GetName()]; ok {
			if want != lp.GetValue() {
				return false
			}
			n++
		}
	}
	return n == len(labels)
}

func (e *env) comparison(gl, registry, agree string) float64 {
	return e.count("gl_fx_rate_shadow_comparisons_total", map[string]string{"gl": gl, "registry": registry, "agree": agree})
}

func (e *env) skipped(reason string) float64 {
	return e.count("gl_fx_rate_shadow_skipped_total", map[string]string{"reason": reason})
}

var convDay = time.Date(2026, 9, 15, 10, 30, 0, 0, time.UTC)

func basis(rate, asOf string) *kernel.FXBasis {
	return &kernel.FXBasis{Rate: rate, RateType: "SPOT", Source: "ECB", AsOf: asOf, RateID: "r-1"}
}

func resolve(t *testing.T, e *env, gl glSource, policy, from, to string) (*kernel.FXBasis, error) {
	t.Helper()
	b, err := e.shadow.Wrap("tenant-1", gl).Basis(context.Background(), policy, from, to, convDay)
	e.shadow.Drain()
	return b, err
}

// ── tests ────────────────────────────────────────────────────────────────────

func TestShadow_ReturnsExactlyWhatTheKernelResolved(t *testing.T) {
	g := newRegistry(t, map[string]string{"EUR/USD/SPOT/2026-09-15": "9.99"}) // registry disagrees wildly
	e := newEnv(t, g.URL, time.Second)
	want := basis("1.1", "2026-09-15")
	got, err := resolve(t, e, glSource{basis: want}, "SPOT_ON_DATE", "EUR", "USD")
	if err != nil || got != want {
		t.Fatalf("the shadow must not change the kernel's answer: %v %v", got, err)
	}
	wantErr := kernel.NewException(kernel.FamFX, "RATE_MISSING", "none")
	if _, err := resolve(t, e, glSource{err: wantErr}, "SPOT_ON_DATE", "EUR", "USD"); err != wantErr {
		t.Fatalf("the kernel's error must pass through unchanged, got %v", err)
	}
}

func TestShadow_Agreement(t *testing.T) {
	cases := []struct {
		name          string
		rates         map[string]string
		gl            glSource
		glLabel, reg  string
		agree         string
		wantCalls     int
		wantQueryDate string
	}{
		{"same rate on the day", map[string]string{"EUR/USD/SPOT/2026-09-15": "1.10000"},
			glSource{basis: basis("1.1", "2026-09-15")}, "found", "found", "true", 1, "2026-09-15"},
		{"different rate", map[string]string{"EUR/USD/SPOT/2026-09-15": "1.1002"},
			glSource{basis: basis("1.1", "2026-09-15")}, "found", "found", "false", 1, "2026-09-15"},
		// The kernel inverts the opposite pair when the direct one is missing; so does the shadow.
		{"registry has only the opposite pair", map[string]string{"USD/EUR/SPOT/2026-09-15": "0.8"},
			glSource{basis: basis("1.25", "2026-09-15")}, "found", "found", "true", 2, "2026-09-15"},
		// An aged rate (SPOT allows 3 days) is compared on the date the kernel actually used.
		{"aged rate compared on its own date", map[string]string{"EUR/USD/SPOT/2026-09-13": "1.1"},
			glSource{basis: basis("1.1", "2026-09-13")}, "found_aged", "found", "true", 1, "2026-09-13"},
		{"registry lacks the rate GL used", map[string]string{},
			glSource{basis: basis("1.1", "2026-09-15")}, "found", "missing", "false", 2, "2026-09-15"},
		{"both missing", map[string]string{},
			glSource{err: kernel.NewException(kernel.FamFX, "RATE_MISSING", "x")}, "missing", "missing", "true", 2, "2026-09-15"},
		{"only the registry has it", map[string]string{"EUR/USD/SPOT/2026-09-15": "1.1"},
			glSource{err: kernel.NewException(kernel.FamFX, "RATE_MISSING", "x")}, "missing", "found", "false", 1, "2026-09-15"},
		{"GL stale, registry has the day", map[string]string{"EUR/USD/SPOT/2026-09-15": "1.1"},
			glSource{err: kernel.NewException(kernel.FamFX, "RATE_STALE", "x")}, "stale", "found", "false", 1, "2026-09-15"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := newRegistry(t, c.rates)
			e := newEnv(t, g.URL, time.Second)
			_, _ = resolve(t, e, c.gl, "SPOT_ON_DATE", "EUR", "USD")
			if v := e.comparison(c.glLabel, c.reg, c.agree); v != 1 {
				t.Fatalf("comparison{gl=%s,registry=%s,agree=%s} = %v", c.glLabel, c.reg, c.agree, v)
			}
			qs := g.queries()
			if len(qs) != c.wantCalls {
				t.Fatalf("registry calls %d, want %d", len(qs), c.wantCalls)
			}
			if qs[0].Get("market_date") != c.wantQueryDate || qs[0].Get("rate_type") != "SPOT" {
				t.Errorf("asked for %v", qs[0])
			}
			if logged := e.logs.FilterMessage("fx rate shadow disagreement").Len(); (c.agree == "false") != (logged == 1) {
				t.Errorf("disagreement logged %d times for agree=%s", logged, c.agree)
			}
		})
	}
}

func TestShadow_SendsTenantAndWorkload(t *testing.T) {
	g := newRegistry(t, map[string]string{"EUR/USD/SPOT/2026-09-15": "1.1"})
	e := newEnv(t, g.URL, time.Second)
	_, _ = resolve(t, e, glSource{basis: basis("1.1", "2026-09-15")}, "SPOT_ON_DATE", "EUR", "USD")
	h := g.header
	if h.Get("X-Tenant-Id") != "tenant-1" || h.Get("X-Workload-Id") != "general-ledger-svc" || h.Get("X-Request-Id") == "" {
		t.Fatalf("headers %v", h)
	}
	if h.Get("X-Principal-Id") != "" {
		t.Error("the shadow is the workload's own read; it must not claim a person")
	}
}

func TestShadow_RegistryFailuresAreShadowErrors(t *testing.T) {
	for name, set := range map[string]func(g *registry){
		"5xx":              func(g *registry) { g.status, g.code = 503, "DEPENDENCY_UNAVAILABLE" },
		"refused caller":   func(g *registry) { g.status, g.code = 401, "UNAUTHENTICATED" },
		"misrouted 404":    func(g *registry) { g.status, g.code = 404, "NOT_FOUND" },
		"malformed 200":    func(g *registry) { g.rates["EUR/USD/SPOT/2026-09-15"] = "not-a-number" },
		"zero rate 200":    func(g *registry) { g.rates["EUR/USD/SPOT/2026-09-15"] = "0" },
		"registry is gone": func(g *registry) { g.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			g := newRegistry(t, map[string]string{})
			set(g)
			e := newEnv(t, g.URL, time.Second)
			_, _ = resolve(t, e, glSource{basis: basis("1.1", "2026-09-15")}, "SPOT_ON_DATE", "EUR", "USD")
			if v := e.comparison("found", "error", "shadow_error"); v != 1 {
				t.Fatalf("want one shadow_error, got %v", v)
			}
			if e.logs.FilterMessage("fx rate shadow disagreement").Len() != 0 {
				t.Error("a registry failure is not a disagreement")
			}
		})
	}
}

// FX step 3b: TRANSACTION is the SPOT rate of the transaction date (IAS 21.21), so it is compared with REF-03's SPOT
// rate for that date and labelled mapping="spot_on_date". A different value is a conflict between two GL types that
// share one REF-03 type, and is reported, never merged.
func TestShadow_TransactionComparedAsSpotOnDate(t *testing.T) {
	for _, c := range []struct {
		name, glRate, agree string
	}{{"same value", "1.1", "true"}, {"conflicting value", "1.12", "false"}} {
		t.Run(c.name, func(t *testing.T) {
			g := newRegistry(t, map[string]string{"EUR/USD/SPOT/2026-09-15": "1.1"})
			e := newEnv(t, g.URL, time.Second)
			b := basis(c.glRate, "2026-09-15")
			b.RateType = "TRANSACTION"
			_, _ = resolve(t, e, glSource{basis: b}, "TRANSACTION_ON_DATE", "EUR", "USD")
			qs := g.queries()
			if len(qs) != 1 || qs[0].Get("rate_type") != "SPOT" || qs[0].Get("market_date") != "2026-09-15" {
				t.Fatalf("asked %v", qs)
			}
			if v := e.count("gl_fx_rate_shadow_comparisons_total", map[string]string{"gl": "found", "registry": "found", "agree": c.agree, "mapping": "spot_on_date"}); v != 1 {
				t.Fatalf("comparison{agree=%s,mapping=spot_on_date} = %v", c.agree, v)
			}
			if e.skipped("rate_type_unmapped") != 0 {
				t.Error("TRANSACTION is mapped since 3b")
			}
		})
	}
}

func TestShadow_IdentityMappingLabelled(t *testing.T) {
	g := newRegistry(t, map[string]string{"EUR/USD/CLOSING/2026-09-15": "1.1"})
	e := newEnv(t, g.URL, time.Second)
	b := basis("1.1", "2026-09-15")
	b.RateType = "CLOSING"
	_, _ = resolve(t, e, glSource{basis: b}, "CLOSING_ON_DATE", "EUR", "USD")
	if v := e.count("gl_fx_rate_shadow_comparisons_total", map[string]string{"agree": "true", "mapping": "identity"}); v != 1 {
		t.Fatalf("identity comparison = %v", v)
	}
}

func TestShadow_NonRateKernelErrorsAreSkipped(t *testing.T) {
	g := newRegistry(t, map[string]string{})
	e := newEnv(t, g.URL, time.Second)
	for _, err := range []error{
		kernel.NewException(kernel.FamExt, "RATE_SOURCE_UNAVAILABLE", "db down"),
		errors.New("plain error"),
	} {
		_, _ = resolve(t, e, glSource{err: err}, "SPOT_ON_DATE", "EUR", "USD")
	}
	_, _ = resolve(t, e, glSource{err: kernel.NewException(kernel.FamFX, "POLICY_UNKNOWN", "x")}, "NO_SUCH_POLICY", "EUR", "USD")
	if e.skipped("gl_error") != 3 || len(g.queries()) != 0 {
		t.Fatalf("skipped=%v calls=%d", e.skipped("gl_error"), len(g.queries()))
	}
}

// The caller never waits for the registry; a slow registry is bounded by the shadow timeout.
func TestShadow_SlowRegistryNeverDelaysTheConversion(t *testing.T) {
	g := newRegistry(t, map[string]string{"EUR/USD/SPOT/2026-09-15": "1.1"})
	g.delay = 2 * time.Second
	e := newEnv(t, g.URL, 100*time.Millisecond)
	start := time.Now()
	if _, err := e.shadow.Wrap("tenant-1", glSource{basis: basis("1.1", "2026-09-15")}).Basis(context.Background(), "SPOT_ON_DATE", "EUR", "USD", convDay); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Fatalf("the conversion waited %v for the shadow", d)
	}
	e.shadow.Drain()
	if d := time.Since(start); d > time.Second {
		t.Fatalf("the shadow comparison was not bounded by its timeout: %v", d)
	}
	if e.comparison("found", "error", "shadow_error") != 1 {
		t.Error("a timed-out lookup is a shadow_error")
	}
}

func TestShadow_NilShadowOrSourcePassesThrough(t *testing.T) {
	var s *fxshadow.Shadow
	src := glSource{basis: basis("1.1", "2026-09-15")}
	if got := s.Wrap("t", src); got != kernel.FXSource(src) {
		t.Error("a nil shadow must return the source unchanged")
	}
	e := newEnv(t, "http://127.0.0.1:1", time.Second)
	if got := e.shadow.Wrap("t", nil); got != nil {
		t.Error("no source stays no source")
	}
}

func TestFixed12MatchesTheKernelRounding(t *testing.T) {
	for in, want := range map[string]string{"1.10000": "1.1", "2": "2", "1/3": "0.333333333333", "0.0000000000004": "0"} {
		r, _ := new(big.Rat).SetString(in)
		if got := fxshadow.Fixed12(r); got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
	}
}
