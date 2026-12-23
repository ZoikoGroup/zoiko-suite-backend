package auth

import (
	"net/http"
	"strings"

	"zoiko.io/identity-context-svc/internal/domain"
	"zoiko.io/identity-envelope/apicontract"
)

// envelopeVerifier is what BindHeadersToEnvelope needs; *EnvelopeVerifier satisfies it.
type envelopeVerifier interface {
	Verify(token string) (*domain.IdentityContextEnvelope, error)
}

// BindHeadersToEnvelope refuses a request whose X-Principal-Id or X-Tenant-Id contradicts the identity
// envelope it presents as its bearer. The handlers act for the header principal, so a valid envelope for
// one person with a header naming another let that person act as the other (found live 14 Dec 2026:
// a support agent's envelope read an administrator's session and the people list). authorization-svc's
// identity gate refuses the same contradiction (identity_mismatch / tenant_scope_mismatch).
//
// A bearer that is not one of this service's envelopes (an access token, a malformed value) is left to
// the route, and a request with no bearer is unchanged: headers-only callers are the gateway path, which
// the platform-wide X5 work closes.
func BindHeadersToEnvelope(v envelopeVerifier) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			scheme, token, ok := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
			if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(token) == "" {
				next.ServeHTTP(w, r)
				return
			}
			env, err := v.Verify(strings.TrimSpace(token))
			if err != nil {
				next.ServeHTTP(w, r)
				return
			}
			if hp := strings.TrimSpace(r.Header.Get("X-Principal-Id")); hp != "" && hp != env.Principal.PrincipalID {
				apicontract.WriteProblem(w, r, apicontract.ProblemFor(http.StatusForbidden, "identity_mismatch",
					"X-Principal-Id does not name the principal the identity envelope was issued to"))
				return
			}
			if ht := strings.TrimSpace(r.Header.Get("X-Tenant-Id")); ht != "" && ht != env.TenantID {
				apicontract.WriteProblem(w, r, apicontract.ProblemFor(http.StatusForbidden, "tenant_scope_mismatch",
					"X-Tenant-Id does not name the tenant the identity envelope was issued for"))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
