package handler

import (
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"zoiko.io/filing-tracker-svc/internal/authz"
	"zoiko.io/filing-tracker-svc/internal/containment"
	"zoiko.io/filing-tracker-svc/internal/domain"
)

// H6 (ZS-LEG-DEC-083): the command matrix. Every mutating route of this service is classified as GATED (one containment
// class) or OPEN (never consults containment). Each is exercised under an engaged per-entity switch, an engaged tenant-wide
// switch, an unreadable switch store and a restored (nothing engaged) state.

type matrixCmd struct {
	name, method, path, body string
	class                    containment.CommandClass // "" = open
	pending                  []domain.PermitChangeRequest
}

func pcr(kind, action string) []domain.PermitChangeRequest {
	return []domain.PermitChangeRequest{{RequestID: "pcr-1", Kind: kind, AuthorityAction: action}}
}

const (
	matrixRenewBody = `{"new_expires_on":"2030-01-01","evidence_ref":"e"}`
	approvePath     = "/v1/permits/prm-1/change-requests/pcr-1/approve"
)

func matrixCommands() []matrixCmd {
	cc, ca, cr := containment.ClassPermitEvidenceVerification, containment.ClassPermitChangeApproval, containment.ClassPermitRenewalAuthorization
	return []matrixCmd{
		// GATED
		{"verify evidence", "POST", verifyPath, verifyBody, cc, nil},
		{"resolve conflict", "POST", resolvePath, resolveBody, containment.ClassPermitConflictResolution, nil},
		{"renew permit", "POST", "/v1/permits/prm-1/renew", matrixRenewBody, cr, nil},
		{"approve REVOKE (authority ordered)", "POST", approvePath, `{}`, ca, pcr("REVOKE", "AUTHORITY_ORDERED")},
		{"approve SUSPEND (authority ordered)", "POST", approvePath, `{}`, ca, pcr("SUSPEND", "AUTHORITY_ORDERED")},
		{"approve REINSTATE (entity initiated)", "POST", approvePath, `{}`, ca, pcr("REINSTATE", "ENTITY_INITIATED")},
		{"approve REINSTATE (authority ordered)", "POST", approvePath, `{}`, ca, pcr("REINSTATE", "AUTHORITY_ORDERED")},
		{"approve VARIATION", "POST", approvePath, `{}`, ca, pcr("VARIATION", "AUTHORITY_ORDERED")},
		{"approve CORRECTION", "POST", approvePath, `{}`, ca, pcr("CORRECTION", "AUTHORITY_ORDERED")},
		// OPEN: factual authority-ordered recording, evidence preservation, notices, protective suspension, mitigation
		{"approve ENTITY_INITIATED SUSPEND (protective suspension)", "POST", approvePath, `{}`, "", pcr("SUSPEND", "ENTITY_INITIATED")},
		// Yash decision Q1, 28 Dec 2026 (not yet ratified by seniors): this loosens a control. Approving an ENTITY_INITIATED REVOKE
		// is ungated like an ENTITY_INITIATED SUSPEND approval (a protective act); the request, an AUTHORITY_ORDERED revoke
		// approval (gated above) and every REINSTATE approval are unchanged. Authentication, authorization, maker-checker and
		// audit still apply, and the containment guard is never consulted, so a switch-store outage cannot block it.
		{"approve ENTITY_INITIATED REVOKE (protective, ungated: Yash decision Q1, 28 Dec 2026, not yet ratified)", "POST", approvePath, `{}`, "", pcr("REVOKE", "ENTITY_INITIATED")},
		{"decline a change request", "POST", "/v1/permits/prm-1/change-requests/pcr-1/decline", `{}`, "", pcr("REVOKE", "AUTHORITY_ORDERED")},
		{"request ENTITY_INITIATED suspension", "POST", "/v1/permits/prm-1/change-requests", `{"kind":"SUSPEND","reason":"r","authority_action":"ENTITY_INITIATED"}`, "", nil},
		{"request AUTHORITY_ORDERED revoke", "POST", "/v1/permits/prm-1/change-requests", `{"kind":"REVOKE","reason":"r","authority_action":"AUTHORITY_ORDERED","evidence_ref":"e"}`, "", nil},
		{"reject application (authority act)", "POST", "/v1/permits/prm-1/reject", `{"reason":"r","evidence_ref":"e"}`, "", nil},
		{"record authority fact", "POST", "/v1/permits/prm-1/authority-facts", `{"field":"PERMIT_NO","value":"X1","source":"register","evidence_ref":"e"}`, "", nil},
		{"record issue", "POST", "/v1/permits/prm-1/issue", `{}`, "", nil},
		{"record expiry", "POST", "/v1/permits/prm-1/expiry", `{}`, "", nil},
		{"record renewal application", "POST", "/v1/permits/prm-1/renewal-application", `{"application_ref":"a"}`, "", nil},
		{"submit application", "POST", "/v1/permits/prm-1/submit", `{}`, "", nil},
		{"surrender", "POST", "/v1/permits/prm-1/surrender", `{"reason":"r"}`, "", nil},
		{"withdraw", "POST", "/v1/permits/prm-1/withdraw", `{"reason":"r"}`, "", nil},
		{"direct suspend (always 409 maker-checker)", "POST", "/v1/permits/prm-1/suspend", `{"reason":"r"}`, "", nil},
		{"direct revoke (always 409 maker-checker)", "POST", "/v1/permits/prm-1/revoke", `{"reason":"r"}`, "", nil},
		{"direct reinstate (always 409 maker-checker)", "POST", "/v1/permits/prm-1/reinstate", `{"reason":"r"}`, "", nil},
		{"add evidence", "POST", "/v1/permits/prm-1/evidence", `{"document_ref":"d"}`, "", nil},
		{"add authority reference", "POST", "/v1/permits/prm-1/authority-references", `{}`, "", nil},
		{"add scope", "POST", "/v1/permits/prm-1/scope", `{}`, "", nil},
		{"end scope", "POST", "/v1/permits/prm-1/scope/s1/end", `{}`, "", nil},
		{"add condition", "POST", "/v1/permits/prm-1/conditions", `{"description":"d"}`, "", nil},
		{"meet condition", "POST", "/v1/permits/prm-1/conditions/c1/meet", `{"evidence_ref":"e"}`, "", nil},
		{"waive condition", "POST", "/v1/permits/prm-1/conditions/c1/waive", `{}`, "", nil},
		{"link filing", "POST", "/v1/permits/prm-1/filing-links", `{}`, "", nil},
		{"unlink filing", "POST", "/v1/permits/prm-1/filing-links/f1/unlink", `{}`, "", nil},
		{"create permit", "POST", "/v1/permits", `{}`, "", nil},
		{"read permit", "GET", "/v1/permits/prm-1", "", "", nil},
		{"list evidence", "GET", "/v1/permits/prm-1/evidence", "", "", nil},
		{"list conflicts", "GET", "/v1/permits/prm-1/conflicts", "", "", nil},
		{"create filing requirement", "POST", "/v1/filing-tracker/requirements/", `{}`, "", nil},
		{"update filing requirement", "PUT", "/v1/filing-tracker/requirements/f-none", `{}`, "", nil},
		{"confirm filing requirement", "POST", "/v1/filing-tracker/requirements/f-none/confirm", `{}`, "", nil},
		{"reject filing requirement", "POST", "/v1/filing-tracker/requirements/f-none/reject", `{}`, "", nil},
		{"submit filing requirement", "POST", "/v1/filing-tracker/requirements/f-none/submit", `{}`, "", nil},
		{"mark filing requirement overdue", "POST", "/v1/filing-tracker/requirements/f-none/mark-overdue", `{}`, "", nil},
	}
}

