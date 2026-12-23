package workload

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	idenv "zoiko.io/identity-envelope"
)

// TR-05d4b: the workload port's identity gate and scope, over real mutual TLS.

const (
	tService = "general-ledger-svc"
	tIssuer  = "identity-context-svc"
	tTenant  = "11111111-1111-1111-1111-111111111111"
)

type pki struct {
	caKey  *ecdsa.PrivateKey
	ca     *x509.Certificate
	pool   *x509.CertPool
	server tls.Certificate
}

func newPKI(t *testing.T) *pki {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test-ca"}, IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	p := &pki{caKey: k, ca: ca, pool: x509.NewCertPool()}
	p.pool.AddCert(ca)
	p.server = p.issue(t, "127.0.0.1", x509.ExtKeyUsageServerAuth)
	return p
}

func (p *pki) issue(t *testing.T, cn string, usage x509.ExtKeyUsage) tls.Certificate {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		ExtKeyUsage: []x509.ExtKeyUsage{usage}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.ca, &k.PublicKey, p.caKey)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k, Leaf: leaf}
}

type rig struct {
	t      *testing.T
	pki    *pki
	signer *rsa.PrivateKey
	srv    *httptest.Server
	seen   chan seenRequest
}

type seenRequest struct {
	caller            Caller
	principal, tenant string
}

var testRoutes = map[string][]Route{"treasury-svc": {R(http.MethodGet, `/v1/journals/[^/]+`), R(http.MethodPost, `/v1/postings/events`)}}

func newRig(t *testing.T, status idenv.StatusSource) *rig {
	t.Helper()
	signer, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	p := newPKI(t)
	g, err := newGate(tService, idenv.StaticKeys{"k1": signer.Public()}, tIssuer, status, time.Second, nil)
	require.NoError(t, err)
	rg := &rig{t: t, pki: p, signer: signer, seen: make(chan seenRequest, 1)}
	router := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _ := FromContext(r.Context())
		rg.seen <- seenRequest{caller: c, principal: r.Header.Get("X-Principal-Id"), tenant: r.Header.Get("X-Tenant-Id")}
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewUnstartedServer(Handler(g, testRoutes, router, nil))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{p.server}, ClientCAs: p.pool, ClientAuth: tls.RequireAndVerifyClientCert,
		MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	rg.srv = srv
	return rg
}

type envelope struct {
	principalType, azp, tenant, aud, principal string
	boundTo                                    *x509.Certificate
	expires                                    time.Duration
}

func (rg *rig) good(cert tls.Certificate) envelope {
	return envelope{principalType: "SERVICE_ACCOUNT", azp: "treasury-svc", tenant: tTenant, aud: tService,
		principal: "sa-1", boundTo: cert.Leaf, expires: 5 * time.Minute}
}

func (rg *rig) sign(e envelope) string {
	rg.t.Helper()
	c := idenv.Claims{TenantID: e.tenant, AuthorizedParty: e.azp}
	c.Principal.PrincipalID, c.Principal.TenantID, c.Principal.PrincipalType = e.principal, e.tenant, e.principalType
	c.SessionTrustPosture.SessionContextID = "wl:" + e.azp + ":j1"
	now := time.Now()
	c.RegisteredClaims = jwt.RegisteredClaims{Issuer: tIssuer, Audience: jwt.ClaimStrings{e.aud}, ID: "j1",
		IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(e.expires))}
	if e.boundTo != nil {
		c.Cnf = &idenv.Confirmation{X5TS256: idenv.CertThumbprint(e.boundTo)}
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, &c)
	tok.Header["kid"] = "k1"
	s, err := tok.SignedString(rg.signer)
	require.NoError(rg.t, err)
	return s
}

func (rg *rig) call(cert tls.Certificate, method, path, token string, headers ...string) (int, string) {
	rg.t.Helper()
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs: rg.pki.pool, Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}}}
	req, err := http.NewRequestWithContext(context.Background(), method, rg.srv.URL+path, nil)
	require.NoError(rg.t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := client.Do(req)
	require.NoError(rg.t, err)
	defer func() { _ = resp.Body.Close() }()
	var body map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&body)
	code, _ := body["code"].(string)
	if code == "" {
		code, _ = body["error"].(string)
	}
	return resp.StatusCode, code
}

func active(context.Context, string, *idenv.Claims) (idenv.SessionStatus, error) {
	return idenv.SessionStatus{Active: true}, nil
}

