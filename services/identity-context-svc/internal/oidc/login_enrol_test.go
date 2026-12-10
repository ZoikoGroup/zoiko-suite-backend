package oidc_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"zoiko.io/identity-context-svc/internal/domain"
	"zoiko.io/identity-context-svc/internal/oidc"
)

// Forced authenticator setup at sign-in (LOGIN_MFA=required, decided 10 Dec
// 2026). A person with no second factor — new, or reset after a lost phone —
// passes the password and is shown only "set up your authenticator". The
// first code from the new app activates the factor and completes the sign-in
// with both factors. No login session exists before that. Before this, the
// same person was refused with "Contact your administrator" and had no way
// back in.

const goodCode = "246810"

// fakeFactors stands in for context.MFAService at the hosted login.
type fakeFactors struct {
	active  map[string]bool   // principal -> holds an active TOTP
	pending map[string]string // factor -> principal
	n       int
}

func newFakeFactors() *fakeFactors {
	return &fakeFactors{active: map[string]bool{}, pending: map[string]string{}}
}

func (f *fakeFactors) HasActiveTOTP(_ context.Context, principalID, _ string) (bool, error) {
	return f.active[principalID], nil
}

func (f *fakeFactors) VerifyLoginTOTP(_ context.Context, p *domain.Principal, code, _ string) error {
	if f.active[p.PrincipalID] && code == goodCode {
		return nil
	}
	return errors.New("invalid code")
}

func (f *fakeFactors) EnrolAtLogin(_ context.Context, p *domain.Principal, _ string) (*domain.TOTPEnrollment, error) {
	if f.active[p.PrincipalID] {
		return nil, errors.New("step-up required")
	}
	f.n++
	id := "factor-" + string(rune('0'+f.n))
	f.pending[id] = p.PrincipalID
	return &domain.TOTPEnrollment{FactorID: id, Secret: "JBSWY3DPEHPK3PXP",
		OTPAuthURI: "otpauth://totp/ZoikoSuite:alice%40corp.test?secret=JBSWY3DPEHPK3PXP&issuer=ZoikoSuite"}, nil
}

func (f *fakeFactors) ActivateAtLogin(_ context.Context, p *domain.Principal, factorID, code, _ string) error {
	if f.pending[factorID] != p.PrincipalID {
		return errors.New("factor not found")
	}
	if code != goodCode {
		return errors.New("invalid code")
	}
	delete(f.pending, factorID)
	f.active[p.PrincipalID] = true
	return nil
}

type enrolLogin struct {
	*harness
	factors *fakeFactors
}

func newEnrolLogin(t *testing.T, mode string) *enrolLogin {
	t.Helper()
	ff := newFakeFactors()
	h := newHarness(t, func(o *oidc.Options) {
		o.MFA = ff
		o.Cfg.AuthPlane.LoginMFA = mode
	})
	return &enrolLogin{harness: h, factors: ff}
}

