package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"go.uber.org/zap"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// --- stub store: variations (mirrors the rules the real store enforces) ---

func (s *stubStore) CreateVariation(_ context.Context, req *domain.ProposeVariationRequest, contractID string, a store.Audit) (*domain.Variation, error) {
	s.lastAudit = a
	c, ok := s.contracts[contractID]
	if !ok {
		return nil, domain.ErrContractNotFound
	}
	if c.Status != domain.ContractStatusEffective {
		return nil, domain.ErrVariationContractStatus
	}
	if req.ExpectedContractVers != nil && *req.ExpectedContractVers != c.Version {
		return nil, domain.ErrVariationStale
	}
	if s.variations == nil {
		s.variations = map[string][]*domain.Variation{}
	}
	v := &domain.Variation{
		VariationID: "var-" + string(rune('a'+len(s.variations[contractID]))), ContractID: contractID,
		LegalEntityID: c.LegalEntityID, Reason: req.Reason, BaseVersion: c.Version,
		ProposedTitle: req.Title, ProposedDescription: req.Description,
		ProposedCounterparty: req.CounterpartyName, ProposedTotalValue: req.TotalValue,
		PatchHash: domain.HashPatch(req.Title, req.Description, req.CounterpartyName, req.TotalValue),
		Status:    domain.VariationStatusProposed, ProposedBy: a.ActorID, ProposedAt: time.Now().UTC(),
	}
	s.variations[contractID] = append(s.variations[contractID], v)
	return v, nil
}

func (s *stubStore) findVariation(contractID, id string) (*domain.Variation, error) {
	if _, ok := s.contracts[contractID]; !ok {
		return nil, domain.ErrContractNotFound
	}
	for _, v := range s.variations[contractID] {
		if v.VariationID == id {
			return v, nil
		}
	}
	return nil, domain.ErrVariationNotFound
}

func (s *stubStore) DecideVariation(_ context.Context, contractID, id string, d domain.VariationDecision, note string, a store.Audit) (*domain.Variation, error) {
	v, err := s.findVariation(contractID, id)
	if err != nil {
		return nil, err
	}
	if v.Status != domain.VariationStatusProposed {
		return nil, domain.ErrVariationNotDecidable
	}
	switch d {
	case domain.VariationDecisionApprove, domain.VariationDecisionReject:
		if v.ProposedBy == a.ActorID {
			return nil, domain.ErrVariationSelfDecision
		}
		if d == domain.VariationDecisionApprove {
			v.Status = domain.VariationStatusApproved
		} else {
			v.Status = domain.VariationStatusRejected
		}
	case domain.VariationDecisionWithdraw:
		if v.ProposedBy != a.ActorID {
			return nil, domain.ErrVariationWithdrawNotProposer
		}
		v.Status = domain.VariationStatusWithdrawn
	}
	return v, nil
}

func (s *stubStore) ApplyVariation(_ context.Context, contractID, id string, a store.Audit) (*domain.Contract, *domain.Variation, error) {
	v, err := s.findVariation(contractID, id)
	if err != nil {
		return nil, nil, err
	}
	c := s.contracts[contractID]
	if v.Status != domain.VariationStatusApproved {
		return nil, nil, domain.ErrVariationNotDecidable
	}
	if c.Version != v.BaseVersion {
		return nil, nil, domain.ErrVariationStale
	}
	if v.ProposedTitle != nil {
		c.Title = *v.ProposedTitle
	}
	if v.ProposedTotalValue != nil {
		c.TotalValue = *v.ProposedTotalValue
	}
	c.Version++
	v.Status = domain.VariationStatusApplied
	return c, v, nil
}

func (s *stubStore) ListVariations(_ context.Context, contractID string) ([]domain.Variation, error) {
	var out []domain.Variation
	for _, v := range s.variations[contractID] {
		out = append(out, *v)
	}
	return out, nil
}

func (s *stubStore) SummariseVariations(_ context.Context, ids []string) (map[string]domain.VariationSummary, error) {
	out := map[string]domain.VariationSummary{}
	for _, id := range ids {
		for _, v := range s.variations[id] {
			sum := out[id]
			switch v.Status {
			case domain.VariationStatusProposed:
				sum.Proposed++
			case domain.VariationStatusApproved:
				sum.Approved++
			}
			sum.LatestStatus = v.Status
			out[id] = sum
		}
	}
	return out, nil
}

// --- helpers ---

func variationFixture(t *testing.T, requireVariation bool) (*stubStore, http.Handler) {
	t.Helper()
	st := newStubStore()
	st.contracts["ctr-001"] = &domain.Contract{
		ContractID: "ctr-001", TenantID: "tenant-test-01", LegalEntityID: "le-001",
		Status: domain.ContractStatusEffective, Version: 3, Title: "Old", TotalValue: 100,
	}
	h := New(st, &stubAuthzClient{}, &stubGovernanceLogClient{}, zap.NewNop()).WithRequireApprovedVariation(requireVariation)
	return st, newChiRouter(h)
}

func propose(t *testing.T, router http.Handler, principal string) string {
	t.Helper()
	w := do(router, http.MethodPost, "/v1/contracts/ctr-001/variations",
		domain.ProposeVariationRequest{Reason: "price uplift", Title: strPtr("New")}, principal)
	if w.Code != http.StatusCreated {
		t.Fatalf("propose: expected 201, got %d — %s", w.Code, w.Body.String())
	}
	var v domain.Variation
	_ = json.Unmarshal(w.Body.Bytes(), &v)
	return v.VariationID
}

