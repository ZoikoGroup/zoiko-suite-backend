package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/purchase-request-svc/internal/domain"
	"zoiko.io/purchase-request-svc/internal/handler"
	"zoiko.io/purchase-request-svc/internal/purchaseorder"
	"zoiko.io/purchase-request-svc/internal/spendcontrols"
)

func (s *stubSpend) Preview(_ context.Context, in spendcontrols.CheckInput) (*spendcontrols.PreviewResult, error) {
	s.previewCalls++
	if s.previewErr != nil {
		return nil, s.previewErr
	}
	if s.preview != nil {
		return s.preview, nil
	}
	return &spendcontrols.PreviewResult{
		Outcome: s.outcome, Basis: "within_threshold", SpendPolicyID: "pol-1",
		ThresholdAmount: 10000, ProjectedTotal: in.Amount, CurrencyCode: in.CurrencyCode,
	}, nil
}

func (p *stubPO) StatesByRequest(_ context.Context, in purchaseorder.StatesInput) (map[string]purchaseorder.OrderState, error) {
	p.statesCall++
	if p.statesErr != nil {
		return nil, p.statesErr
	}
	return p.states, nil
}

func decodeAs[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.NewDecoder(rec.Body).Decode(&v); err != nil {
		t.Fatalf("decoding: %v (%s)", err, rec.Body.String())
	}
	return v
}

func validateEnv() *env {
	e := newEnv()
	e.cfg = handler.Config{ControlledCategories: []string{"*"}, ApprovalThreshold: 5000, MakerChecker: true}
	return e
}

