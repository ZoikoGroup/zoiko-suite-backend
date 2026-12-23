package auth_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"zoiko.io/identity-context-svc/internal/auth"
	"zoiko.io/identity-context-svc/internal/keys"
)

// 14 Dec 2026: a valid envelope for one person plus X-Principal-Id naming another was accepted, and the
// handlers (which read the header) acted for the named person: Arjun's envelope read admin's session and the
// people list as admin. authorization-svc's gate already refuses that contradiction; identity now does too.
func TestHeadersMustAgreeWithAPresentedEnvelope(t *testing.T) {
	ring, _ := keys.NewKeyring(rsaSigner(t, "k1"))
	tok, err := auth.NewJWTSigner(ring).Sign(envelope("zoiko-internal")) // principal p1, tenant t1
	require.NoError(t, err)
	mw := auth.BindHeadersToEnvelope(auth.NewEnvelopeVerifier(ring, "identity-context-svc", "zoiko-internal"))
	reached := false
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached = true }))

	call := func(principal, tenant, bearer string) int {
		reached = false
		req := httptest.NewRequest(http.MethodGet, "/v1/principals", nil)
		if principal != "" {
			req.Header.Set("X-Principal-Id", principal)
		}
		if tenant != "" {
			req.Header.Set("X-Tenant-Id", tenant)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}

	require.Equal(t, http.StatusForbidden, call("admin", "t1", tok), "another principal named over the envelope")
	require.False(t, reached)
	require.Equal(t, http.StatusForbidden, call("p1", "t2", tok), "another tenant named over the envelope")
	require.False(t, reached)

	require.Equal(t, http.StatusOK, call("p1", "t1", tok))
	require.True(t, reached, "matching headers pass")
	require.Equal(t, http.StatusOK, call("", "", tok))
	require.True(t, reached, "an envelope alone passes; the handlers' own checks still apply")
	require.Equal(t, http.StatusOK, call("admin", "t1", "not-an-envelope"))
	require.True(t, reached, "a bearer that is not this service's envelope (an access token) is left to the route")
	require.Equal(t, http.StatusOK, call("admin", "t1", ""))
	require.True(t, reached, "no bearer: unchanged (the gateway path; X5 tracks headers-only callers)")
}
