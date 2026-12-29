package handler_test

// BR-02c handler tests: the routes authorize the right action against the run's
// or item's own legal entity, validate before touching the store, and map
// every domain outcome to a precise status.

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
	"zoiko.io/bank-reconciliation-svc/internal/handler"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
)

// ── stub store methods (BR-02c) ──────────────────────────────────────────────

func (s *stubStore) DeclareReconcilingItem(_ context.Context, _, runID, principalID string, req domain.DeclareReconcilingItemRequest) (*domain.ReconcilingItem, bool, error) {
	s.recCalls++
	s.recLastDeclare = req
	s.recLastPrincipal = principalID
	if s.recErr != nil {
		return nil, false, s.recErr
	}
	return &domain.ReconcilingItem{ReconcilingItemID: "ri-1", RunID: runID, LegalEntityID: "e1", Amount: exact.Must("-300"),
		Status: domain.ReconcilingItemPendingApproval}, !s.recReplay, nil
}

func (s *stubStore) DecideReconcilingItem(_ context.Context, _, itemID, principalID string, approve bool, reason string) (*domain.ReconcilingItem, error) {
	s.recCalls++
	s.recLastPrincipal = principalID
	s.recLastReason = reason
	if s.recErr != nil {
		return nil, s.recErr
	}
	st := domain.ReconcilingItemRejected
	if approve {
		st = domain.ReconcilingItemApproved
	}
	return &domain.ReconcilingItem{ReconcilingItemID: itemID, LegalEntityID: "e-item", Status: st}, nil
}

func (s *stubStore) GetReconcilingItem(_ context.Context, _, itemID string) (*domain.ReconcilingItem, error) {
	if s.recGetErr != nil {
		return nil, s.recGetErr
	}
	return &domain.ReconcilingItem{ReconcilingItemID: itemID, LegalEntityID: "e-item", Status: domain.ReconcilingItemPendingApproval}, nil
}

func (s *stubStore) ListReconcilingItems(_ context.Context, _ string, f domain.ReconcilingItemFilter) ([]domain.ReconcilingItem, error) {
	s.recCalls++
	s.recLastFilter = f
	return []domain.ReconcilingItem{}, nil
}

// recordingAuthZ records every check so tests can assert action and entity.
type recordingAuthZ struct {
	err    error
	checks []authzCheck
}

type authzCheck struct{ principal, entity, action string }

func (a *recordingAuthZ) CheckAllowed(_ context.Context, principal, entity, action string) error {
	a.checks = append(a.checks, authzCheck{principal, entity, action})
	return a.err
}

func recRouter(s *stubStore, a *recordingAuthZ) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	handler.RegisterRoutes(r, handler.New(s, a, &stubLedger{}, nil, &stubClose{}, zap.NewNop()))
	return r
}

func declareBody() domain.DeclareReconcilingItemRequest {
	return domain.DeclareReconcilingItemRequest{BookRecordID: "jl-9", Category: domain.ReconcilingCategoryOutstandingPayment,
		ExpectedClearingDate: "2024-08-20", Reason: "cheque not yet presented", CorrelationID: "c-ri-1"}
}

