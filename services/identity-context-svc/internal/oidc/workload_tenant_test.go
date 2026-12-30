package oidc_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"zoiko.io/identity-context-svc/internal/auth"
	"zoiko.io/identity-context-svc/internal/domain"
	"zoiko.io/identity-context-svc/internal/oidc"
	idenv "zoiko.io/identity-envelope"
)

// TR-05d4a: tenant-scoped workload envelopes (workload_tenant.go).

// FindWorkloadEnrollment for the in-memory store: a test enrols a workload by giving its subject the
// IdentityProviderSubject "ext:<external_id>" (domain.Principal carries no external_id).
func (m *memStore) FindWorkloadEnrollment(_ context.Context, externalID, tenantID string) (*domain.Principal, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.principals {
		if p.IdentityProviderSubject == "ext:"+externalID && p.TenantID == tenantID {
			cp := *p
			return &cp, nil
		}
	}
	return nil, nil
}

// failingEnrolment is the store with the enrolment lookup down.
type failingEnrolment struct{ *memStore }

func (failingEnrolment) FindWorkloadEnrollment(context.Context, string, string) (*domain.Principal, error) {
	return nil, errors.New("database unavailable")
}

const (
	tsClient = "treasury-svc"
	tsTenant = "tenant-a"
	tsAud    = "general-ledger-svc"
)

func tsCert(t *testing.T, cn string) *x509.Certificate {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	require.NoError(t, err)
	c, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return c
}

func tsClients(t *testing.T) *oidc.Registry {
	t.Helper()
	reg, err := oidc.NewRegistry(
		oidc.Client{ClientID: tsClient, ClientType: oidc.ClientWorkload, TLSClientAuthSubject: tsClient, TenantScoped: true,
			GrantTypes: []string{oidc.GrantClientCredentials}, AllowedAudiences: []string{tsAud, "intercompany-accounting-svc"}},
		oidc.Client{ClientID: "pinned", ClientType: oidc.ClientWorkload, SecretSHA256: sha(secret), TenantID: tsTenant,
			GrantTypes: []string{oidc.GrantClientCredentials}, AllowedAudiences: []string{tsAud}},
		oidc.Client{ClientID: "pinned-human", ClientType: oidc.ClientConfidential, SecretSHA256: sha(secret),
			RedirectURIs: []string{redirect}, GrantTypes: []string{oidc.GrantAuthorizationCode}},
	)
	require.NoError(t, err)
	return reg
}

// tsHarness is the provider with the tenant-scoped client, peers named by their certificate, and the workload enrolled
// in tsTenant as subject "sa-a".
func tsHarness(t *testing.T, opts ...func(*oidc.Options)) *harness {
	t.Helper()
	h := newHarness(t, append([]func(*oidc.Options){func(o *oidc.Options) {
		o.Clients = tsClients(t)
		o.PeerName = func(r *http.Request) string {
			if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
				return ""
			}
			return r.TLS.PeerCertificates[0].Subject.CommonName
		}
	}}, opts...)...)
	h.store.principals["sa-a"] = &domain.Principal{PrincipalID: "sa-a", TenantID: tsTenant, DisplayName: "treasury",
		PrincipalType: domain.PrincipalTypeServiceAccount, Status: domain.PrincipalStatusActive,
		IdentityProviderSubject: "ext:" + oidc.WorkloadExternalIDPrefix + tsClient}
	return h
}

func tsRequest(v url.Values, cert *x509.Certificate) *http.Request {
	req := form(http.MethodPost, "/oauth2/token", v)
	if cert != nil {
		req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}
	}
	return req
}

func tsForm(tenantID, audience string) url.Values {
	v := url.Values{"grant_type": {oidc.GrantClientCredentials}, "audience": {audience}}
	if tenantID != "" {
		v.Set("tenant_id", tenantID)
	}
	return v
}

func oauthCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var b map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &b), w.Body.String())
	s, _ := b["error"].(string)
	return s
}

// A tenant_scoped registration is a certificate-authenticated workload client, pinned to no tenant, with named
// audiences and client credentials alone: anything else is refused when the registry is loaded.
func TestTR05d4a_ATenantScopedClientIsRegisteredNarrowly(t *testing.T) {
	ok := oidc.Client{ClientID: "w", ClientType: oidc.ClientWorkload, TLSClientAuthSubject: "w", TenantScoped: true,
		GrantTypes: []string{oidc.GrantClientCredentials}, AllowedAudiences: []string{tsAud}}
	_, err := oidc.NewRegistry(ok)
	require.NoError(t, err)

	cases := map[string]func(c *oidc.Client){
		"confidential":        func(c *oidc.Client) { c.ClientType = oidc.ClientConfidential },
		"secret":              func(c *oidc.Client) { c.SecretSHA256 = sha(secret) },
		"no certificate":      func(c *oidc.Client) { c.TLSClientAuthSubject = ""; c.SecretSHA256 = sha(secret) },
		"fixed tenant":        func(c *oidc.Client) { c.TenantID = tsTenant },
		"token exchange too":  func(c *oidc.Client) { c.GrantTypes = append(c.GrantTypes, oidc.GrantTokenExchange) },
		"token exchange only": func(c *oidc.Client) { c.GrantTypes = []string{oidc.GrantTokenExchange} },
		"no audiences":        func(c *oidc.Client) { c.AllowedAudiences = nil },
		"any audience":        func(c *oidc.Client) { c.AllowedAudiences = []string{tsAud, "*"} },
		"blank audience":      func(c *oidc.Client) { c.AllowedAudiences = []string{" "} },
		"duplicate grant listed": func(c *oidc.Client) {
			c.GrantTypes = []string{oidc.GrantClientCredentials, oidc.GrantClientCredentials}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			c := ok
			c.GrantTypes = append([]string(nil), ok.GrantTypes...)
			c.AllowedAudiences = append([]string(nil), ok.AllowedAudiences...)
			mutate(&c)
			_, err := oidc.NewRegistry(c)
			require.Error(t, err)
		})
	}
}

