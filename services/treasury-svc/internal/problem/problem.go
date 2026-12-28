// Package problem writes treasury-svc's error responses as RFC 9457 problem
// documents (tracker TR-18b, treasury B52).
//
// Every refusal is application/problem+json with ZS-API-001 §12's members:
// type, title, status, detail, instance, code, request_id, correlation_id and
// retryable. "code" is the service's stable lower_snake_case code, unchanged,
// so a caller that branched on it before still does. "type" is the Banking
// domain's stable problem type (ZS-SVC-E-001 §4, zoiko.io/contract/banking)
// when the refusal is one of its conditions, and otherwise the code's own
// type URI. The pre-9457 "error" member still carries the code, for the
// console's readErrorDetail and any caller that has not moved to "code".
package problem

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5/middleware"
	"zoiko.io/contract/banking"
	"zoiko.io/identity-envelope/apicontract"
)

// codeTypes maps treasury codes to the §4 problem type they are an instance
// of. A code is listed only when it is that condition and nothing broader:
// an account that is SUSPENDED (source_account_not_active) is not
// "unverified", and an unrecorded rate is not a stale cash source. Interim
// and reversible (B52): adding a mapping later changes only "type".
var codeTypes = map[string]banking.ProblemType{
	// BNK-01: ownership not verified blocks protected outbound use.
	"source_account_unverified": banking.ProblemBankAccountUnverified,
	"target_account_unverified": banking.ProblemBankAccountUnverified,
	// TR-03 (A17): the source balance is older than its freshness limit.
	"cash_source_stale": banking.ProblemCashSourceStale,
	// An approval or authorization that no longer holds: the protected
	// fields changed after it, the type enablement it relied on was revoked,
	// or the fee policy it was approved under is no longer in force.
	"protected_fields_changed": banking.ProblemTreasuryAuthInvalidated,
	"transfer_type_revoked":    banking.ProblemTreasuryAuthInvalidated,
	"fee_policy_not_active":    banking.ProblemTreasuryAuthInvalidated,
	// The previous payment attempt's outcome is not known; nothing is resent.
	"prior_payment_unresolved": banking.ProblemPaymentOutcomeUnknown,
	// The transfer's leg already carries other final bank evidence.
	"leg_evidence_conflict": banking.ProblemFinalStateConflict,
}

// TypeFor returns the §4 problem type of a treasury code, "" when it has none.
func TypeFor(code string) banking.ProblemType {
	return codeTypes[code]
}

// Codes returns the treasury codes that carry a §4 type (for tests and docs).
func Codes() map[string]banking.ProblemType {
	out := make(map[string]banking.ProblemType, len(codeTypes))
	for k, v := range codeTypes {
		out[k] = v
	}
	return out
}

// Write renders a refusal. r may be nil (request and correlation ids are then
// omitted); extra members are merged in without replacing a §12 member.
func Write(w http.ResponseWriter, r *http.Request, status int, code, detail string, extra map[string]any) {
	p := apicontract.Problem{
		Status: status,
		Code:   code,
		Detail: detail,
		Extra:  map[string]any{"error": code},
	}
	for k, v := range extra {
		if k != "error" {
			p.Extra[k] = v
		}
	}
	if t := TypeFor(code); t != "" {
		p.Type, p.Title = t.URI(), t.Title()
	}
	if r != nil {
		p.RequestID = requestID(r)
	}
	apicontract.WriteProblem(w, r, p)
}

// WriteFor renders a refusal for the request that Capture stored on w, if any.
func WriteFor(w http.ResponseWriter, status int, code, detail string) {
	Write(w, RequestOf(w), status, code, detail, nil)
}

// requestID is the id chi's RequestID middleware gave the request (it honours
// an incoming X-Request-Id), else the caller's Zoiko-Request-Id/X-Request-Id.
func requestID(r *http.Request) string {
	if id := strings.TrimSpace(middleware.GetReqID(r.Context())); id != "" {
		return id
	}
	return apicontract.RequestIDFrom(r)
}

// requestWriter carries the request to error writers that only see the
// ResponseWriter (treasury's 300-odd writeError calls).
type requestWriter struct {
	http.ResponseWriter
	r *http.Request
}

// Unwrap lets http.ResponseController and wrappers reach the real writer.
func (w *requestWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Capture stores each request on its ResponseWriter for WriteFor. Register it
// as the innermost router middleware so handlers receive this writer.
func Capture(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&requestWriter{ResponseWriter: w, r: r}, r)
	})
}

// RequestOf returns the request Capture stored on w or on a writer it wraps,
// nil when there is none.
func RequestOf(w http.ResponseWriter) *http.Request {
	for i := 0; w != nil && i < 16; i++ {
		if rw, ok := w.(*requestWriter); ok {
			return rw.r
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return nil
		}
		w = u.Unwrap()
	}
	return nil
}

// NotFound answers an unknown route in problem+json.
func NotFound(w http.ResponseWriter, r *http.Request) {
	Write(w, r, http.StatusNotFound, "route_not_found", "no route matches "+r.Method+" "+r.URL.Path, nil)
}

// MethodNotAllowed answers a known route called with the wrong method.
func MethodNotAllowed(w http.ResponseWriter, r *http.Request) {
	Write(w, r, http.StatusMethodNotAllowed, "method_not_allowed", r.Method+" is not allowed on "+r.URL.Path, nil)
}
