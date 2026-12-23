package handler

// CTO directive ZS-FIN-CTO-003 P0 containment: "Disable ... stub-to-production paths, blind retry of unknown outcomes."
// The legacy stub adapter reports SUBMITTED without any bank; it may send only where explicitly allowed for development
// and tests. The legacy path cannot ask a provider what it has, so it never resends an unknown outcome.

import "net/http"

// WithStubProviderAllowed lets the legacy stub adapter send (PAYMENT_STUB_PROVIDER_ALLOWED=true, development and tests
// only). Off by default: an attempt with no live provider is refused.
func (h *Handler) WithStubProviderAllowed(allowed bool) *Handler {
	h.stubAllowed = allowed
	return h
}

// writeErrorCode is writeError with a stable machine code beside the message.
func writeErrorCode(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}
