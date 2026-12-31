package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/recordchecks"
)

func splitRouter(fa *fakeAttest, az *q3Authz, split bool) http.Handler {
	base := New(newStubStore(), az, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop()).WithContainmentGuard(allowGuard{})
	r := chi.NewRouter()
	shareH := NewShareRegister(base, &fakeShares{})
	RegisterShareRegisterRoutes(r, shareH)
	verified := &fakeDocChecker{res: recordchecks.Result{Result: domain.CheckVerified}}
	RegisterRegisterEvidenceRoutes(r, NewRegisterEvidenceHandler(shareH, fa).WithChecks(verified).WithSplitActions(split))
	return r
}

// splitCommands reuses the Q3 command list: index 0 review, 1 resolve, 2 supersession approve (3 is restrict, not split).
func splitCommands() []q3Command { return q3Commands()[:3] }

func splitPair(c q3Command) (legacy, split string) {
	for _, e := range splitActionTable {
		if e.Legacy == c.action && ((strings.Contains(c.name, "review") && e.Split == "SHARE_FILING_REVIEW") ||
			(strings.Contains(c.name, "resolve") && e.Split == "SHARE_FILING_RESOLVE") ||
			(strings.Contains(c.name, "approve") && e.Split == "REGISTER_EVIDENCE_SUPERSEDE_APPROVE")) {
			return e.Legacy, e.Split
		}
	}
	return "", ""
}

func TestSplitActions_FlagFalse_EnforcesLegacyOnly_NewActionAloneIsRefused(t *testing.T) {
	for _, c := range splitCommands() {
		legacy, split := splitPair(c)
		if legacy == "" {
			t.Fatalf("%s: not in the table", c.name)
		}
		fa := newAttest()
		g := &q3Authz{grants: map[string]bool{"clerk-2|le-9|" + legacy: true}}
		if rr := doAs(splitRouter(fa, g, false), "clerk-2", "POST", c.path, c.body, nil); rr.Code != http.StatusCreated {
			t.Fatalf("%s legacy holder, flag false: %d %s", c.name, rr.Code, rr.Body)
		}
		if len(g.asked) != 1 || g.asked[0] != "clerk-2|le-9|"+legacy {
			t.Fatalf("%s asked %v", c.name, g.asked)
		}
		fa = newAttest()
		g = &q3Authz{grants: map[string]bool{"clerk-2|le-9|" + split: true}}
		if rr := doAs(splitRouter(fa, g, false), "clerk-2", "POST", c.path, c.body, nil); rr.Code != http.StatusForbidden || c.calls(fa) != 0 {
			t.Fatalf("%s new-action-only, flag false: %d", c.name, rr.Code)
		}
	}
}

func TestSplitActions_FlagTrue_EnforcesNewActionInstead_BroadAloneIsRefused(t *testing.T) {
	for _, c := range splitCommands() {
		legacy, split := splitPair(c)
		fa := newAttest()
		g := &q3Authz{grants: map[string]bool{"clerk-2|le-9|" + split: true}}
		if rr := doAs(splitRouter(fa, g, true), "clerk-2", "POST", c.path, c.body, nil); rr.Code != http.StatusCreated {
			t.Fatalf("%s new holder, flag true: %d %s", c.name, rr.Code, rr.Body)
		}
		if len(g.asked) != 1 || g.asked[0] != "clerk-2|le-9|"+split {
			t.Fatalf("%s asked %v, want only %s", c.name, g.asked, split)
		}
		fa = newAttest()
		g = &q3Authz{grants: map[string]bool{"clerk-2|le-9|" + legacy: true}}
		rr := doAs(splitRouter(fa, g, true), "clerk-2", "POST", c.path, c.body, nil)
		if rr.Code != http.StatusForbidden || c.calls(fa) != 0 {
			t.Fatalf("%s broad-only, flag true: %d (must be 403, no OR fallback)", c.name, rr.Code)
		}
		for _, a := range g.asked {
			if strings.HasSuffix(a, "|"+legacy) {
				t.Fatalf("%s asked the broad action %s while split is enforced: %v", c.name, legacy, g.asked)
			}
		}
	}
}

// Propose, the acknowledge routes and restrict are not split: the flag must not change what they ask.
func TestSplitActions_UnsplitRoutesAreUnchangedByTheFlag(t *testing.T) {
	for _, split := range []bool{false, true} {
		fa := newAttest()
		g := &q3Authz{grants: map[string]bool{"clerk-2|le-9|REGISTER_EVIDENCE_RESTRICT": true}}
		c := q3Commands()[3]
		if rr := doAs(splitRouter(fa, g, split), "clerk-2", "POST", c.path, c.body, nil); rr.Code != http.StatusCreated {
			t.Fatalf("restrict, split=%v: %d %s", split, rr.Code, rr.Body)
		}
	}
	if splitActionTable[routeSupersessionApprove].Legacy != "REGISTER_EVIDENCE_RECORD" || len(splitActionTable) != 3 {
		t.Fatalf("table changed: %v", splitActionTable)
	}
}

func TestSplitActions_DefaultIsLegacy(t *testing.T) {
	h := &RegisterEvidenceHandler{}
	for route, e := range splitActionTable {
		if h.splitAction(route) != e.Legacy {
			t.Fatalf("%s: zero value must be legacy", route)
		}
	}
}

// The spec states both actions per split route, and they agree with the table.
func TestOpenAPI_SplitActionsMatchTheTable(t *testing.T) {
	doc := loadSpec(t)
	want := map[string]splitRoute{
		"/v1/share-classes/{id}/filings/{filing_id}/acknowledgement-reviews":      routeShareFilingReview,
		"/v1/share-transactions/{id}/filings/{filing_id}/acknowledgement-reviews": routeShareFilingReview,
		"/v1/share-classes/{id}/filings/{filing_id}/resolve":                      routeShareFilingResolve,
		"/v1/share-transactions/{id}/filings/{filing_id}/resolve":                 routeShareFilingResolve,
		"/v1/evidence-links/{id}/supersessions/{supersession_id}/approve":         routeSupersessionApprove,
	}
	for path, route := range want {
		op := doc.Paths.Find(path).Post
		e := splitActionTable[route]
		if got := op.Extensions["x-required-action"]; got != e.Legacy {
			t.Errorf("%s x-required-action %v, want %s", path, got, e.Legacy)
		}
		if got := op.Extensions["x-required-action-when-split"]; got != e.Split {
			t.Errorf("%s x-required-action-when-split %v, want %s", path, got, e.Split)
		}
	}
}
