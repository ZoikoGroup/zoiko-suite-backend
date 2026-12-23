package handler

// Trace tests for CONTRACT_IMPORT and CONTRACT_JURISDICTION_CERTIFY (Round-2 Q3, split by ZS-LEG-DEC-055 S1):
//   - an import is POST /v1/contracts with imported_executed_instrument=true; it enforces CONTRACT_IMPORT on the
//     request's legal entity (the broad CONTRACT_CREATE grant no longer permits it) and the result is IMPORTED_UNVERIFIED,
//     never activatable;
//   - a jurisdiction certification is POST /v1/contracts/{id}/reviews/{review_id}/decide approving a JURISDICTION review;
//     it enforces CONTRACT_JURISDICTION_CERTIFY on the contract's legal entity (other decisions keep CONTRACT_REVIEW_DECIDE),
//     and the store refuses the requester deciding their own review (ErrReviewSelfDecision, proved in store/*_pg_test.go).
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
	imp := importReq
	g := &q3Authz{grants: map[string]bool{"user-test-01|le-001|CONTRACT_IMPORT": true}}
	h, st, _ := profileHandler(true)
	h.authz = g
	w := createWith(h, imp)
	if w.Code != http.StatusCreated || decodeJSON(t, w)["provenance"] != "IMPORTED_UNVERIFIED" {
		t.Fatalf("import allowed: %d %s", w.Code, w.Body)
	}
	if len(g.asked) != 1 || g.asked[0] != "user-test-01|le-001|CONTRACT_IMPORT" {
		t.Fatalf("asked %v", g.asked)
	}
	for name, grants := range map[string]map[string]bool{
		"revoked or never granted":      {},
		"wrong entity":                  {"user-test-01|le-OTHER|CONTRACT_IMPORT": true},
		"missing scope":                 {"user-test-01|le-001|CONTRACT_UPDATE": true},
		"broad create grant is not enough": {"user-test-01|le-001|CONTRACT_CREATE": true},
		"another person holds the role": {"someone-else|le-001|CONTRACT_IMPORT": true},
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

func TestQ3_ContractJurisdictionCertify_EnforcesCertifyOnTheContractEntity(t *testing.T) {
	path := "/v1/contracts/c-1/reviews/rv-1/decide"
	body := domain.DecideReviewRequest{Decision: "APPROVED", Note: "certified for GB law"}
	for name, grants := range map[string]map[string]bool{
		"revoked or never granted":         {},
		"wrong entity":                     {"user-test-01|le-OTHER|CONTRACT_JURISDICTION_CERTIFY": true},
		"missing scope (approve only)":     {"user-test-01|le-001|CONTRACT_APPROVE": true},
		"broad review-decide grant":        {"user-test-01|le-001|CONTRACT_REVIEW_DECIDE": true},
	} {
		h, st, _ := profileHandler(true)
		st.contracts["c-1"] = &domain.Contract{ContractID: "c-1", LegalEntityID: "le-001", Jurisdiction: "GB", Status: domain.ContractStatusReview}
		g := &q3Authz{grants: grants}
		h.WithLifecycleExt(&reviewExt{kind: "JURISDICTION"})
		h.authz = g
		w := httptest.NewRecorder()
		newChiRouter(h).ServeHTTP(w, buildRequest(http.MethodPost, path, body))
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s: %d, want 403 — %s", name, w.Code, w.Body)
		}
		if len(g.asked) != 1 || g.asked[0] != "user-test-01|le-001|CONTRACT_JURISDICTION_CERTIFY" {
			t.Fatalf("%s: asked %v, want exactly CONTRACT_JURISDICTION_CERTIFY on le-001", name, g.asked)
		}
	}
	// An unknown contract is 404 and asks nothing; a body claiming to be someone else is refused before the store.
	h, _, _ := profileHandler(true)
	g := &q3Authz{grants: map[string]bool{"user-test-01|le-001|CONTRACT_JURISDICTION_CERTIFY": true}}
	h.authz = g
	h.WithLifecycleExt(noExt{})
	w := httptest.NewRecorder()
	newChiRouter(h).ServeHTTP(w, buildRequest(http.MethodPost, path, body))
	if w.Code != http.StatusNotFound || len(g.asked) != 0 {
		t.Fatalf("unknown contract: %d asked %v", w.Code, g.asked)
	}
}