func strPtr(s string) *string { return &s }

// --- tests ---

func TestVariation_ProposeApproveApply_ChangesContractOnlyOnApply(t *testing.T) {
	st, router := variationFixture(t, false)
	id := propose(t, router, "drafter-1")

	// Proposing and approving change nothing.
	if st.contracts["ctr-001"].Title != "Old" {
		t.Fatal("proposing must not change the contract")
	}
	if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/variations/"+id+"/approve", nil, "counsel-2"); w.Code != http.StatusOK {
		t.Fatalf("approve: expected 200, got %d — %s", w.Code, w.Body.String())
	}
	if st.contracts["ctr-001"].Title != "Old" {
		t.Fatal("approving must not change the contract")
	}
	if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/variations/"+id+"/apply", nil, "counsel-2"); w.Code != http.StatusOK {
		t.Fatalf("apply: expected 200, got %d — %s", w.Code, w.Body.String())
	}
	if c := st.contracts["ctr-001"]; c.Title != "New" || c.Version != 4 {
		t.Fatalf("apply should write the change and bump the version, got %q v%d", c.Title, c.Version)
	}
}

func TestVariation_ProposerCannotApprove(t *testing.T) {
	_, router := variationFixture(t, false)
	id := propose(t, router, "drafter-1")
	if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/variations/"+id+"/approve", nil, "drafter-1"); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when the proposer approves, got %d — %s", w.Code, w.Body.String())
	}
}

func TestVariation_ApplyBeforeApprovalIs409(t *testing.T) {
	_, router := variationFixture(t, false)
	id := propose(t, router, "drafter-1")
	if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/variations/"+id+"/apply", nil, "counsel-2"); w.Code != http.StatusConflict {
		t.Fatalf("expected 409 applying an unapproved variation, got %d — %s", w.Code, w.Body.String())
	}
}

func TestVariation_StaleBaseVersionRefusedAtApply(t *testing.T) {
	st, router := variationFixture(t, false)
	id := propose(t, router, "drafter-1")
	do(router, http.MethodPost, "/v1/contracts/ctr-001/variations/"+id+"/approve", nil, "counsel-2")
	st.contracts["ctr-001"].Version++ // the contract moved on after the proposal
	if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/variations/"+id+"/apply", nil, "counsel-2"); w.Code != http.StatusConflict {
		t.Fatalf("expected 409 for a stale variation, got %d — %s", w.Code, w.Body.String())
	}
	if st.contracts["ctr-001"].Title != "Old" {
		t.Fatal("a stale variation must not be written")
	}
}

func TestVariation_StaleExpectedVersionRefusedAtPropose(t *testing.T) {
	_, router := variationFixture(t, false)
	v := 2
	w := do(router, http.MethodPost, "/v1/contracts/ctr-001/variations",
		domain.ProposeVariationRequest{Reason: "r", Title: strPtr("x"), ExpectedContractVers: &v}, "drafter-1")
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d — %s", w.Code, w.Body.String())
	}
}

func TestVariation_ValidationAndWithdraw(t *testing.T) {
	_, router := variationFixture(t, false)
	for name, body := range map[string]domain.ProposeVariationRequest{
		"no reason":  {Title: strPtr("x")},
		"no change":  {Reason: "r"},
		"blank only": {Reason: "r", Title: strPtr("  ")},
	} {
		if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/variations", body, "drafter-1"); w.Code != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d", name, w.Code)
		}
	}
	id := propose(t, router, "drafter-1")
	if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/variations/"+id+"/withdraw", nil, "counsel-2"); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when a non-proposer withdraws, got %d", w.Code)
	}
	if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/variations/"+id+"/withdraw", nil, "drafter-1"); w.Code != http.StatusOK {
		t.Fatalf("withdraw: expected 200, got %d", w.Code)
	}
	if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/variations/var-nope/approve", nil, "counsel-2"); w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for an unknown variation, got %d", w.Code)
	}
}

func TestVariation_DirectAmendRefusedWhenRequired(t *testing.T) {
	_, router := variationFixture(t, true)
	w := do(router, http.MethodPost, "/v1/contracts/ctr-001/amend", domain.AmendContractRequest{Title: "x"}, "drafter-1")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 variation_required, got %d — %s", w.Code, w.Body.String())
	}
	_, open := variationFixture(t, false)
	if w := do(open, http.MethodPost, "/v1/contracts/ctr-001/amend", domain.AmendContractRequest{Title: "x"}, "drafter-1"); w.Code != http.StatusOK {
		t.Fatalf("flag off: direct amend should still work, got %d — %s", w.Code, w.Body.String())
	}
}

func TestHashPatch_StableAndSensitive(t *testing.T) {
	a, b := strPtr("a"), strPtr("b")
	if domain.HashPatch(a, nil, nil, nil) != domain.HashPatch(a, nil, nil, nil) {
		t.Error("hash must be deterministic")
	}
	if domain.HashPatch(a, nil, nil, nil) == domain.HashPatch(b, nil, nil, nil) {
		t.Error("different values must hash differently")
	}
	if domain.HashPatch(a, nil, nil, nil) == domain.HashPatch(nil, a, nil, nil) {
		t.Error("the same text in a different field must hash differently")
	}
}
