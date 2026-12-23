package oidc_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"zoiko.io/identity-context-svc/internal/domain"
	"zoiko.io/identity-context-svc/internal/oidc"
)

// Wrong-password warnings before the lock (decided 11 Dec 2026). With the
// default 5 tries: the 1st and 2nd wrong passwords say only "try again", the
// 3rd warns that 2 tries are left, the 4th that 1 is left, and the 5th (and
// any try after it, even with the right password) says the account is locked
// and to contact the administrator. The console's own sign-in form reads the
// count from data attributes on the error; they appear only with a warning
// or a lock, so the first tries look the same for a real account and an
// unknown email.

type refusingPasswords struct{ err error }

func (r refusingPasswords) VerifyPassword(context.Context, string, string, string, string) (*domain.Principal, error) {
	return nil, r.err
}

func TestHostedLoginWarnsBeforeTheLock(t *testing.T) {
	const plain = "Wrong email or password. Try again."
	cases := []struct {
		name    string
		err     error
		want    string
		attr    string
		noAttrs bool
	}{
		{name: "unknown email", err: errBadCredentials, want: plain, noAttrs: true},
		{name: "1st wrong password", err: &domain.PasswordRefusal{AttemptsLeft: 4, Cause: errBadCredentials}, want: plain, noAttrs: true},
		{name: "2nd wrong password", err: &domain.PasswordRefusal{AttemptsLeft: 3, Cause: errBadCredentials}, want: plain, noAttrs: true},
		{name: "3rd wrong password", err: &domain.PasswordRefusal{AttemptsLeft: 2, Cause: errBadCredentials},
			want: "Wrong email or password. Try again. You have 2 tries left before your account is locked.", attr: `data-attempts-left="2"`},
		{name: "4th wrong password", err: &domain.PasswordRefusal{AttemptsLeft: 1, Cause: errBadCredentials},
			want: "Wrong email or password. You have 1 try left before your account is locked.", attr: `data-attempts-left="1"`},
		{name: "locked", err: &domain.PasswordRefusal{Locked: true, Cause: errBadCredentials},
			want: "Your account is locked after too many wrong passwords. Contact your administrator.", attr: `data-account-locked="true"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, func(o *oidc.Options) { o.Passwords = refusingPasswords{tc.err} })
			w := h.do(httptest.NewRequest(http.MethodGet, "/oauth2/authorize?"+authorizeQuery("spa", "openid").Encode(), nil))
			pend, csrf := pendingRe.FindStringSubmatch(w.Body.String()), csrfRe.FindStringSubmatch(w.Body.String())
			require.Len(t, pend, 2)
			w = h.do(form(http.MethodPost, "/oauth2/login", url.Values{"pending": {pend[1]}, "csrf": {csrf[1]},
				"tenant": {tenant}, "email": {"alice@corp.test"}, "password": {"wrong"}}, cookie(w, "zoiko_login_csrf")))

			assert.Equal(t, http.StatusUnauthorized, w.Code)
			body := w.Body.String()
			assert.Contains(t, body, tc.want)
			if tc.attr != "" {
				assert.Contains(t, body, tc.attr)
			}
			if tc.noAttrs {
				assert.NotContains(t, body, "data-attempts-left")
				assert.NotContains(t, body, "data-account-locked")
			}
		})
	}
}