func TestContainmentMatrix_EveryCommandUnderEngagedUnknownAndRestored(t *testing.T) {
	type state struct {
		name  string
		guard func(c matrixCmd) containment.Guard
		want  func(c matrixCmd) int // expected containment status for a gated command (0 = not blocked)
	}
	states := []state{
		{"per-entity engaged (own class)", func(c matrixCmd) containment.Guard {
			return &scopedGuard{entity: "le-1", class: c.class}
		}, func(matrixCmd) int { return http.StatusLocked }},
		{"tenant-wide engaged", func(matrixCmd) containment.Guard { return &containEverything{} },
			func(matrixCmd) int { return http.StatusLocked }},
		{"unknown (switch store unavailable)", func(matrixCmd) containment.Guard { return &scopedGuard{err: containment.ErrUnavailable} },
			func(matrixCmd) int { return http.StatusServiceUnavailable }},
		{"restored (nothing engaged)", func(matrixCmd) containment.Guard { return &scopedGuard{entity: "none"} },
			func(matrixCmd) int { return 0 }},
	}
	for _, c := range matrixCommands() {
		for _, st := range states {
			c, st := c, st
			t.Run(c.name+" / "+st.name, func(t *testing.T) {
				g := st.guard(c)
				f, _, h := containRig(g)
				f.pending = c.pending
				if !h.(chi.Routes).Match(chi.NewRouteContext(), c.method, c.path) {
					t.Fatalf("route %s %s is not mounted", c.method, c.path)
				}
				w := do(t, reachedStore(h), c.method, c.path, "p1", c.body)
				cd := code(t, w)
				blocked := w.Code == http.StatusLocked || cd == "containment_active" || cd == "containment_unavailable"
				if c.class == "" {
					if blocked {
						t.Fatalf("open command refused by containment: %d %s", w.Code, w.Body.String())
					}
					if asked := guardAsked(g); len(asked) != 0 {
						t.Fatalf("open command consulted the containment guard: %v", asked)
					}
					return
				}
				want := st.want(c)
				if want == 0 {
					if blocked {
						t.Fatalf("restored state still blocks: %d %s", w.Code, w.Body.String())
					}
					return
				}
				wantCode := map[int]string{http.StatusLocked: "containment_active", http.StatusServiceUnavailable: "containment_unavailable"}[want]
				if w.Code != want || cd != wantCode {
					t.Fatalf("want %d %s, got %d %s", want, wantCode, w.Code, w.Body.String())
				}
				if len(f.called) != 0 || f.verified != "" {
					t.Fatalf("a refused command reached the store: %v", f.called)
				}
				if guardAsked(g)[0] != "le-1/"+string(c.class) {
					t.Fatalf("guard asked %v, want the permit's entity and class %s", guardAsked(g), c.class)
				}
			})
		}
	}
}

