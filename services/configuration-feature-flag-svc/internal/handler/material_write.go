package handler

import (
	"net/http"
	"strings"
)

// IsMaterialWrite tells the envelope middleware which requests change state and
// so must carry an Idempotency-Key (ZS-API-001 §4). Two POSTs here only read:
// POST /v1/config/resolve and POST /v1/flags/{key}/evaluate carry a body
// because their question does not fit a query string, and openapi.yaml
// documents both as non-writes. Treated as writes, every consumer reading a
// value had to invent an idempotency key for a call with no state to protect,
// and a consumer that did not was refused with envelope_incomplete.
func IsMaterialWrite(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	if r.Method == http.MethodPost {
		p := r.URL.Path
		if p == "/v1/config/resolve" {
			return false
		}
		if strings.HasPrefix(p, "/v1/flags/") && strings.HasSuffix(p, "/evaluate") {
			return false
		}
	}
	return true
}
