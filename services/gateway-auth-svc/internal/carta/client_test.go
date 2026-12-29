package carta

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"zoiko.io/gateway-auth-svc/internal/breaker"
)

func evaluate(c *Client, action, tz string) *Assessment {
	return c.Evaluate(context.Background(), "p-1", "t-1", "e-1", "203.0.113.1", action, tz, "MEDIUM")
}

func allowBody(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write([]byte(`{"decision":"ALLOW","risk_level":"LOW","trust_score":100}`))
}

// A down carta-svc used to cost every request the 2 s timeout (walkthrough,
// 15 Dec 2026: 3.7–4.0 s per allowed request). After the threshold the client
// stops calling it and answers "no assessment" at once.
func TestBreakerStopsCallingAFailingCarta(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	c := New(srv.URL, zap.NewNop()).WithBreaker(3, time.Minute)

	for i := 0; i < 6; i++ {
		if a := evaluate(c, "GET /v1/x", ""); a != nil {
			t.Fatalf("call %d: a failing carta-svc gave an assessment", i+1)
		}
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("carta-svc was called %d times; after 3 failures the breaker must skip it", got)
	}
	if c.Breaker().State() != breaker.Open {
		t.Fatalf("breaker state %s, want open", c.Breaker().State())
	}
	if d := c.RetryAfter(); d < 50*time.Second || d > time.Minute {
		t.Fatalf("RetryAfter %v, want the rest of the 1 min cooldown", d)
	}
}

func TestBreakerProbesAfterCooldownAndClosesOnRecovery(t *testing.T) {
	var healthy atomic.Bool
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		if !healthy.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		allowBody(w)
	}))
	defer srv.Close()
	c := New(srv.URL, zap.NewNop()).WithBreaker(1, 50*time.Millisecond)

	evaluate(c, "GET /v1/x", "")
	evaluate(c, "GET /v1/x", "")
	if hits.Load() != 1 {
		t.Fatalf("open breaker still called carta-svc (%d calls)", hits.Load())
	}
	healthy.Store(true)
	time.Sleep(60 * time.Millisecond)
	a := evaluate(c, "GET /v1/x", "")
	if a == nil || a.Decision != DecisionAllow {
		t.Fatalf("the probe after the cooldown must reach the recovered carta-svc, got %+v", a)
	}
	if c.Breaker().State() != breaker.Closed {
		t.Fatalf("a successful probe must close the breaker, state %s", c.Breaker().State())
	}
}

// A 4xx is carta-svc answering (and refusing this request): no assessment,
// but no reason to stop asking it either.
func TestA4xxDoesNotOpenTheBreaker(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	c := New(srv.URL, zap.NewNop()).WithBreaker(2, time.Minute)
	for i := 0; i < 5; i++ {
		evaluate(c, "GET /v1/x", "")
	}
	if c.Breaker().State() != breaker.Closed {
		t.Fatalf("4xx answers opened the breaker (state %s)", c.Breaker().State())
	}
	if d := c.RetryAfter(); d != defaultRetryAfter {
		t.Fatalf("RetryAfter with a closed breaker = %v, want the default %v", d, defaultRetryAfter)
	}
}

func TestLocalHourUsesTheTenantsZone(t *testing.T) {
	at := time.Date(2026, 12, 15, 23, 30, 0, 0, time.UTC)
	for tz, want := range map[string]int{
		"Europe/London": 23, // GMT in December
		"Asia/Kolkata":  5,  // +05:30: 05:00 the next morning, not off-hours by UTC's 23:00
		"":              23,
		"Not/AZone":     23, // unknown: score in UTC rather than guess
	} {
		if got := localHour(at, tz); got != want {
			t.Errorf("localHour(%q) = %d, want %d", tz, got, want)
		}
	}
}

// The scored action is the forwarded request's method, and the hour is the
// tenant's: both were wrong before 15 Dec 2026 (every write was recorded as
// "GET ..." and off-hours was UTC's).
func TestEvaluateSendsTheForwardedActionAndTenantHour(t *testing.T) {
	var got evaluateRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		allowBody(w)
	}))
	defer srv.Close()
	c := New(srv.URL, zap.NewNop())

	want := localHour(time.Now(), "Asia/Kolkata")
	if a := evaluate(c, "POST /v1/policies", "Asia/Kolkata"); a == nil {
		t.Fatal("no assessment")
	}
	if got.Context.ActionRequested != "POST /v1/policies" {
		t.Errorf("action_requested = %q", got.Context.ActionRequested)
	}
	if got.Context.TimeOfDayHour != want {
		t.Errorf("time_of_day_hour = %d, want the tenant's %d", got.Context.TimeOfDayHour, want)
	}
}

func TestUnconfiguredClientHasNoBreaker(t *testing.T) {
	c := New("", zap.NewNop())
	if c.Breaker() != nil || c.Enabled() {
		t.Fatal("an unconfigured client must not build a breaker")
	}
	if evaluate(c, "GET /v1/x", "") != nil {
		t.Fatal("an unconfigured client gives no assessment")
	}
}