func guardAsked(g containment.Guard) []string {
	switch v := g.(type) {
	case *scopedGuard:
		return v.asked
	case *containEverything:
		return v.asked
	}
	return nil
}

// A per-entity switch on one class never blocks a gated command of another class, nor another entity.
func TestContainmentMatrix_PerEntitySwitchIsClassAndEntityScoped(t *testing.T) {
	for _, c := range matrixCommands() {
		if c.class == "" {
			continue
		}
		for _, other := range []containment.CommandClass{containment.ClassPermitEvidenceVerification, containment.ClassPermitConflictResolution, containment.ClassPermitChangeApproval, containment.ClassPermitRenewalAuthorization} {
			if other == c.class {
				continue
			}
			f, _, h := containRig(&scopedGuard{entity: "le-1", class: other})
			f.pending = c.pending
			w := do(t, reachedStore(h), c.method, c.path, "p1", c.body)
			if w.Code == http.StatusLocked || code(t, w) == "containment_unavailable" {
				t.Errorf("%s was blocked by a %s switch: %d", c.name, other, w.Code)
			}
		}
		f, _, h := containRig(&scopedGuard{entity: "le-other", class: c.class})
		f.pending = c.pending
		if w := do(t, reachedStore(h), c.method, c.path, "p1", c.body); w.Code == http.StatusLocked {
			t.Errorf("%s was blocked by a switch on another entity", c.name)
		}
	}
}

// Containment is consulted after authorization: a caller who is not authorized never learns the entity is contained.
func TestContainmentMatrix_AuthorizationBeforeContainment(t *testing.T) {
	for _, c := range matrixCommands() {
		if c.class == "" {
			continue
		}
		g := &containEverything{}
		f, az, h := containRig(g)
		f.pending = c.pending
		az.err = errDeniedForTest
		w := do(t, reachedStore(h), c.method, c.path, "p1", c.body)
		if w.Code != http.StatusForbidden || len(g.asked) != 0 {
			t.Errorf("%s: denied caller got %d, guard asked %v", c.name, w.Code, g.asked)
		}
	}
}

// Inventory: every mutating route actually mounted is in the matrix, so a new command cannot ship unclassified.
func TestContainmentMatrix_EveryMutatingRouteIsClassified(t *testing.T) {
	_, _, h := containRig(allowGuard{})
	r := h.(chi.Router)
	known := map[string]bool{}
	for _, c := range matrixCommands() {
		known[c.method+" "+normalizeRoute(c.path)] = true
	}
	var missing []string
	_ = chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		route = strings.ReplaceAll(route, "/*", "")
		if method == http.MethodGet || strings.HasPrefix(route, "/v1/containment-switches") || strings.HasPrefix(route, "/v1/tenant-containment") ||
			strings.HasPrefix(route, "/v1/admin/") || strings.HasPrefix(route, "/v1/permit-lead-profiles") {
			return nil
		}
		if !known[method+" "+normalizeRoute(route)] {
			missing = append(missing, method+" "+route)
		}
		return nil
	})
	sort.Strings(missing)
	if len(missing) != 0 {
		t.Fatalf("mutating routes missing from the containment command matrix: %v", missing)
	}
}

// normalizeRoute turns concrete ids and chi patterns into the same shape.
func normalizeRoute(p string) string {
	parts := strings.Split(strings.TrimRight(p, "/"), "/")
	ids := map[string]bool{"permits": true, "conflicts": true, "evidence": true, "scope": true, "conditions": true, "filing-links": true, "change-requests": true, "requirements": true}
	for i := 1; i < len(parts); i++ {
		if ids[parts[i-1]] {
			parts[i] = "{}"
		}
	}
	return strings.Join(parts, "/")
}

var errDeniedForTest = authz.ErrAuthorizationDenied

// reachedStore turns a panic from an unimplemented fake store method into a 200: the command passed every gate and
// reached the store, which is all an open command has to prove here.
func reachedStore(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				w.WriteHeader(http.StatusOK)
			}
		}()
		h.ServeHTTP(w, r)
	})
}