func TestDeclareReconcilingItem_AuthorizesAgainstTheRunsEntity(t *testing.T) {
	s, a := newStubStore(), &recordingAuthZ{}
	rec := doRequest(recRouter(s, a), http.MethodPost, "/v1/reconciliation-runs/run-1/reconciling-items", declareBody(), "preparer-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
	if len(a.checks) != 1 || a.checks[0] != (authzCheck{"preparer-1", "e1", "BANKREC_RECONCILING_ITEM_DECLARE"}) {
		t.Fatalf("authz checks %+v: must be the declare action on the run's own entity", a.checks)
	}
	if s.recLastDeclare.BookRecordID != "jl-9" || s.recLastPrincipal != "preparer-1" {
		t.Fatalf("store got %+v as %q", s.recLastDeclare, s.recLastPrincipal)
	}
}

func TestDeclareReconcilingItem_ReplayIs200(t *testing.T) {
	s := newStubStore()
	s.recReplay = true
	rec := doRequest(recRouter(s, &recordingAuthZ{}), http.MethodPost, "/v1/reconciliation-runs/run-1/reconciling-items", declareBody(), "preparer-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("an idempotent replay must be 200, got %d", rec.Code)
	}
}

func TestDeclareReconcilingItem_RejectsBeforeTheStore(t *testing.T) {
	for name, body := range map[string]domain.DeclareReconcilingItemRequest{
		"no book record": func() domain.DeclareReconcilingItemRequest { b := declareBody(); b.BookRecordID = ""; return b }(),
		"no correlation": func() domain.DeclareReconcilingItemRequest { b := declareBody(); b.CorrelationID = " "; return b }(),
	} {
		t.Run(name, func(t *testing.T) {
			s := newStubStore()
			rec := doRequest(recRouter(s, &recordingAuthZ{}), http.MethodPost, "/v1/reconciliation-runs/run-1/reconciling-items", body, "preparer-1")
			if rec.Code != http.StatusBadRequest || s.recCalls != 0 {
				t.Fatalf("got %d with %d store calls", rec.Code, s.recCalls)
			}
		})
	}
	// An amount in the body is refused outright: the amount comes from the frozen book item.
	s := newStubStore()
	rec := doRawRequest(recRouter(s, &recordingAuthZ{}), http.MethodPost, "/v1/reconciliation-runs/run-1/reconciling-items",
		`{"book_record_id":"jl-9","category":"OUTSTANDING_PAYMENT","expected_clearing_date":"2024-08-20","reason":"r","correlation_id":"c","amount":-1}`,
		"preparer-1", testTenant)
	if rec.Code != http.StatusBadRequest || s.recCalls != 0 {
		t.Fatalf("a caller-supplied amount must be refused: %d, %d store calls", rec.Code, s.recCalls)
	}
}

func TestDecideReconcilingItem_AuthorizesAgainstTheItemsEntity(t *testing.T) {
	s, a := newStubStore(), &recordingAuthZ{}
	rec := doRequest(recRouter(s, a), http.MethodPost, "/v1/reconciling-items/ri-1/approve", nil, "controller-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
	if len(a.checks) != 1 || a.checks[0] != (authzCheck{"controller-1", "e-item", "BANKREC_RECONCILING_ITEM_APPROVE"}) {
		t.Fatalf("authz checks %+v", a.checks)
	}
}

func TestRejectReconcilingItem_NeedsAReason(t *testing.T) {
	s := newStubStore()
	rec := doRequest(recRouter(s, &recordingAuthZ{}), http.MethodPost, "/v1/reconciling-items/ri-1/reject", nil, "controller-1")
	if rec.Code != http.StatusBadRequest || s.recCalls != 0 {
		t.Fatalf("got %d with %d store calls", rec.Code, s.recCalls)
	}
	rec = doRequest(recRouter(s, &recordingAuthZ{}), http.MethodPost, "/v1/reconciling-items/ri-1/reject",
		domain.DecideReconcilingItemRequest{Reason: "no supporting cheque register"}, "controller-1")
	if rec.Code != http.StatusOK || s.recLastReason != "no supporting cheque register" {
		t.Fatalf("got %d, reason %q", rec.Code, s.recLastReason)
	}
}

func TestReconcilingItem_DeniedNeverReachesTheStore(t *testing.T) {
	for _, path := range []string{"/v1/reconciliation-runs/run-1/reconciling-items", "/v1/reconciling-items/ri-1/approve"} {
		s := newStubStore()
		rec := doRequest(recRouter(s, &recordingAuthZ{err: errors.New("denied")}), http.MethodPost, path, declareBody(), "p-1")
		if rec.Code == http.StatusOK || rec.Code == http.StatusCreated || s.recCalls != 0 {
			t.Fatalf("%s: got %d with %d store calls", path, rec.Code, s.recCalls)
		}
	}
}

func TestReconcilingItem_ErrorMapping(t *testing.T) {
	for err, want := range map[error]int{
		domain.ErrReconcilingItemInvalid:           http.StatusBadRequest,
		domain.ErrReconcilingItemNotUnresolved:     http.StatusUnprocessableEntity,
		domain.ErrReconcilingItemExists:            http.StatusConflict,
		domain.ErrReconcilingItemSelfApproval:      http.StatusConflict,
		domain.ErrReconcilingItemInvalidTransition: http.StatusConflict,
		domain.ErrReconcilingItemRunClosed:         http.StatusConflict,
		domain.ErrBookPopulationRequired:           http.StatusConflict,
		domain.ErrRunPopulationNotFrozen:           http.StatusConflict,
	} {
		s := newStubStore()
		s.recErr = err
		rec := doRequest(recRouter(s, &recordingAuthZ{}), http.MethodPost, "/v1/reconciliation-runs/run-1/reconciling-items", declareBody(), "p-1")
		if rec.Code != want {
			t.Errorf("%v: got %d, want %d", err, rec.Code, want)
		}
	}
	s := newStubStore()
	s.recGetErr = domain.ErrReconcilingItemNotFound
	if rec := doRequest(recRouter(s, &recordingAuthZ{}), http.MethodGet, "/v1/reconciling-items/nope", nil, "p-1"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown item: got %d", rec.Code)
	}
}

func TestListBankAccountReconcilingItems_ScopedAndValidated(t *testing.T) {
	s, a := newStubStore(), &recordingAuthZ{}
	r := recRouter(s, a)
	if rec := doRequest(r, http.MethodGet, "/v1/reconciling-items?bank_account_id=b1", nil, "p-1"); rec.Code != http.StatusBadRequest {
		t.Fatalf("legal_entity_id is required: %d", rec.Code)
	}
	if rec := doRequest(r, http.MethodGet, "/v1/reconciling-items?legal_entity_id=e1&bank_account_id=b1&status=OPEN", nil, "p-1"); rec.Code != http.StatusBadRequest {
		t.Fatalf("an unknown status must be refused: %d", rec.Code)
	}
	rec := doRequest(r, http.MethodGet, "/v1/reconciling-items?legal_entity_id=e1&bank_account_id=b1&status=APPROVED", nil, "p-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
	if f := s.recLastFilter; f.LegalEntityID != "e1" || f.BankAccountID != "b1" || f.Status != domain.ReconcilingItemApproved {
		t.Fatalf("filter %+v", f)
	}
	if a.checks[len(a.checks)-1].action != "BANKREC_READ" || a.checks[len(a.checks)-1].entity != "e1" {
		t.Fatalf("reads must check BANKREC_READ on the entity: %+v", a.checks)
	}
}
