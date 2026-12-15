package handler_test

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/gateway-auth-svc/internal/carta"
	"zoiko.io/gateway-auth-svc/internal/config"
	"zoiko.io/gateway-auth-svc/internal/handler"
	"zoiko.io/gateway-auth-svc/internal/jwks"
	"zoiko.io/gateway-auth-svc/internal/siem"
	"zoiko.io/gateway-auth-svc/internal/tenantctx"
)

const testKid = "test-key-1"

// newTestEnv spins up a throwaway RSA keypair and a fake JWKS server exposing
// its public half, mirroring the real relationship between gateway-auth-svc
// and identity-context-svc's /.well-known/jwks.json endpoint.
func newTestEnv(t *testing.T) (*handler.Handler, *rsa.PrivateKey, *config.Config) {
	t.Helper()
	return newTestEnvWith(t, "", "")
}

// newTestEnvWithCartaDecision keeps the existing CARTA-focused tests reading as
// they did before tenant-context resolution was added; those tests run with the
// resolver disabled, which is the same posture as an unset TENANT_REGISTRY_URL.
func newTestEnvWithCartaDecision(t *testing.T, decision string) (*handler.Handler, *rsa.PrivateKey, *config.Config) {
	t.Helper()
	return newTestEnvWith(t, decision, "")
}

// newTestEnvWith wires a fake carta-svc that always answers with decision (or
// runs with no carta-svc at all, when decision == ""), so tests can prove the
// block/no-block behavior for each CARTA outcome without a real risk-scoring
// algorithm in the loop. registryURL likewise enables GOV-01 tenant-context
// resolution only when a test supplies a stub registry.
func newTestEnvWith(t *testing.T, decision, registryURL string) (*handler.Handler, *rsa.PrivateKey, *config.Config) {
	t.Helper()

	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	cfg := &config.Config{
		ExpectedIssuer:   "identity-context-svc",
		ExpectedAudience: "zoiko-internal",
		JWKSCacheTTL:     time.Minute,
	}

	jwksSrv := httptest.NewServer(jwksHandler(&privateKey.PublicKey, testKid))
	t.Cleanup(jwksSrv.Close)
	cfg.JWKSURL = jwksSrv.URL

	jwksClient := jwks.NewClient(cfg.JWKSURL, cfg.JWKSCacheTTL)
	log := zap.NewNop()

	if decision != "" {
		cartaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"decision":"` + decision + `","risk_level":"HIGH","trust_score":10,"risk_factors":["test"]}`))
		}))
		t.Cleanup(cartaSrv.Close)
		cfg.CartaServiceURL = cartaSrv.URL
	}
	cartaClient := carta.New(cfg.CartaServiceURL, log)

	// SIEM is left unconfigured in every test: streaming is fire-and-forget
	// and opt-in per tenant, so its absence must never affect these
	// assertions (see siem.Client's doc comment).
	siemClient := siem.New(cfg.SIEMServiceURL, "gateway-auth-svc", log)

	cfg.TenantRegistryURL = registryURL
	cfg.TenantContextTTL = time.Minute
	cfg.TenantContextStaleGrace = time.Minute
	tenantResolver := tenantctx.New(cfg.TenantRegistryURL, cfg.TenantContextTTL, cfg.TenantContextStaleGrace)

	return handler.New(cfg, jwksClient, cartaClient, siemClient, tenantResolver, log), privateKey, cfg
}

func jwksHandler(pub *rsa.PublicKey, kid string) http.HandlerFunc {
	// Reuse identity-context-svc's own JWKS encoder shape by hand — this
	// service has no import path back to that module, so the wire format is
	// re-derived here from the same RFC 7517 fields.
	return func(w http.ResponseWriter, r *http.Request) {
		eBytes := big.NewInt(int64(pub.E)).Bytes()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"keys":[{"kty":"RSA","use":"sig","kid":"` + kid + `","alg":"RS256","n":"` +
			base64.RawURLEncoding.EncodeToString(pub.N.Bytes()) + `","e":"` +
			base64.RawURLEncoding.EncodeToString(eBytes) + `"}]}`))
	}
}

