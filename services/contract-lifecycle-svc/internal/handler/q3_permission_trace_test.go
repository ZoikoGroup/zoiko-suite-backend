package handler

// Round-2 directive Q3 trace tests for CONTRACT_IMPORT and CONTRACT_JURISDICTION_CERTIFY. Neither name is an action in
// code or in the access-control registry:
//   - an import is POST /v1/contracts with imported_executed_instrument=true; it enforces CONTRACT_CREATE on the
//     request's legal entity (there is no import-specific permission, and the result is IMPORTED_UNVERIFIED, never
//     activatable);
//   - a jurisdiction certification is POST /v1/contracts/{id}/reviews/{review_id}/decide on a JURISDICTION review; it
//     enforces the generic CONTRACT_REVIEW_DECIDE on the contract's legal entity (no review-type scope), and the store
//     refuses the requester deciding their own review (ErrReviewSelfDecision, proved in store/*_pg_test.go).
// These tests pin the action and entity each command asks about and the deny paths.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"zoiko.io/contract-lifecycle-svc/internal/authz"
	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

type q3Authz struct {
	mu     sync.Mutex
	grants map[string]bool // principal|entity|action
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

func TestQ3_ContractImport_EnforcesContractCreateOnTheRequestEntity(t *testing.T) {
	imp := func(r *domain.CreateContractRequest) {
		r.ImportedExecutedInstrument, r.ImportSourceReference = true, "paper original, filing cabinet 3"
	}
	g := &q3Authz{grants: map[string]bool{"user-test-01|le-001|CONTRACT_CREATE": true}}
	h, st, _ := profileHandler(true)
	h.authz = g
	w := createWith(h, imp)
	if w.Code != http.StatusCreated || decodeJSON(t, w)["provenance"] != "IMPORTED_UNVERIFIED" {
		t.Fatalf("import allowed: %d %s", w.Code, w.Body)
	}
	if len(g.asked) != 1 || g.asked[0] != "user-test-01|le-001|CONTRACT_CREATE" {
		t.Fatalf("asked %v", g.asked)
	}
	for name, grants := range map[string]map[string]bool{
		"revoked or never granted":          {},
		"wrong entity":                      {"user-test-01|le-OTHER|CONTRACT_CREATE": true},
		"missing scope":                     {"user-test-01|le-001|CONTRACT_UPDATE": true},
		"unregistered candidate name only":  {"user-test-01|le-001|CONTRACT_IMPORT": true},
		"another person holds the role":     {"someone-else|le-001|CONTRACT_CREATE": true},
	} {
		h, st2, _ := profileHandler(true)
		h.authz = &q3Authz{grants: grants}
		if w := createWith(h, imp); w.Code != http.StatusForbidden {
			t.Fatalf("%s: %d, want 403 — %s", name, w.Code, w.Body)
		}
		if len(st2.contracts) != 0 {
			t.Fatalf("%s: a refused import created a contract", name)
		}
	}
	_ = st
}

// noExt satisfies the lifecycle extension store; every method panics, so a test that reaches it fails loudly.
type noExt struct{ store.LifecycleExtStore }

func TestQ3_ContractJurisdictionCertify_EnforcesReviewDecideOnTheContractEntity(t *testing.T) {
	path := "/v1/contracts/c-1/reviews/rv-1/decide"
	body := domain.DecideReviewRequest{Decision: "APPROVED", Note: "certified for GB law"}
	for name, grants := range map[string]map[string]bool{
		"revoked or never granted":         {},
		"wrong entity":                     {"user-test-01|le-OTHER|CONTRACT_REVIEW_DECIDE": true},
		"missing scope (approve only)":     {"user-test-01|le-001|CONTRACT_APPROVE": true},
		"unregistered candidate name only": {"user-test-01|le-001|CONTRACT_JURISDICTION_CERTIFY": true},
	} {
		h, st, _ := profileHandler(true)
		st.contracts["c-1"] = &domain.Contract{ContractID: "c-1", LegalEntityID: "le-001", Jurisdiction: "GB", Status: domain.ContractStatusReview}
		g := &q3Authz{grants: grants}
		h.WithLifecycleExt(noExt{})
		h.authz = g
		w := httptest.NewRecorder()
		newChiRouter(h).ServeHTTP(w, buildRequest(http.MethodPost, path, body))
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s: %d, want 403 — %s", name, w.Code, w.Body)
		}
		if len(g.asked) != 1 || g.asked[0] != "user-test-01|le-001|CONTRACT_REVIEW_DECIDE" {
			t.Fatalf("%s: asked %v, want exactly CONTRACT_REVIEW_DECIDE on le-001", name, g.asked)
		}
	}
	// An unknown contract is 404 and asks nothing; a body claiming to be someone else is refused before the store.
	h, _, _ := profileHandler(true)
	g := &q3Authz{grants: map[string]bool{"user-test-01|le-001|CONTRACT_REVIEW_DECIDE": true}}
	h.authz = g
	h.WithLifecycleExt(noExt{})
	w := httptest.NewRecorder()
	newChiRouter(h).ServeHTTP(w, buildRequest(http.MethodPost, path, body))
	if w.Code != http.StatusNotFound || len(g.asked) != 0 {
		t.Fatalf("unknown contract: %d asked %v", w.Code, g.asked)
	}
}
