package handler_test

// Tracker PC-03h (ACC-16 SupersedeSnapshot): the replacement snapshot and the prior's supersession are one claimed
// command. A retry under the same Idempotency-Key returns the first replacement; a request without a key, against a
// snapshot that cannot be superseded, or racing one that already was, creates nothing.

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"zoiko.io/financial-close-svc/internal/domain"
)

func pc03hSupersedeReq() domain.CreateFinancialSnapshotRequest {
	return domain.CreateFinancialSnapshotRequest{Purpose: "AUDIT", Content: `{"trial_balance":{"1000-Cash":5200}}`, SourceReferences: `["tbs-2"]`}
}

func TestPC03h_SupersedeRetryUnderSameKeyReturnsTheFirstReplacement(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubAuthZ{}, &stubClients{})
	priorID := createSealedSnapshot(t, r, false)
	key := uuid.NewString()

	first := doReqKeyed(r, http.MethodPost, "/v1/financial-snapshots/"+priorID+"/supersede", pc03hSupersedeReq(), "preparer-1", testTenantID, key)
	if first.Code != http.StatusCreated {
		t.Fatalf("first supersede: %d %s", first.Code, first.Body.String())
	}
	var a domain.FinancialSnapshot
	_ = json.NewDecoder(first.Body).Decode(&a)
	count := len(s.snapshots)

	retry := doReqKeyed(r, http.MethodPost, "/v1/financial-snapshots/"+priorID+"/supersede", pc03hSupersedeReq(), "preparer-1", testTenantID, key)
	if retry.Code != http.StatusOK {
		t.Fatalf("retry under the same key: want 200 (replay), got %d %s", retry.Code, retry.Body.String())
	}
	var b domain.FinancialSnapshot
	_ = json.NewDecoder(retry.Body).Decode(&b)
	if b.SnapshotID != a.SnapshotID || len(s.snapshots) != count {
		t.Fatalf("the retry must return the first replacement and create nothing: %s vs %s, %d snapshots (was %d)", b.SnapshotID, a.SnapshotID, len(s.snapshots), count)
	}

	// The same key for another snapshot is a conflict, not a replay of this one.
	otherPrior := createSealedSnapshot(t, r, false)
	if rr := doReqKeyed(r, http.MethodPost, "/v1/financial-snapshots/"+otherPrior+"/supersede", pc03hSupersedeReq(), "preparer-1", testTenantID, key); rr.Code != http.StatusConflict {
		t.Fatalf("key reused for another prior: want 409, got %d %s", rr.Code, rr.Body.String())
	}

	// A new key against the already superseded snapshot is refused and creates no orphan draft.
	count = len(s.snapshots)
	if rr := doReqKeyed(r, http.MethodPost, "/v1/financial-snapshots/"+priorID+"/supersede", pc03hSupersedeReq(), "preparer-1", testTenantID, uuid.NewString()); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("second supersede: want 422, got %d %s", rr.Code, rr.Body.String())
	}
	if len(s.snapshots) != count {
		t.Fatalf("a refused supersede created %d snapshots", len(s.snapshots)-count)
	}
}

func TestPC03h_SupersedeWithoutAKeyOrOfADraftCreatesNothing(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubAuthZ{}, &stubClients{})
	priorID := createSealedSnapshot(t, r, false)
	count := len(s.snapshots)

	if rr := doReqKeyed(r, http.MethodPost, "/v1/financial-snapshots/"+priorID+"/supersede", pc03hSupersedeReq(), "preparer-1", testTenantID, ""); rr.Code != http.StatusBadRequest {
		t.Fatalf("no key: want 400, got %d %s", rr.Code, rr.Body.String())
	}

	draft := doReq(r, http.MethodPost, "/v1/financial-snapshots/", domain.CreateFinancialSnapshotRequest{LegalEntityID: "le-1", Purpose: "AUDIT", Content: "{}"}, "preparer-1")
	var d domain.FinancialSnapshot
	_ = json.NewDecoder(draft.Body).Decode(&d)
	count++
	if rr := doReq(r, http.MethodPost, "/v1/financial-snapshots/"+d.SnapshotID+"/supersede", pc03hSupersedeReq(), "preparer-1"); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("supersede a DRAFT: want 422, got %d %s", rr.Code, rr.Body.String())
	}
	if rr := doReq(r, http.MethodPost, "/v1/financial-snapshots/"+uuid.NewString()+"/supersede", pc03hSupersedeReq(), "preparer-1"); rr.Code != http.StatusNotFound {
		t.Fatalf("supersede a missing snapshot: want 404, got %d %s", rr.Code, rr.Body.String())
	}
	if len(s.snapshots) != count {
		t.Fatalf("refused supersedes created %d snapshots", len(s.snapshots)-count)
	}
	if got := s.snapshots[priorID]; got.Status != domain.SnapshotStatusSealed {
		t.Fatalf("the prior must stay SEALED: %s", got.Status)
	}
}