// A workload's own tenant envelope, bound to the certificate it calls with, reaches a route registered for it; the
// handler sees the workload as the caller and the envelope's principal and tenant as the only identity headers.
func TestTR05d4b_AWorkloadReachesItsRoutesAsItself(t *testing.T) {
	rg := newRig(t, idenv.StatusFunc(active))
	cert := rg.pki.issue(t, "treasury-svc", x509.ExtKeyUsageClientAuth)
	status, code := rg.call(cert, http.MethodGet, "/v1/journals/j-1", rg.sign(rg.good(cert)), "X-Principal-Id", "someone-else")
	require.Equal(t, http.StatusForbidden, status, "a principal header contradicting the envelope is refused: %s", code)

	status, code = rg.call(cert, http.MethodGet, "/v1/journals/j-1", rg.sign(rg.good(cert)))
	require.Equal(t, http.StatusNoContent, status, code)
	seen := <-rg.seen
	assert.Equal(t, Caller{Workload: "treasury-svc", PrincipalID: "sa-1", TenantID: tTenant}, seen.caller)
	assert.Equal(t, "sa-1", seen.principal)
	assert.Equal(t, tTenant, seen.tenant)
}

func TestTR05d4b_EverythingElseIsRefused(t *testing.T) {
	rg := newRig(t, idenv.StatusFunc(active))
	cert := rg.pki.issue(t, "treasury-svc", x509.ExtKeyUsageClientAuth)
	other := rg.pki.issue(t, "payments-svc", x509.ExtKeyUsageClientAuth)
	with := func(f func(e *envelope)) string {
		e := rg.good(cert)
		f(&e)
		return rg.sign(e)
	}
	cases := []struct {
		name         string
		cert         tls.Certificate
		method, path string
		token        string
		headers      []string
		status       int
		code         string
	}{
		{"a route not registered (manual journal)", cert, http.MethodPost, "/v1/journals", rg.sign(rg.good(cert)), nil, http.StatusForbidden, "workload_scope"},
		{"a registered pattern with a longer path", cert, http.MethodGet, "/v1/journals/j-1/lines", rg.sign(rg.good(cert)), nil, http.StatusForbidden, "workload_scope"},
		{"a registered path with another method", cert, http.MethodDelete, "/v1/journals/j-1", rg.sign(rg.good(cert)), nil, http.StatusForbidden, "workload_scope"},
		{"no envelope", cert, http.MethodGet, "/v1/journals/j-1", "", nil, http.StatusUnauthorized, "identity_assertion_required"},
		{"a person's envelope", cert, http.MethodGet, "/v1/journals/j-1", with(func(e *envelope) { e.principalType = "HUMAN" }), nil, http.StatusForbidden, "workload_identity_required"},
		{"issued to another workload", cert, http.MethodGet, "/v1/journals/j-1", with(func(e *envelope) { e.azp = "payments-svc" }), nil, http.StatusForbidden, "workload_identity_mismatch"},
		{"a platform envelope", cert, http.MethodGet, "/v1/journals/j-1", with(func(e *envelope) { e.tenant = "platform" }), nil, http.StatusForbidden, "workload_tenant_required"},
		{"no principal (the verifier's own rule)", cert, http.MethodGet, "/v1/journals/j-1", with(func(e *envelope) { e.principal = "" }), nil, http.StatusUnauthorized, "identity_assertion_invalid"},
		{"not bound to a certificate", cert, http.MethodGet, "/v1/journals/j-1", with(func(e *envelope) { e.boundTo = nil }), nil, http.StatusForbidden, "workload_binding_required"},
		{"bound to another certificate", cert, http.MethodGet, "/v1/journals/j-1", with(func(e *envelope) { e.boundTo = other.Leaf }), nil, http.StatusUnauthorized, "invalid_dpop_proof"},
		{"for another service", cert, http.MethodGet, "/v1/journals/j-1", with(func(e *envelope) { e.aud = "intercompany-accounting-svc" }), nil, http.StatusUnauthorized, "identity_audience_mismatch"},
		{"for the legacy shared audience", cert, http.MethodGet, "/v1/journals/j-1", with(func(e *envelope) { e.aud = "zoiko-internal" }), nil, http.StatusUnauthorized, "identity_audience_mismatch"},
		{"expired", cert, http.MethodGet, "/v1/journals/j-1", with(func(e *envelope) { e.expires = -time.Minute }), nil, http.StatusUnauthorized, "identity_assertion_invalid"},
		{"naming another tenant", cert, http.MethodGet, "/v1/journals/j-1", rg.sign(rg.good(cert)), []string{"X-Tenant-Id", "22222222-2222-2222-2222-222222222222"}, http.StatusForbidden, "tenant_scope_mismatch"},
		{"a workload with no routes", other, http.MethodGet, "/v1/journals/j-1", with(func(e *envelope) { e.azp = "payments-svc"; e.boundTo = other.Leaf }), nil, http.StatusForbidden, "workload_scope"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, code := rg.call(tc.cert, tc.method, tc.path, tc.token, tc.headers...)
			assert.Equal(t, tc.status, status)
			assert.Equal(t, tc.code, code)
			select {
			case s := <-rg.seen:
				t.Fatalf("the router was reached: %+v", s)
			default:
			}
		})
	}
}