// The workload gets an envelope for a tenant that enrolled it: the tenant's own subject, that tenant, the audience
// asked for, bound to the certificate it called with, and a workload session.
func TestTR05d4a_AnEnrolledTenantGetsACertificateBoundEnvelope(t *testing.T) {
	h := tsHarness(t)
	cert := tsCert(t, tsClient)
	w := h.do(tsRequest(tsForm(tsTenant, tsAud), cert))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var b map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &b))
	env, err := auth.VerifyAnyAudience(h.ring, "identity-context-svc", b["access_token"].(string))
	require.NoError(t, err)
	assert.Equal(t, "sa-a", env.Principal.PrincipalID, "the tenant's own subject, not a shared workload id")
	assert.Equal(t, tsTenant, env.TenantID)
	assert.Equal(t, tsTenant, env.Principal.TenantID)
	assert.Equal(t, domain.PrincipalTypeServiceAccount, env.Principal.PrincipalType)
	assert.Equal(t, tsAud, env.AUD)
	assert.Equal(t, tsClient, env.AuthorizedParty)
	require.NotNil(t, env.Cnf)
	assert.Equal(t, idenv.CertThumbprint(cert), env.Cnf.X5TS256, "bound to the calling certificate")
	assert.True(t, strings.HasPrefix(env.SessionTrustPosture.SessionContextID, "wl:"+tsClient+":"))
	assert.LessOrEqual(t, env.EXP-env.IAT, int64(300), "short-lived: the envelope lifetime")
}

func TestTR05d4a_AnEnvelopeIsRefusedOutsideAnEnrolment(t *testing.T) {
	cert := tsCert(t, tsClient)
	cases := []struct {
		name   string
		setup  func(h *harness)
		req    func() *http.Request
		status int
		code   string
	}{
		{name: "tenant that never enrolled it", req: func() *http.Request { return tsRequest(tsForm("tenant-b", tsAud), cert) },
			status: http.StatusBadRequest, code: "unauthorized_client"},
		{name: "no tenant", req: func() *http.Request { return tsRequest(tsForm("", tsAud), cert) },
			status: http.StatusBadRequest, code: "invalid_request"},
		{name: "tenant with a space", req: func() *http.Request { return tsRequest(tsForm("tenant a", tsAud), cert) },
			status: http.StatusBadRequest, code: "invalid_request"},
		{name: "tenant too long", req: func() *http.Request { return tsRequest(tsForm(strings.Repeat("t", 256), tsAud), cert) },
			status: http.StatusBadRequest, code: "invalid_request"},
		{name: "audience it may not reach", req: func() *http.Request { return tsRequest(tsForm(tsTenant, "policy-svc"), cert) },
			status: http.StatusBadRequest, code: "invalid_target"},
		{name: "no certificate", req: func() *http.Request {
			v := tsForm(tsTenant, tsAud)
			v.Set("client_id", tsClient)
			return tsRequest(v, nil)
		}, status: http.StatusUnauthorized, code: "invalid_client"},
		{name: "another service's certificate", req: func() *http.Request {
			v := tsForm(tsTenant, tsAud)
			v.Set("client_id", tsClient)
			return tsRequest(v, tsCert(t, "payments-svc"))
		}, status: http.StatusUnauthorized, code: "invalid_client"},
		{name: "enrolment disabled", setup: func(h *harness) { h.store.principals["sa-a"].Status = domain.PrincipalStatusDisabled },
			req: func() *http.Request { return tsRequest(tsForm(tsTenant, tsAud), cert) }, status: http.StatusBadRequest, code: "unauthorized_client"},
		{name: "enrolled as a person", setup: func(h *harness) { h.store.principals["sa-a"].PrincipalType = domain.PrincipalTypeHuman },
			req: func() *http.Request { return tsRequest(tsForm(tsTenant, tsAud), cert) }, status: http.StatusBadRequest, code: "unauthorized_client"},
		{name: "enrolment pending", setup: func(h *harness) { h.store.principals["sa-a"].Status = domain.PrincipalStatusPendingActivation },
			req: func() *http.Request { return tsRequest(tsForm(tsTenant, tsAud), cert) }, status: http.StatusBadRequest, code: "unauthorized_client"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := tsHarness(t)
			if tc.setup != nil {
				tc.setup(h)
			}
			w := h.do(tc.req())
			require.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Equal(t, tc.code, oauthCode(t, w))
			assert.NotContains(t, w.Body.String(), "access_token")
		})
	}
}

