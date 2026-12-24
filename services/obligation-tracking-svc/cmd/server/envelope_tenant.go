package main

import (
	"net/http"
	"strings"

	svcenvelope "zoiko.io/obligation-tracking-svc/internal/envelope"
)

// isTenantWidePath reports whether the request acts on the tenant as a whole (L21 tenant-wide emergency containment)
// rather than on one legal entity's record, so §4 does not demand X-Legal-Entity-Id of it.
func isTenantWidePath(p string) bool {
	return p == "/v1/tenant-containment" || strings.HasPrefix(p, "/v1/tenant-containment/")
}

// envelopeMiddleware is the Canonical Service Input Contract middleware with ONE difference for tenant-wide routes: no
// legal entity is required. Every other envelope field (idempotency key, actor, correlation, ...) is still enforced there,
// and every other route keeps the generated policy untouched (internal/envelope is vendored by services/_contract).
func envelopeMiddleware(report svcenvelope.Reporter) func(http.Handler) http.Handler {
	entityPolicy := svcenvelope.ServicePolicy()
	tenantPolicy := entityPolicy
	tenantPolicy.LegalEntityID = svcenvelope.NotRequired
	entity := svcenvelope.Middleware(entityPolicy, report)
	tenant := svcenvelope.Middleware(tenantPolicy, report)
	return func(next http.Handler) http.Handler {
		e, t := entity(next), tenant(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isTenantWidePath(r.URL.Path) {
				t.ServeHTTP(w, r)
				return
			}
			e.ServeHTTP(w, r)
		})
	}
}