func mintEnvelope(t *testing.T, key *rsa.PrivateKey, kid string, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = kid
	signed, err := tok.SignedString(key)
	require.NoError(t, err)
	return signed
}

func validClaims() jwt.MapClaims {
	now := time.Now()
	return jwt.MapClaims{
		"iss": "identity-context-svc",
		"aud": "zoiko-internal",
		"iat": now.Unix(),
		"exp": now.Add(5 * time.Minute).Unix(),
		"principal": map[string]any{
			"principal_id": "principal-xyz",
		},
		"tenant_id":       "tenant-abc",
		"legal_entity_id": "entity-001",
		"correlation_id":  "corr-001",
	}
}

func TestVerify_ValidToken_Returns200WithIdentityHeaders(t *testing.T) {
	h, key, _ := newTestEnv(t)
	tok := mintEnvelope(t, key, testKid, validClaims())

	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()

	h.Verify(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "principal-xyz", rec.Header().Get("X-Principal-Id"))
	assert.Equal(t, "tenant-abc", rec.Header().Get("X-Tenant-Id"))
	assert.Equal(t, "entity-001", rec.Header().Get("X-Legal-Entity-Id"))
	assert.Equal(t, "corr-001", rec.Header().Get("X-Correlation-Id"))
}

func TestVerify_MissingAuthorizationHeader_Returns401(t *testing.T) {
	h, _, _ := newTestEnv(t)

	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	rec := httptest.NewRecorder()

	h.Verify(rec, req)

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestVerify_NonBearerAuthorizationHeader_Returns401(t *testing.T) {
	h, _, _ := newTestEnv(t)

	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	req.Header.Set("Authorization", "Basic dXNlcjpwYXNz")
	rec := httptest.NewRecorder()

	h.Verify(rec, req)

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestVerify_ExpiredToken_Returns401(t *testing.T) {
	h, key, _ := newTestEnv(t)
	claims := validClaims()
	claims["exp"] = time.Now().Add(-5 * time.Minute).Unix()
	tok := mintEnvelope(t, key, testKid, claims)

	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()

	h.Verify(rec, req)

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestVerify_WrongIssuer_Returns401(t *testing.T) {
	h, key, _ := newTestEnv(t)
	claims := validClaims()
	claims["iss"] = "some-other-issuer"
	tok := mintEnvelope(t, key, testKid, claims)

	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()

	h.Verify(rec, req)

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestVerify_WrongAudience_Returns401(t *testing.T) {
	h, key, _ := newTestEnv(t)
	claims := validClaims()
	claims["aud"] = "some-other-audience"
	tok := mintEnvelope(t, key, testKid, claims)

	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()

	h.Verify(rec, req)

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestVerify_SignedByUntrustedKey_Returns401(t *testing.T) {
	h, _, _ := newTestEnv(t)

	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	tok := mintEnvelope(t, otherKey, testKid, validClaims())

	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()

	h.Verify(rec, req)

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestVerify_UnknownKid_Returns401(t *testing.T) {
	h, key, _ := newTestEnv(t)
	tok := mintEnvelope(t, key, "some-other-kid", validClaims())

	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()

	h.Verify(rec, req)

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

// TestVerify_CartaAllow_Returns200 proves a normal-risk request still passes
// straight through when CARTA is wired in and configured.
func TestVerify_CartaAllow_Returns200(t *testing.T) {
	h, key, _ := newTestEnvWithCartaDecision(t, "ALLOW")
	tok := mintEnvelope(t, key, testKid, validClaims())

	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()

	h.Verify(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "principal-xyz", rec.Header().Get("X-Principal-Id"))
}

// TestVerify_CartaStepUpMFA_Returns403 proves STEP_UP_MFA is now blocked.
// Previously it was allowed through because there was no step-up challenge
// flow downstream, but letting it pass silently defeats the risk engine's
// intent — a request that needs step-up must not proceed as if it were ALLOW.
// AU-23 (decision 21 Oct 2026): STEP_UP_MFA is a 401 step_up_required with
// the RFC 9470 challenge, which the console answers with a TOTP step-up and a
// retry. It used to be a hard 403, when no step-up existed in the estate.
func TestVerify_CartaStepUpMFA_Returns401StepUpRequired(t *testing.T) {
	h, key, _ := newTestEnvWithCartaDecision(t, "STEP_UP_MFA")
	tok := mintEnvelope(t, key, testKid, validClaims())

	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()

	h.Verify(rec, req)

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Equal(t, "STEP_UP_MFA", rec.Header().Get("X-Carta-Decision"))
	assert.Equal(t, "step_up_required", rec.Header().Get("X-Auth-Denial-Reason"))
	assert.Contains(t, rec.Header().Get("WWW-Authenticate"), "insufficient_user_authentication")
	assert.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"))
	assert.NotEmpty(t, rec.Header().Get("X-Gateway-Decision-Id"))
}

// TestVerify_CartaIsolate_Returns403 and TestVerify_CartaDeny_Returns403
// prove the two decisions this platform DOES have an automated response for
// actually block the request, distinctly from a 401 (auth failure) — this is
// a 403 (authenticated, but denied) with the deciding factor surfaced on
// X-Carta-Decision for observability.
func TestVerify_CartaIsolate_Returns403(t *testing.T) {
	h, key, _ := newTestEnvWithCartaDecision(t, "ISOLATE")
	tok := mintEnvelope(t, key, testKid, validClaims())

	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()

	h.Verify(rec, req)

	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "ISOLATE", rec.Header().Get("X-Carta-Decision"))
}

func TestVerify_CartaDeny_Returns403(t *testing.T) {
	h, key, _ := newTestEnvWithCartaDecision(t, "DENY")
	tok := mintEnvelope(t, key, testKid, validClaims())

	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()

	h.Verify(rec, req)

	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "DENY", rec.Header().Get("X-Carta-Decision"))
	// INT-01: a CARTA block is a refusal like any other — RFC 9457 and recorded.
	assert.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"))
	assert.Equal(t, "carta_blocked", rec.Header().Get("X-Auth-Denial-Reason"))
	assert.NotEmpty(t, rec.Header().Get("X-Gateway-Decision-Id"))
}

// A decision the gateway does not recognise must block, not pass. The block
// used to be a list of named decisions, so a value carta-svc added later, or
// a casing drift of an existing one, walked through as if ALLOW. ("" is not
// tested here: newTestEnvWith reads it as "no carta-svc at all".)
func TestVerify_CartaUnrecognisedDecision_Returns403(t *testing.T) {
	for _, decision := range []string{"REVIEW", "step_up_mfa"} {
		h, key, _ := newTestEnvWithCartaDecision(t, decision)
		req := httptest.NewRequest(http.MethodGet, "/verify", nil)
		req.Header.Set("Authorization", "Bearer "+mintEnvelope(t, key, testKid, validClaims()))
		rec := httptest.NewRecorder()

		h.Verify(rec, req)

		assert.Equal(t, http.StatusForbidden, rec.Code, "decision %q", decision)
		assert.Empty(t, rec.Header().Get("X-Principal-Id"), "decision %q must not forward identity", decision)
	}
}

// TestVerify_ResolvedTenantMismatch_Returns403 proves acceptance test O:
// a validly-signed token claiming tenant-abc, presented against a request
// GTRM's per-tenant routing already resolved to a DIFFERENT tenant, must be
// rejected even though the token itself verifies cleanly.
func TestVerify_ResolvedTenantMismatch_Returns403(t *testing.T) {
	h, key, _ := newTestEnv(t)
	tok := mintEnvelope(t, key, testKid, validClaims()) // tenant_id = "tenant-abc"

	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-Zoiko-Resolved-Tenant-Id", "tenant-xyz") // hostname resolved to a DIFFERENT tenant
	rec := httptest.NewRecorder()

	h.Verify(rec, req)

	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "tenant_hostname_mismatch", rec.Header().Get("X-Auth-Denial-Reason"))
	// NOT attributed to CARTA. This refusal used to set X-Carta-Decision,
	// reporting a token-spoofing rejection as a decision the risk engine had
	// made — carta-svc was never consulted on this path, and anyone reading
	// that header went looking through its logs for a decision that does not
	// exist there.
	assert.Empty(t, rec.Header().Get("X-Carta-Decision"))
}

// TestVerify_ResolvedTenantMatches_Returns200 proves the matching case is
// NOT a false positive — the same tenant on both sides passes normally.
func TestVerify_ResolvedTenantMatches_Returns200(t *testing.T) {
	h, key, _ := newTestEnv(t)
	tok := mintEnvelope(t, key, testKid, validClaims()) // tenant_id = "tenant-abc"

	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-Zoiko-Resolved-Tenant-Id", "tenant-abc") // same tenant
	rec := httptest.NewRecorder()

	h.Verify(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
}

// TestVerify_NoResolvedTenantHeader_Returns200 proves this is an honest,
// additive check — a route GTRM hasn't onboarded yet (no header at all)
// must behave exactly as before this defense existed, not fail closed on
// an absent signal it was never given.
func TestVerify_NoResolvedTenantHeader_Returns200(t *testing.T) {
	h, key, _ := newTestEnv(t)
	tok := mintEnvelope(t, key, testKid, validClaims())

	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()

	h.Verify(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestVerify_MissingPrincipalID_Returns401(t *testing.T) {
	h, key, _ := newTestEnv(t)
	claims := validClaims()
	claims["principal"] = map[string]any{"principal_id": ""}
	tok := mintEnvelope(t, key, testKid, claims)

	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()

	h.Verify(rec, req)

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

// TestVerify_ExchangesForRouteAudience proves GW-5 / IAM-1 / AU-12:
// when the target route has a configured audience, the gateway exchanges the
// incoming zoiko-internal envelope for the route's audience and forwards the
// exchanged token in X-Identity-Envelope.
func TestVerify_ExchangesForRouteAudience(t *testing.T) {
	// Use a fake token exchange endpoint that returns a token for the target audience.
	exchangeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"access_token":"exchanged-token-for-authorization-svc","expires_in":300}`))
	}))
	t.Cleanup(exchangeSrv.Close)

	cfg := &config.Config{
		ExpectedIssuer:                "identity-context-svc",
		ExpectedAudience:              "zoiko-internal",
		JWKSCacheTTL:                  time.Minute,
		IdentityTokenExchangeURL:      exchangeSrv.URL,
		IdentityTokenExchangeClientID: "gateway-auth-svc",
		IdentityTokenExchangeClientSecret: "test-secret",
		GatewayAudienceRoutes: map[string]string{
			"/authorization-svc": "authorization-svc",
		},
	}

	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	jwksSrv := httptest.NewServer(jwksHandler(&privateKey.PublicKey, testKid))
	t.Cleanup(jwksSrv.Close)
	cfg.JWKSURL = jwksSrv.URL

	jwksClient := jwks.NewClient(cfg.JWKSURL, cfg.JWKSCacheTTL)
	log := zap.NewNop()

	siemClient := siem.New("", "gateway-auth-svc", log)
	tenantResolver := tenantctx.New("", time.Minute, time.Minute)

	h := handler.New(cfg, jwksClient, nil, siemClient, tenantResolver, log)

	tok := mintEnvelope(t, privateKey, testKid, validClaims())

	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-Forwarded-Uri", "/authorization-svc/v1/authorize")
	rec := httptest.NewRecorder()

	h.Verify(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	// The exchanged token should be in X-Identity-Envelope
	assert.Equal(t, "exchanged-token-for-authorization-svc", rec.Header().Get("X-Identity-Envelope"))
	// The target audience should be in X-Token-Audience
	assert.Equal(t, "authorization-svc", rec.Header().Get("X-Token-Audience"))
	// The original identity headers should still be set
	assert.Equal(t, "principal-xyz", rec.Header().Get("X-Principal-Id"))
	assert.Equal(t, "tenant-abc", rec.Header().Get("X-Tenant-Id"))
}

// TestVerify_UnknownRouteFailsClosed proves that an unknown protected route
// (a route that is in the audience map but has no audience configured, or a
// route that requires exchange but the exchanger is not configured) fails
// closed with 503.
func TestVerify_UnknownRouteFailsClosed(t *testing.T) {
	// Configure audience routes but no exchanger
	cfg := &config.Config{
		ExpectedIssuer:   "identity-context-svc",
		ExpectedAudience: "zoiko-internal",
		JWKSCacheTTL:     time.Minute,
		GatewayAudienceRoutes: map[string]string{
			"/authorization-svc": "authorization-svc",
		},
		// No IdentityTokenExchangeURL = no exchanger
	}

	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	jwksSrv := httptest.NewServer(jwksHandler(&privateKey.PublicKey, testKid))
	t.Cleanup(jwksSrv.Close)
	cfg.JWKSURL = jwksSrv.URL

	jwksClient := jwks.NewClient(cfg.JWKSURL, cfg.JWKSCacheTTL)
	log := zap.NewNop()

	siemClient := siem.New("", "gateway-auth-svc", log)
	tenantResolver := tenantctx.New("", time.Minute, time.Minute)

	h := handler.New(cfg, jwksClient, nil, siemClient, tenantResolver, log)

	tok := mintEnvelope(t, privateKey, testKid, validClaims())

	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-Forwarded-Uri", "/authorization-svc/v1/authorize")
	rec := httptest.NewRecorder()

	h.Verify(rec, req)

	// Should fail closed with 503 because exchange is required but not configured
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "token_exchange_unavailable", rec.Header().Get("X-Auth-Denial-Reason"), "an exchange failure is not load shedding")
}

// TestVerify_ExchangeFailureIs503NotPassThrough proves that when the token
// exchange fails (e.g., identity-context-svc is down), the gateway returns 503
// and does NOT pass through the original token.
func TestVerify_ExchangeFailureIs503NotPassThrough(t *testing.T) {
	// Use a fake token exchange endpoint that returns an error
	exchangeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"server_error","error_description":"exchange unavailable"}`))
	}))
	t.Cleanup(exchangeSrv.Close)

	cfg := &config.Config{
		ExpectedIssuer:                "identity-context-svc",
		ExpectedAudience:              "zoiko-internal",
		JWKSCacheTTL:                  time.Minute,
		IdentityTokenExchangeURL:      exchangeSrv.URL,
		IdentityTokenExchangeClientID: "gateway-auth-svc",
		IdentityTokenExchangeClientSecret: "test-secret",
		GatewayAudienceRoutes: map[string]string{
			"/authorization-svc": "authorization-svc",
		},
	}

	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	jwksSrv := httptest.NewServer(jwksHandler(&privateKey.PublicKey, testKid))
	t.Cleanup(jwksSrv.Close)
	cfg.JWKSURL = jwksSrv.URL

	jwksClient := jwks.NewClient(cfg.JWKSURL, cfg.JWKSCacheTTL)
	log := zap.NewNop()

	siemClient := siem.New("", "gateway-auth-svc", log)
	tenantResolver := tenantctx.New("", time.Minute, time.Minute)

	h := handler.New(cfg, jwksClient, nil, siemClient, tenantResolver, log)

	tok := mintEnvelope(t, privateKey, testKid, validClaims())

	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-Forwarded-Uri", "/authorization-svc/v1/authorize")
	rec := httptest.NewRecorder()

	h.Verify(rec, req)

	// Should fail closed with 503
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "token_exchange_unavailable", rec.Header().Get("X-Auth-Denial-Reason"), "an exchange failure is not load shedding")
	// The exchanged token should NOT be set
	assert.Empty(t, rec.Header().Get("X-Identity-Envelope"))
	// The target audience should NOT be set
	assert.Empty(t, rec.Header().Get("X-Token-Audience"))
}
