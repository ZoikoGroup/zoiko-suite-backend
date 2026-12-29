// Package problem writes banking-connector-svc's error responses as RFC 9457
// problem documents (tracker TR-18b2b, banking-connector B18), as
// treasury-svc (treasury B52) and bank-reconciliation-svc (B68) do.
//
// Every refusal is application/problem+json with ZS-API-001 §12's members.
// "code" is a stable lower_snake_case code, and the pre-9457 "error" member
// still carries it. "type" is the Banking domain's stable problem type
// (ZS-SVC-E-001 §4, zoiko.io/contract/banking) when the refusal is one of its
// conditions, and otherwise the code's own type URI.
package problem

import (
	"net/http"
	"regexp"

	"zoiko.io/contract/banking"
	"zoiko.io/identity-envelope/apicontract"
)

// codeTypes maps codes to the §4 problem type they are an instance of. Listed
// only where the code is that condition. Interim and reversible (B18): a later
// mapping changes only "type".
//
// Two §4 types belong to this service's BNK-03/04 scope and are not here
// because no refusal is that condition: a re-uploaded statement (same
// connection, same content hash) is answered with the original import, which
// §4's idempotency row and BNK-03 ("idempotently rejected/replayed to stable
// result") allow, so STATEMENT_DUPLICATE is never raised; and an unknown bank
// code is quarantined behind a mapping exception rather than refused, so
// NORMALIZATION_AMBIGUOUS is never raised either.
var codeTypes = map[string]banking.ProblemType{
	// A command on a connection that is REVOKED, a terminal state.
	"connection_revoked": banking.ProblemConnectionRevoked,
	// The bank account a connection names could not be verified against
	// treasury-svc (BNK-01).
	"bank_account_unverified": banking.ProblemBankAccountUnverified,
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

var lowerSnake = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)

// IsCode reports whether s is a lower_snake_case code rather than a sentence.
func IsCode(s string) bool { return lowerSnake.MatchString(s) }

// CodeAndDetail splits a legacy one-string refusal into a code and a detail:
// a string that is already a code stays the code with no detail; a sentence
// becomes the detail under the status's own code (apicontract.CodeForStatus).
func CodeAndDetail(status int, msg string) (code, detail string) {
	if IsCode(msg) {
		return msg, ""
	}
	return apicontract.CodeForStatus(status), msg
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
