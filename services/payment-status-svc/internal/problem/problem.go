// Package problem writes payment-status-svc's error responses as RFC 9457
// problem documents (tracker TR-18b2d, payment-status B16), as treasury-svc
// (B52), bank-reconciliation-svc (B68), banking-connector-svc (B18) and
// payment-initiation-adapter-svc (B19) do.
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
// only where the code is that condition. Interim and reversible (B16): a later
// mapping changes only "type".
var codeTypes = map[string]banking.ProblemType{
	// A provider callback signed outside its replay window: a replayed (or
	// delayed) message is refused, never applied (BNK-07: "authenticate,
	// replay-protect, deduplicate"). A duplicate inside the window is not a
	// refusal: it is answered 200 with outcome "duplicate", as BNK-07's
	// "duplicate callback is idempotent" requires.
	"outside_replay_window": banking.ProblemCallbackReplayed,
	// A finality decision or a command that conflicts with the payment's
	// governed final state, and any command refused because a provider /
	// statement conflict on the payment is still open (BNK-07: "conflicting
	// provider/statement evidence raises exception rather than silent
	// overwrite").
	"final_state_conflict": banking.ProblemFinalStateConflict,
	"open_status_conflict": banking.ProblemFinalStateConflict,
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
