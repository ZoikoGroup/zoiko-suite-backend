package handler

// Round-2 directive Q3 trace tests for the register-evidence and share-filing commands that carry candidate names in
// the directive (REGISTER_EVIDENCE_SUPERSEDE_APPROVE, REGISTER_EVIDENCE_RESTRICT, SHARE_FILING_REVIEW,
// SHARE_FILING_RESOLVE, SHARE_FILING_CALLBACK_RECORD). None of those names is an action in code or in the access-control
// registry. The handlers enforce REGISTER_EVIDENCE_RECORD (supersede, restrict) and SHARE_FILING_ACKNOWLEDGE (review,
// resolve), both registered by access-control migration 000083; the registry callback enforces no ACL action at all and
// is authenticated by an HMAC signature plus a workload identity instead. These tests pin the exact action and legal
// entity each command asks about, and the deny paths.

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/authz"
	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/recordchecks"
)

// q3Authz allows only the exact (principal, legal entity, action) triples it holds and records every question.
type q3Authz struct {
	mu     sync.Mutex
	grants map[string]bool
	asked  []string
}

func (g *q3Authz) CheckAllowed(_ context.Context, principal, entity, action string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	k := principal + "|" + entity + "|" + action
	g.asked = append(g.asked, k)
	if g.grants[k] {
		return nil
	}
	return authz.ErrAuthorizationDenied
}

func q3Router(fa *fakeAttest, az *q3Authz) http.Handler {
	base := New(newStubStore(), az, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop()).WithContainmentGuard(allowGuard{}) // Q13: production wires the PostgreSQL store; a nil guard refuses (default deny)
	r := chi.NewRouter()
	shareH := NewShareRegister(base, &fakeShares{})
	RegisterShareRegisterRoutes(r, shareH)
	verified := &fakeDocChecker{res: recordchecks.Result{Result: domain.CheckVerified}}
	RegisterRegisterEvidenceRoutes(r, NewRegisterEvidenceHandler(shareH, fa).WithChecks(verified).WithCallbackAuth(testVerifier(callbackSecret), newFakeNonces()).WithCallbackWorkloads([]string{"wl-registry"}))
	return r
}

type q3Command struct {
	name   string
	path   string
	body   map[string]interface{}
	action string // the action the handler really enforces
	calls  func(*fakeAttest) int
}

func q3Commands() []q3Command {
	const reviewPath = "/v1/share-transactions/t1/filings/sfl-1/acknowledgement-reviews"
	ack := ackBody("sfl-1", "ACCEPTED")
	review := map[string]interface{}{"submission_id": "sfl-1", "scope": "SHARE_ISSUE", "authority_reference": ack["authority_reference"],
		"received_at": ack["received_at"], "document_hash": ack["document_hash"], "source_artifact_ref": ack["source_artifact_ref"]}
	return []q3Command{
		{"share filing review", reviewPath, review, "SHARE_FILING_ACKNOWLEDGE", func(f *fakeAttest) int { return f.reviewCalls }},
		{"share filing resolve", "/v1/share-transactions/t1/filings/sfl-1/resolve",
			map[string]interface{}{"outcome": "NOT_RECEIVED", "reason": "registry confirms it holds nothing", "resolved_on": "2026-02-05"},
			"SHARE_FILING_ACKNOWLEDGE", func(f *fakeAttest) int { return f.resolveCalls }},
		{"evidence supersession approve", linkPath + "/supersessions/lke-1/approve", nil, "REGISTER_EVIDENCE_RECORD",
			func(f *fakeAttest) int { return f.approveCalls }},
		{"evidence restrict", linkPath + "/restrict", map[string]interface{}{"restriction_class": "PERSONAL_DATA", "reason": "r"},
			"REGISTER_EVIDENCE_RESTRICT", func(f *fakeAttest) int { return f.restrictCalls }},
	}
}

func TestQ3_ShareFilingAndEvidenceCommands_EnforceTheRegisteredActionForTheRecordEntity(t *testing.T) {
	for _, c := range q3Commands() {
		fa := newAttest() // the record belongs to legal entity le-9
		g := &q3Authz{grants: map[string]bool{"clerk-2|le-9|" + c.action: true}}
		rr := doAs(q3Router(fa, g), "clerk-2", "POST", c.path, c.body, nil)
		if rr.Code != http.StatusCreated {
			t.Fatalf("%s allowed: %d %s", c.name, rr.Code, rr.Body)
		}
		if len(g.asked) != 1 || g.asked[0] != "clerk-2|le-9|"+c.action {
			t.Fatalf("%s asked %v, want exactly %s on le-9", c.name, g.asked, c.action)
		}
		if c.calls(fa) != 1 {
			t.Fatalf("%s did not reach the store once", c.name)
		}
	}
}

