package handler_test

// Fixes from the gateway walkthrough (15 Dec 2026), checked at the /verify
// level: what carta-svc is told, when it is asked, and what a refused caller
// is told about retrying.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/gateway-auth-svc/internal/carta"
	"zoiko.io/gateway-auth-svc/internal/handler"
	"zoiko.io/gateway-auth-svc/internal/jwks"
	"zoiko.io/gateway-auth-svc/internal/siem"
	"zoiko.io/gateway-auth-svc/internal/tenantctx"
)

const kolkataTenant = `{"tenant_id":"tenant-abc","status":"ACTIVE","lifecycle_state":"ACTIVE",
	"primary_timezone":"Asia/Kolkata","default_currency_code":"INR",
	"default_data_residency_policy_id":"res-eu"}`

type cartaCapture struct {
	hits atomic.Int32
	body atomic.Value // map[string]any of the last request's "context"
}

func (c *cartaCapture) start(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.hits.Add(1)
		var req struct {
			Context map[string]any `json:"context"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		c.body.Store(req.Context)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"decision":"ALLOW","risk_level":"LOW","trust_score":100}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func handlerWithCarta(t *testing.T, cartaURL string, reg *stubRegistry) (*handler.Handler, string) {
	t.Helper()
	regURL := ""
	if reg != nil {
		regURL = reg.start(t)
	}
	_, key, cfg := newTestEnvWith(t, "", regURL)
	log := zap.NewNop()
	h := handler.New(cfg, jwks.NewClient(cfg.JWKSURL, cfg.JWKSCacheTTL), carta.New(cartaURL, log),
		siem.New("", "gateway-auth-svc", log),
		tenantctx.New(cfg.TenantRegistryURL, cfg.TenantContextTTL, cfg.TenantContextStaleGrace), log)
	return h, mintEnvelope(t, key, testKid, validClaims())
}

// carta-svc is told the FORWARDED method (the outer call is a GET, as the
// console's diagnostic sends it) and the hour in the tenant's own timezone.
func TestVerify_CartaScoresTheForwardedMethodInTheTenantsTimezone(t *testing.T) {
	capture := &cartaCapture{}
	h, tok := handlerWithCarta(t, capture.start(t), &stubRegistry{tenantBody: kolkataTenant, entityBody: ownEntity})

	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-Forwarded-Method", http.MethodPost)
	req.Header.Set("X-Forwarded-Uri", "/v1/policies")
	rec := httptest.NewRecorder()
	h.Verify(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	got, _ := capture.body.Load().(map[string]any)
	require.NotNil(t, got, "carta-svc was not asked")
	assert.Equal(t, "POST /v1/policies", got["action_requested"])
	loc, err := time.LoadLocation("Asia/Kolkata")
	require.NoError(t, err)
	assert.EqualValues(t, time.Now().In(loc).Hour(), got["time_of_day_hour"], "off-hours must be the tenant's, not UTC's")
}

// Tenant context is resolved before the risk assessment, so a tenant the
// registry refuses does not spend a carta-svc call.
func TestVerify_RefusedTenantIsNotScored(t *testing.T) {
	capture := &cartaCapture{}
	h, tok := handlerWithCarta(t, capture.start(t), &stubRegistry{tenantBody: suspendedTenant, entityBody: ownEntity})

	rec := verify(h, tok, http.MethodGet)

	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "tenant_context_denied", rec.Header().Get("X-Auth-Denial-Reason"))
	assert.Zero(t, capture.hits.Load(), "a refused tenant must not reach carta-svc")
}

// A write refused because carta-svc is down says when to retry, and once the
// breaker opens it is refused at once with the rest of the cooldown.
func TestVerify_CartaUnavailableSaysWhenToRetry(t *testing.T) {
	h, tok := handlerWithCarta(t, "http://127.0.0.1:1", nil)

	for i := 1; i <= 3; i++ {
		rec := verify(h, tok, http.MethodPost)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		require.Equal(t, "carta_unavailable", rec.Header().Get("X-Auth-Denial-Reason"))
		want := "5" // a failure, breaker still closed: the short default
		if i == 3 {
			want = "30" // the third failure opens it: wait out the cooldown
		}
		assert.Equal(t, want, rec.Header().Get("Retry-After"), "write %d: a retryable refusal must say when", i)
	}

	start := time.Now()
	rec := verify(h, tok, http.MethodPost)
	elapsed := time.Since(start)
	require.Equal(t, "carta_unavailable", rec.Header().Get("X-Auth-Denial-Reason"))
	retry, err := strconv.Atoi(rec.Header().Get("Retry-After"))
	require.NoError(t, err)
	assert.True(t, retry >= 25 && retry <= 30, "open breaker: Retry-After %d, want the rest of the 30 s cooldown", retry)
	assert.Less(t, elapsed, 500*time.Millisecond, "an open breaker must answer without calling carta-svc")

	read := verify(h, tok, http.MethodGet)
	assert.Equal(t, http.StatusOK, read.Code, "reads still proceed unscored while carta-svc is skipped")
}

// The failed-authentication throttle is keyed on the client address without
// its port: keyed on clientIP, the RemoteAddr fallback carried the ephemeral
// port and every new connection got a fresh bucket. Retry-After is at least 1.
func TestVerify_AuthFailureThrottleIgnoresTheSourcePort(t *testing.T) {
	_, _, cfg := newTestEnvWith(t, "", "")
	cfg.RateAuthFailurePerSecond, cfg.RateAuthFailureBurst = 0.01, 2
	log := zap.NewNop()
	h := handler.New(cfg, jwks.NewClient(cfg.JWKSURL, cfg.JWKSCacheTTL), carta.New("", log),
		siem.New("", "gateway-auth-svc", log), tenantctx.New("", time.Minute, time.Minute), log)

	codes := make([]int, 0, 3)
	var last *httptest.ResponseRecorder
	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodGet, "/verify", nil)
		req.RemoteAddr = "198.51.100.7:" + strconv.Itoa(40000+i) // a new connection each time
		req.Header.Set("Authorization", "Bearer not.a.token")
		last = httptest.NewRecorder()
		h.Verify(last, req)
		codes = append(codes, last.Code)
	}
	assert.Equal(t, []int{http.StatusUnauthorized, http.StatusUnauthorized, http.StatusTooManyRequests}, codes)
	assert.Equal(t, "rate_limited", last.Header().Get("X-Auth-Denial-Reason"))
	retry, err := strconv.Atoi(last.Header().Get("Retry-After"))
	require.NoError(t, err)
	assert.GreaterOrEqual(t, retry, 1)
}
