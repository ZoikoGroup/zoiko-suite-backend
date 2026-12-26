package authz

import "fmt"

// ZS-LEG-DEC-083 item E5: split broad actions. SplitRoute is one row of the route-to-action table, the only place the
// legacy and the distinct (split) action of a route are named. The split action is registered, deny-by-default and with
// no grant, by access-control migration 000098.
//
// With the flag off (LEGAL_SPLIT_ACTIONS_ENFORCED unset or false) the Legacy action is enforced exactly as before. With
// it on, the Split action is enforced INSTEAD of Legacy. Never both and never either: there is no OR-fallback, so a caller
// holding only the broad action is refused once the flag is on, and a caller holding only the new action is refused
// while it is off.
type SplitRoute struct {
	Method string
	Route  string
	Legacy string
	Split  string // empty: the route has no registered split action, Legacy is always enforced
}

const ActionLicenceDeadlineEvaluate = "LICENCE_DEADLINE_EVALUATE"

// SplitRoutes lists every licence-deadline route with the action it enforces. Preview, list and get are read-only and
// have no registered split action (inventory rows 11 and the reads), so they keep OBLIGATION_READ in both modes.
var SplitRoutes = []SplitRoute{
	{"POST", "/v1/licence-deadline-evaluations", ActionClockCreate, ActionLicenceDeadlineEvaluate},
	{"POST", "/v1/licence-deadline-evaluations:preview", ActionObligationRead, ""},
	{"GET", "/v1/licence-deadline-evaluations", ActionObligationRead, ""},
	{"GET", "/v1/licence-deadline-evaluations/{evaluation_id}", ActionObligationRead, ""},
}

// ActionFor returns the single action a route enforces under the flag. An unknown route is an error, never a default.
func ActionFor(method, route string, splitEnforced bool) (string, error) {
	for _, r := range SplitRoutes {
		if r.Method == method && r.Route == route {
			if splitEnforced && r.Split != "" {
				return r.Split, nil
			}
			return r.Legacy, nil
		}
	}
	return "", fmt.Errorf("authz: no action table row for %s %s", method, route)
}

// MustActionFor is ActionFor for routes known at compile time.
func MustActionFor(method, route string, splitEnforced bool) string {
	a, err := ActionFor(method, route, splitEnforced)
	if err != nil {
		panic(err)
	}
	return a
}