func TestQ3_ShareFilingAndEvidenceCommands_DenyPaths(t *testing.T) {
	candidates := map[string]bool{}
	for _, n := range []string{"SHARE_FILING_REVIEW", "SHARE_FILING_RESOLVE", "REGISTER_EVIDENCE_SUPERSEDE_APPROVE"} {
		candidates["clerk-2|le-9|"+n] = true
	}
	for _, c := range q3Commands() {
		other := "SHARE_FILING_ACKNOWLEDGE"
		if c.action == other {
			other = "REGISTER_EVIDENCE_RECORD"
		}
		for name, grants := range map[string]map[string]bool{
			"revoked or never granted": {},
			"wrong entity":             {"clerk-2|le-OTHER|" + c.action: true},
			"missing scope (the other register action only)": {"clerk-2|le-9|" + other: true},
			"unregistered candidate names only":              candidates,
			"another person holds the role":                  {"someone-else|le-9|" + c.action: true},
		} {
			fa := newAttest()
			rr := doAs(q3Router(fa, &q3Authz{grants: grants}), "clerk-2", "POST", c.path, c.body, nil)
			if rr.Code != http.StatusForbidden {
				t.Fatalf("%s / %s: %d, want 403 — %s", c.name, name, rr.Code, rr.Body)
			}
			if c.calls(fa) != 0 {
				t.Fatalf("%s / %s: a refused command reached the store", c.name, name)
			}
		}
	}
}

// A workload identity can never attest, whatever it is granted: review and resolve refuse it before the store.
func TestQ3_ShareFilingReviewAndResolve_RefuseWorkloadIdentityEvenWhenGranted(t *testing.T) {
	for _, c := range q3Commands()[:2] {
		fa := newAttest()
		g := &q3Authz{grants: map[string]bool{"wl-registry|le-9|" + c.action: true}}
		rr := doAs(q3Router(fa, g), "wl-registry", "POST", c.path, c.body, map[string]string{"X-Workload-Id": "wl-registry"})
		if rr.Code != http.StatusForbidden || c.calls(fa) != 0 {
			t.Fatalf("%s as a workload: %d calls %d", c.name, rr.Code, c.calls(fa))
		}
	}
}

// SHARE_FILING_CALLBACK_RECORD: the callback has NO ACL action. It is refused unless signed, made by a workload
// identity and never a person, and a replay records nothing. With no secret configured every callback is refused.
func TestQ3_RegistryCallback_AuthenticationIsTheOnlyGate_FailClosedWhenUnconfigured(t *testing.T) {
	fa := newAttest()
	g := &q3Authz{grants: map[string]bool{}}
	h := q3Router(fa, g)
	if rr := callbackRequest(t, h, cbBody(), func(r *http.Request, _ []byte) { r.Header.Set("X-Registry-Signature", "sha256=00") }); rr.Code != http.StatusUnauthorized || fa.callbackCalls != 0 {
		t.Fatalf("bad signature: %d", rr.Code)
	}
	if rr := callbackRequest(t, h, cbBody(), func(r *http.Request, _ []byte) { r.Header.Set("X-Principal-Id", "human-1") }); rr.Code != http.StatusForbidden || fa.callbackCalls != 0 {
		t.Fatalf("human principal impersonating the registry: %d", rr.Code)
	}
	if rr := callbackRequest(t, h, cbBody(), func(r *http.Request, _ []byte) { r.Header.Del("X-Workload-Id") }); rr.Code != http.StatusUnauthorized || fa.callbackCalls != 0 {
		t.Fatalf("no workload identity: %d", rr.Code)
	}
	if rr := callbackRequest(t, h, cbBody(), nil); rr.Code != http.StatusCreated || fa.callbackCalls != 1 {
		t.Fatalf("signed workload callback: %d %s", rr.Code, rr.Body)
	}
	fa.callbackDup = true // replay of the same callback_id
	if rr := callbackRequest(t, h, cbBody(), nil); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"duplicate":true`) {
		t.Fatalf("replay: %d %s", rr.Code, rr.Body)
	}
	if len(g.asked) != 0 {
		t.Fatalf("the callback asked the authorization service %v; it is documented as not ACL-mapped", g.asked)
	}
	// Unconfigured: fail closed.
	base := New(newStubStore(), g, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop()).WithContainmentGuard(allowGuard{}) // Q13: production wires the PostgreSQL store; a nil guard refuses (default deny)
	r := chi.NewRouter()
	shareH := NewShareRegister(base, &fakeShares{})
	RegisterRegisterEvidenceRoutes(r, NewRegisterEvidenceHandler(shareH, newAttest()))
	if rr := callbackRequest(t, r, cbBody(), nil); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("no secret configured: %d, want 503", rr.Code)
	}
}
