package handler

// CTO directive ZS-FIN-CTO-003 P0 containment: "Disable ... stub-to-production paths, blind retry of unknown outcomes."
// The legacy stub adapter reports SUBMITTED without any bank; it may send only where explicitly allowed for development
// and tests. The legacy path cannot ask a provider what it has, so it never resends an unknown outcome.

import (
	"net/http"

	"zoiko.io/payment-initiation-adapter-svc/internal/problem"
)

// WithStubProviderAllowed lets the legacy stub adapter send (PAYMENT_STUB_PROVIDER_ALLOWED=true, development and tests
// only). Off by default: an attempt with no live provider is refused.
func (h *Handler) WithStubProviderAllowed(allowed bool) *Handler {
	h.stubAllowed = allowed
	return h
}

// writeErrorCode writes a refusal with its own stable code as an RFC 9457
// problem document (B19); a code that is a Banking §4 condition carries that
// problem type (internal/problem). Before B19 the sentence was in "error" and
// the code beside it; now "error" equals "code" and the sentence is "detail".
func writeErrorCode(w http.ResponseWriter, status int, code, detail string) {
	problem.WriteFor(w, status, code, detail)
}