// A certificate from another authority never completes the handshake.
func TestTR05d4b_ACertificateFromAnotherAuthorityIsRefused(t *testing.T) {
	rg := newRig(t, idenv.StatusFunc(active))
	rogue := newPKI(t).issue(t, "treasury-svc", x509.ExtKeyUsageClientAuth)
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs: rg.pki.pool, Certificates: []tls.Certificate{rogue}, MinVersion: tls.VersionTLS12}}}
	resp, err := client.Get(rg.srv.URL + "/v1/journals/j-1")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("expected the handshake to fail, got %d", resp.StatusCode)
	}
}

// The enrolment ended (session inactive) or its status cannot be read: refused, never admitted.
func TestTR05d4b_AnEndedOrUncheckableSessionIsRefused(t *testing.T) {
	ended := newRig(t, idenv.StatusFunc(func(context.Context, string, *idenv.Claims) (idenv.SessionStatus, error) {
		return idenv.SessionStatus{Active: false, Reason: "WORKLOAD_NOT_ENROLLED"}, nil
	}))
	cert := ended.pki.issue(t, "treasury-svc", x509.ExtKeyUsageClientAuth)
	status, code := ended.call(cert, http.MethodGet, "/v1/journals/j-1", ended.sign(ended.good(cert)))
	assert.Equal(t, http.StatusUnauthorized, status)
	assert.Equal(t, "session_revoked", code)

	down := newRig(t, idenv.StatusFunc(func(context.Context, string, *idenv.Claims) (idenv.SessionStatus, error) {
		return idenv.SessionStatus{}, errors.New("identity-context unreachable")
	}))
	cert = down.pki.issue(t, "treasury-svc", x509.ExtKeyUsageClientAuth)
	status, code = down.call(cert, http.MethodGet, "/v1/journals/j-1", down.sign(down.good(cert)))
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Equal(t, "identity_status_unavailable", code)
}

// Scope alone, without the gate before it, admits nothing.
func TestTR05d4b_ScopeWithoutAVerifiedEnvelopeAdmitsNothing(t *testing.T) {
	reached := false
	h := Scope(testRoutes, nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	// Claims that would pass every other rule, carried by something other than a verified envelope.
	full := &idenv.Claims{TenantID: "t1", AuthorizedParty: "treasury-svc", Cnf: &idenv.Confirmation{X5TS256: "x"}}
	full.Principal.PrincipalID, full.Principal.TenantID, full.Principal.PrincipalType = "sa-1", "t1", principalTypeServiceAccount
	for _, id := range []*idenv.Identity{nil, {Basis: idenv.BasisPeer, Workload: "treasury-svc"}, {Basis: idenv.BasisAsserted},
		{Basis: idenv.BasisPeer, Workload: "treasury-svc", Claims: full}, {Basis: idenv.BasisAsserted, Workload: "treasury-svc", Claims: full}} {
		r := httptest.NewRequest(http.MethodGet, "/v1/journals/j-1", nil)
		if id != nil {
			r = r.WithContext(idenv.WithIdentity(r.Context(), id))
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	}
	assert.False(t, reached)
	_, ok := FromContext(context.Background())
	assert.False(t, ok, "no caller on a request that did not come through the port")
}

func TestTR05d4b_SettingsComeFromTheIdentityEnvironment(t *testing.T) {
	t.Setenv("IDENTITY_JWKS_URL", "https://ic/jwks")
	t.Setenv("IDENTITY_ISSUER", "iss")
	t.Setenv("IDENTITY_INTROSPECT_URL", "https://ic/introspect")
	t.Setenv("IDENTITY_REVOCATION_TTL_SECONDS", "61")
	s := SettingsFromEnv()
	assert.Equal(t, Settings{JWKSURL: "https://ic/jwks", Issuer: "iss", IntrospectURL: "https://ic/introspect", RevocationTTL: 5 * time.Second}, s,
		"a revocation cache above the 60 s ceiling falls back to the default")
	t.Setenv("IDENTITY_REVOCATION_TTL_SECONDS", "2")
	assert.Equal(t, 2*time.Second, SettingsFromEnv().RevocationTTL)
	_, err := NewGate(tService, s, nil, nil)
	require.NoError(t, err)
	var _ crypto.PublicKey
	assert.True(t, strings.HasPrefix(R(http.MethodGet, `/a`).Path.String(), "^"))
}