// password runs authorize + the password step; it returns the page that
// follows, with the pending id, CSRF token and cookie.
func (el *enrolLogin) password(t *testing.T) (*httptest.ResponseRecorder, string, string, *http.Cookie) {
	t.Helper()
	w := el.do(httptest.NewRequest(http.MethodGet, "/oauth2/authorize?"+authorizeQuery("spa", "openid").Encode(), nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	pend, tok := pendingRe.FindStringSubmatch(w.Body.String()), csrfRe.FindStringSubmatch(w.Body.String())
	c := cookie(w, "zoiko_login_csrf")
	page := el.do(form(http.MethodPost, "/oauth2/login", url.Values{"pending": {pend[1]}, "csrf": {tok[1]}, "tenant": {tenant},
		"email": {"alice@corp.test"}, "password": {"correct horse battery"}}, c))
	return page, pend[1], tok[1], c
}

func (el *enrolLogin) enrol(pending, csrf, code string, c *http.Cookie) *httptest.ResponseRecorder {
	return el.do(form(http.MethodPost, "/oauth2/login/enrol", url.Values{"pending": {pending}, "csrf": {csrf}, "code": {code}}, c))
}

func TestHostedLogin_RequiredMFAWithNoFactorSetsOneUpBeforeAnySession(t *testing.T) {
	el := newEnrolLogin(t, "required")
	page, pending, csrf, c := el.password(t)
	require.Equal(t, http.StatusOK, page.Code, page.Body.String())
	body := page.Body.String()
	assert.Contains(t, body, `action="/oauth2/login/enrol"`, "the only step offered is setting up an authenticator")
	assert.NotContains(t, body, `action="/oauth2/login/mfa"`)
	assert.Contains(t, body, `data-secret="JBSWY3DPEHPK3PXP"`, "the secret, for typing into the app")
	assert.Contains(t, body, `data-otpauth-uri="otpauth://totp/`, "the QR address, unmangled")
	assert.NotContains(t, body, "Contact your administrator")
	assert.Empty(t, el.store.sessions, "no login session before the factor works")

	w := el.enrol(pending, csrf, "000000", c)
	require.Equal(t, http.StatusUnauthorized, w.Code, "a page with an error answers 401, as the code step does")
	assert.Contains(t, w.Body.String(), "That code was not accepted")
	assert.Contains(t, w.Body.String(), `action="/oauth2/login/enrol"`, "the step stays until a code works")
	assert.Empty(t, el.store.sessions, "still no session after a wrong code")
	assert.False(t, el.factors.active[principalID])

	w = el.enrol(pending, csrf, goodCode, c)
	require.Equal(t, http.StatusFound, w.Code, w.Body.String())
	loc, err := url.Parse(w.Header().Get("Location"))
	require.NoError(t, err)
	require.NotEmpty(t, loc.Query().Get("code"), "the sign-in completes with the first code")
	assert.True(t, el.factors.active[principalID], "the new factor is active")

	var sess *domain.AuthSession
	for _, s := range el.store.sessions {
		sess = s
	}
	require.NotNil(t, sess)
	assert.Contains(t, sess.AMR, domain.AMROTP, "the session counts both factors")
	assert.Equal(t, domain.AssuranceMFA, sess.AssuranceLevel)
}

func TestHostedLogin_EnrolStepEndsAfterTooManyWrongCodes(t *testing.T) {
	el := newEnrolLogin(t, "required")
	_, pending, csrf, c := el.password(t)
	var w *httptest.ResponseRecorder
	for i := 0; i < 5; i++ {
		w = el.enrol(pending, csrf, "000000", c)
	}
	assert.Contains(t, []int{http.StatusUnauthorized, http.StatusTooManyRequests}, w.Code, w.Body.String())
	assert.Empty(t, el.store.sessions)
	assert.False(t, el.factors.active[principalID])
}

func TestHostedLogin_SomeoneWithAFactorGetsTheCodeStepNotSetup(t *testing.T) {
	el := newEnrolLogin(t, "required")
	el.factors.active[principalID] = true
	page, pending, csrf, c := el.password(t)
	require.Equal(t, http.StatusOK, page.Code, page.Body.String())
	assert.Contains(t, page.Body.String(), `action="/oauth2/login/mfa"`)
	assert.NotContains(t, page.Body.String(), `action="/oauth2/login/enrol"`)

	// The setup step cannot be reached around the code step.
	w := el.enrol(pending, csrf, goodCode, c)
	assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Empty(t, el.store.sessions)
}

func TestHostedLogin_EnrolledModeStillLetsAPasswordOnlyPersonIn(t *testing.T) {
	el := newEnrolLogin(t, "enrolled")
	page, pending, csrf, c := el.password(t)
	require.Equal(t, http.StatusFound, page.Code, "no factor and no requirement: the password completes the sign-in")
	assert.Equal(t, http.StatusBadRequest, el.enrol(pending, csrf, goodCode, c).Code, "no setup step was offered")
}