// The enrolment cannot be checked: no envelope, and a retryable answer rather than a refusal.
func TestTR05d4a_AnEnrolmentOutageIsUnavailableNotRefused(t *testing.T) {
	h := tsHarness(t, func(o *oidc.Options) { o.Store = failingEnrolment{o.Store.(*memStore)} })
	w := h.do(tsRequest(tsForm(tsTenant, tsAud), tsCert(t, tsClient)))
	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	assert.Equal(t, "temporarily_unavailable", oauthCode(t, w))
}

// A client pinned to one tenant keeps its tenant: asking for another is refused, asking for its own is the same
// envelope as not asking.
func TestTR05d4a_APinnedWorkloadKeepsItsTenant(t *testing.T) {
	h := tsHarness(t)
	v := tsForm("tenant-b", tsAud)
	v.Set("client_id", "pinned")
	v.Set("client_secret", secret)
	w := h.do(tsRequest(v, nil))
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Equal(t, "invalid_request", oauthCode(t, w))

	v.Set("tenant_id", tsTenant)
	w = h.do(tsRequest(v, nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var b map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &b))
	env, err := auth.VerifyAnyAudience(h.ring, "identity-context-svc", b["access_token"].(string))
	require.NoError(t, err)
	assert.Equal(t, "workload:pinned", env.Principal.PrincipalID)
	assert.Equal(t, tsTenant, env.TenantID)
}

// The session status relying parties check follows the enrolment: disabling the subject ends the envelope before it
// expires, and a re-created enrolment is a different subject that does not revive it.
func TestTR05d4a_AnEnvelopeEndsWithItsEnrolment(t *testing.T) {
	h := tsHarness(t)
	w := h.do(tsRequest(tsForm(tsTenant, tsAud), tsCert(t, tsClient)))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var b map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &b))
	tok := b["access_token"].(string)

	status := func(h *harness) (int, map[string]any) {
		w := h.do(httptest.NewRequest(http.MethodPost, "/v1/context/session/introspect", strings.NewReader(`{"token":"`+tok+`"}`)))
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	code, st := status(h)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, true, st["active"])

	h.store.principals["sa-a"].Status = domain.PrincipalStatusDisabled
	_, st = status(h)
	assert.Equal(t, false, st["active"])
	assert.Equal(t, "WORKLOAD_NOT_ENROLLED", st["reason"])

	delete(h.store.principals, "sa-a")
	h.store.principals["sa-a2"] = &domain.Principal{PrincipalID: "sa-a2", TenantID: tsTenant, PrincipalType: domain.PrincipalTypeServiceAccount,
		Status: domain.PrincipalStatusActive, IdentityProviderSubject: "ext:" + oidc.WorkloadExternalIDPrefix + tsClient}
	_, st = status(h)
	assert.Equal(t, false, st["active"], "a re-created enrolment does not revive an envelope issued to the old subject")

	// A workload session naming a client that is not a workload client is no session at all.
	now := time.Now()
	forged, err := h.ring.Sign(&domain.IdentityContextEnvelope{JTI: "j-0", ISS: "identity-context-svc", AUD: tsAud,
		IAT: now.Unix(), EXP: now.Add(5 * time.Minute).Unix(), TenantID: tsTenant,
		Principal:           domain.PrincipalClaims{PrincipalID: "sa-a2", TenantID: tsTenant},
		SessionTrustPosture: domain.SessionTrustClaims{SessionContextID: "wl:pinned-human:j-0"}}, "JWT")
	require.NoError(t, err)
	tok = forged
	_, st = status(h)
	assert.Equal(t, "WORKLOAD_DISABLED", st["reason"])

	down := tsHarness(t, func(o *oidc.Options) { o.Store = failingEnrolment{o.Store.(*memStore)} })
	tok, err = down.ring.Sign(&domain.IdentityContextEnvelope{JTI: "j-1", ISS: "identity-context-svc", AUD: tsAud,
		IAT: now.Unix(), EXP: now.Add(5 * time.Minute).Unix(), TenantID: tsTenant,
		Principal:           domain.PrincipalClaims{PrincipalID: "sa-a", TenantID: tsTenant, PrincipalType: domain.PrincipalTypeServiceAccount},
		SessionTrustPosture: domain.SessionTrustClaims{SessionContextID: "wl:" + tsClient + ":j-1"}}, "JWT")
	require.NoError(t, err)
	w = down.do(httptest.NewRequest(http.MethodPost, "/v1/context/session/introspect", strings.NewReader(`{"token":"`+tok+`"}`)))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, "an outage is not an answer either way: "+w.Body.String())
}