func TestValidate_DryRunChangesNothing(t *testing.T) {
	e := validateEnv()
	r := e.router()
	id := "r1"
	e.store.seed(draftWith(id, "requester-1", "GENERAL", 100))

	rec := doRequest(r, http.MethodPost, "/v1/purchase-requests/"+id+"/validate", nil, "requester-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	res := decodeAs[domain.ValidationResult](t, rec)
	if !res.ReadyToSubmit || len(res.Budget) == 0 || res.Budget[0].Status != domain.CheckPass {
		t.Fatalf("expected a ready result with a passing budget preview, got %+v", res)
	}
	if e.spend.previewCalls == 0 {
		t.Error("expected the budget authority to be asked")
	}
	if len(e.spend.calls) != 0 {
		t.Error("validate must never call the recording Check: that would consume budget")
	}
	got := decodeAs[domain.PurchaseRequest](t, doRequest(r, http.MethodGet, "/v1/purchase-requests/"+id, nil, "requester-1"))
	if got.Status != domain.RequestStatusDraft || got.BudgetDecision != domain.BudgetNotChecked {
		t.Fatalf("validate must leave the draft untouched, got status=%s budget=%s", got.Status, got.BudgetDecision)
	}
}

func TestValidate_BlockedBudgetIsNotReady(t *testing.T) {
	e := validateEnv()
	e.spend.preview = &spendcontrols.PreviewResult{Outcome: "BLOCKED", Basis: "threshold_exceeded", ThresholdAmount: 100, ProjectedTotal: 900}
	r := e.router()
	id := "r1"
	e.store.seed(draftWith(id, "requester-1", "GENERAL", 100))
	res := decodeAs[domain.ValidationResult](t, doRequest(r, http.MethodPost, "/v1/purchase-requests/"+id+"/validate", nil, "requester-1"))
	if res.ReadyToSubmit || res.Budget[0].Status != domain.CheckFail || res.Budget[0].ThresholdAmount != 100 {
		t.Fatalf("a blocked budget must fail the validation and show its figures, got %+v", res)
	}
}

func TestValidate_UnreachableBudgetIsUnavailableNotPass(t *testing.T) {
	e := validateEnv()
	e.spend.previewErr = spendcontrols.ErrUnavailable
	r := e.router()
	id := "r1"
	e.store.seed(draftWith(id, "requester-1", "GENERAL", 100))
	res := decodeAs[domain.ValidationResult](t, doRequest(r, http.MethodPost, "/v1/purchase-requests/"+id+"/validate", nil, "requester-1"))
	if res.ReadyToSubmit || res.Budget[0].Status != domain.CheckUnavailable {
		t.Fatalf("an unreachable budget service must read UNAVAILABLE and block readiness, got %+v", res)
	}
}

func TestValidate_NonDraftRefused(t *testing.T) {
	e := validateEnv()
	r := e.router()
	id := "r1"
	e.store.seed(draftWith(id, "requester-1", "GENERAL", 100))
	if rec := doRequest(r, http.MethodPost, "/v1/purchase-requests/"+id+"/submit", map[string]any{}, "requester-1"); rec.Code != http.StatusOK {
		t.Fatalf("submit setup failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(r, http.MethodPost, "/v1/purchase-requests/"+id+"/validate", nil, "requester-1"); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for a request that is no longer a draft, got %d", rec.Code)
	}
}

func TestList_IncludePOState(t *testing.T) {
	e := validateEnv()
	r := e.router()
	id := "r1"
	e.store.seed(draftWith(id, "requester-1", "GENERAL", 100))
	e.store.requests[id].Status = domain.RequestStatusConverted
	e.po.states = map[string]purchaseorder.OrderState{id: {PurchaseOrderID: "po-1", PONumber: "PO-0001", Status: "ISSUED"}}

	rows := decodeAs[[]struct {
		RequestID string         `json:"request_id"`
		PO        domain.POState `json:"po_state"`
	}](t, doRequest(r, http.MethodGet, "/v1/purchase-requests/?include=po_state", nil, "requester-1"))
	if len(rows) != 1 || rows[0].PO.State != "ISSUED" || rows[0].PO.PONumber == nil || *rows[0].PO.PONumber != "PO-0001" {
		t.Fatalf("expected the live PO status, got %+v", rows)
	}

	e.po.statesErr = purchaseorder.ErrUnavailable
	rows = decodeAs[[]struct {
		RequestID string         `json:"request_id"`
		PO        domain.POState `json:"po_state"`
	}](t, doRequest(r, http.MethodGet, "/v1/purchase-requests/?include=po_state", nil, "requester-1"))
	if rows[0].PO.State != domain.POStateUnavailable {
		t.Fatalf("an unreachable PO service must read UNAVAILABLE, not NOT_ISSUED, got %s", rows[0].PO.State)
	}

	e.po.statesErr = purchaseorder.ErrForbidden
	rows = decodeAs[[]struct {
		RequestID string         `json:"request_id"`
		PO        domain.POState `json:"po_state"`
	}](t, doRequest(r, http.MethodGet, "/v1/purchase-requests/?include=po_state", nil, "requester-1"))
	if rows[0].PO.State != domain.POStateRestricted {
		t.Fatalf("a caller without PO read must read RESTRICTED, got %s", rows[0].PO.State)
	}
}

func TestList_NoIncludeLeavesShapeAlone(t *testing.T) {
	e := validateEnv()
	r := e.router()
	e.store.seed(draftWith("r1", "requester-1", "GENERAL", 100))
	rec := doRequest(r, http.MethodGet, "/v1/purchase-requests/", nil, "requester-1")
	if e.po.statesCall != 0 {
		t.Error("without include=po_state the PO service must not be called")
	}
	if got := rec.Body.String(); len(got) == 0 || contains(got, "po_state") {
		t.Fatalf("po_state must be absent without include, got %s", got)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestGet_IncludePOState(t *testing.T) {
	e := validateEnv()
	r := e.router()
	e.store.seed(draftWith("r1", "requester-1", "GENERAL", 100))
	e.store.requests["r1"].Status = domain.RequestStatusApproved
	e.po.states = map[string]purchaseorder.OrderState{"r1": {PurchaseOrderID: "po-1", PONumber: "PO-0001", Status: "APPROVED"}}

	got := decodeAs[struct {
		RequestID string         `json:"request_id"`
		PO        domain.POState `json:"po_state"`
	}](t, doRequest(r, http.MethodGet, "/v1/purchase-requests/r1?include=po_state", nil, "requester-1"))
	if got.RequestID != "r1" || got.PO.State != "APPROVED" {
		t.Fatalf("expected the single request with its PO status, got %+v", got)
	}
	if plain := doRequest(r, http.MethodGet, "/v1/purchase-requests/r1", nil, "requester-1"); contains(plain.Body.String(), "po_state") {
		t.Fatal("po_state must be absent without include")
	}
}
