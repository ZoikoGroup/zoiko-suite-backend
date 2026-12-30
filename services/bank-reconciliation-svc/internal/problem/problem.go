// Package problem writes bank-reconciliation-svc's error responses as RFC 9457
// problem documents (tracker TR-18b2a, bank-reconciliation B68), as
// treasury-svc does (treasury B52).
//
// Every refusal is application/problem+json with ZS-API-001 §12's members.
// "code" is the service's stable lower_snake_case code, unchanged, and the
// pre-9457 "error" member still carries it. "type" is the Banking domain's
// stable problem type (ZS-SVC-E-001 §4, zoiko.io/contract/banking) when the
// refusal is one of its conditions, and otherwise the code's own type URI.
package problem

import (
	"net/http"

	"zoiko.io/contract/banking"
	"zoiko.io/identity-envelope/apicontract"
)

// codeTypes maps codes to the §4 problem type they are an instance of: a
// certification refused because something is still unresolved. Listed only
// where the code is that condition: a balance proof that cannot be evaluated
// (balance_not_proven) or a policy that does not cover a currency
// (unresolved_exposure_unassessable) is not "unresolved". Interim and
// reversible (B68): a later mapping changes only "type".
var codeTypes = map[string]banking.ProblemType{
	// Reconciling items still pending approval.
	"reconciling_items_pending": banking.ProblemReconciliationUnresolved,
	// An unmatched residual above the policy's materiality threshold.
	"material_residual_blocked": banking.ProblemReconciliationUnresolved,
	// The statement balance and the book balance after approved reconciling
	// items still differ.
	"balance_unexplained_difference": banking.ProblemReconciliationUnresolved,
}

// TypeFor returns the §4 problem type of a code, "" when it has none.
func TypeFor(code string) banking.ProblemType { return codeTypes[code] }

// Codes returns a copy of the codes that carry a §4 type.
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
	p := apicontract.Problem{Status: status, Code: code, Detail: detail, Extra: map[string]any{"error": code}}
	for k, v := range extra {
		if k != "error" {
			p.Extra[k] = v
		}
	}
	if t := TypeFor(code); t != "" {
		p.Type, p.Title = t.URI(), t.Title()
	}
	apicontract.WriteProblem(w, r, p)
}

// WriteFor renders a refusal for the request apicontract.CaptureRequest stored
// on w, if any.
func WriteFor(w http.ResponseWriter, status int, code, detail string) {
	Write(w, apicontract.RequestOf(w), status, code, detail, nil)
}

// NotFound answers an unknown route in problem+json.
func NotFound(w http.ResponseWriter, r *http.Request) {
	Write(w, r, http.StatusNotFound, "route_not_found", "no route matches "+r.Method+" "+r.URL.Path, nil)
}

// MethodNotAllowed answers a known route called with the wrong method.
func MethodNotAllowed(w http.ResponseWriter, r *http.Request) {
	Write(w, r, http.StatusMethodNotAllowed, "method_not_allowed", r.Method+" is not allowed on "+r.URL.Path, nil)
}
