package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/payroll-run-svc/internal/domain"
	"zoiko.io/payroll-run-svc/internal/store"
)

const rdRunID = "11111111-1111-1111-1111-111111111111"

type rdStore struct {
	run    *domain.PayrollRun
	refs   []domain.PayrollRunRef
	instrs []domain.PaymentInstruction
	gate   *domain.CloseGate
	gotRef store.RunRefFilter
}

func (s *rdStore) GetPayrollRun(context.Context, string) (*domain.PayrollRun, error) {
	if s.run == nil {
		return nil, domain.ErrPayrollRunNotFound
	}
	return s.run, nil
}
func (s *rdStore) ListPayrollRunRefs(_ context.Context, f store.RunRefFilter) ([]domain.PayrollRunRef, error) {
	s.gotRef = f
	return s.refs, nil
}
func (s *rdStore) ListPaymentInstructions(context.Context, store.InstructionFilter) ([]domain.PaymentInstruction, error) {
	return s.instrs, nil
}
func (s *rdStore) CloseGateFor(context.Context, string, string) (*domain.CloseGate, error) {
	return s.gate, nil
}

type rdAuthz struct{ deny map[string]bool }

func (a rdAuthz) CheckAllowed(_ context.Context, _, _, action string) error {
	if a.deny[action] {
		return domain.ErrAuthorizationDenied
	}
	return nil
}

func rdGet(t *testing.T, st *rdStore, az rdAuthz, principal string) (int, PaymentReadiness) {
	t.Helper()
	r := chi.NewRouter()
	RegisterReadinessRoutes(r, NewReadiness(st, az, zap.NewNop()))
	req := httptest.NewRequest(http.MethodGet, "/v1/payroll/wfp/payment-readiness/"+rdRunID, nil)
	if principal != "" {
		req.Header.Set("X-Principal-Id", principal)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	var out PaymentReadiness
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func rdRun() *domain.PayrollRun {
	return &domain.PayrollRun{RunID: rdRunID, LegalEntityID: "le1", Status: domain.PayrollRunStatusCompleted}
}

func sp(s string) *string { return &s }

func TestReadiness_NotPromoted(t *testing.T) {
	st := &rdStore{run: rdRun()}
	code, out := rdGet(t, st, rdAuthz{}, "p1")
	if code != 200 || out.Promoted || out.Instructions != nil {
		t.Fatalf("code=%d out=%+v", code, out)
	}
	if st.gotRef.PayrollRunID != rdRunID {
		t.Errorf("run-refs must be looked up by payroll_run_id, got %+v", st.gotRef)
	}
	if out.CloseGateNote == "" {
		t.Error("an unpromoted run must say why there is no close gate")
	}
}

func TestReadiness_Summary(t *testing.T) {
	st := &rdStore{
		run:  rdRun(),
		refs: []domain.PayrollRunRef{{RunRefID: "rr1", LegalEntityID: "le1", PayrollPeriodID: "2026-11", AcceptanceState: domain.AcceptanceAccepted}},
		instrs: []domain.PaymentInstruction{
			{State: domain.PayValidated, Amount: "100.5000", Currency: "GBP", RequiredSignatures: 2, SignaturesCollected: 1},
			{State: domain.PayHandedOff, Amount: "200.2500", Currency: "GBP", BankingStatus: sp("SUBMITTED")},
			{State: domain.PaySubmitted, Amount: "50.0000", Currency: "USD", BankingStatus: sp("PENDING_UNKNOWN")},
			{State: domain.PayCancelled, Amount: "999.0000", Currency: "GBP"},
		},
		gate: &domain.CloseGate{Open: false, Blockers: []domain.GateBlocker{{Code: domain.GateNoReconRun}}},
	}
	code, out := rdGet(t, st, rdAuthz{}, "p1")
	if code != 200 || !out.Promoted || out.Instructions == nil {
		t.Fatalf("code=%d out=%+v", code, out)
	}
	i := out.Instructions
	if i.Total != 4 || i.ApprovalsMissing != 1 {
		t.Errorf("total=%d approvalsMissing=%d", i.Total, i.ApprovalsMissing)
	}
	if i.BankingByStatus["SUBMITTED"] != 1 || i.BankingByStatus["PENDING_UNKNOWN"] != 1 {
		t.Errorf("banking statuses: %+v", i.BankingByStatus)
	}
	if len(i.ByCurrency) != 2 || i.ByCurrency[0].Currency != "GBP" || i.ByCurrency[0].Amount != "300.7500" || i.ByCurrency[0].InstructionCount != 2 {
		t.Errorf("per-currency totals must exclude cancelled and never mix currencies: %+v", i.ByCurrency)
	}
	if i.ByCurrency[1].Currency != "USD" || i.ByCurrency[1].Amount != "50.0000" {
		t.Errorf("USD total: %+v", i.ByCurrency[1])
	}
	if out.CloseGate == nil || out.CloseGate.Open {
		t.Errorf("close gate: %+v", out.CloseGate)
	}
}

func TestReadiness_Authorization(t *testing.T) {
	st := &rdStore{run: rdRun(), refs: []domain.PayrollRunRef{{RunRefID: "rr1", LegalEntityID: "le1", PayrollPeriodID: "p", AcceptanceState: domain.AcceptanceAccepted}}, gate: &domain.CloseGate{}}
	if code, _ := rdGet(t, st, rdAuthz{}, ""); code != 401 {
		t.Errorf("no principal: %d", code)
	}
	if code, _ := rdGet(t, st, rdAuthz{deny: map[string]bool{actionPayView: true}}, "p1"); code != 403 {
		t.Errorf("payment view denied: %d", code)
	}
	code, out := rdGet(t, st, rdAuthz{deny: map[string]bool{actionGateView: true}}, "p1")
	if code != 200 || out.CloseGate != nil || out.CloseGateNote == "" {
		t.Errorf("gate view denied must hide the gate and say so: %d %+v", code, out)
	}
	if code, _ := rdGet(t, &rdStore{}, rdAuthz{}, "p1"); code != 404 {
		t.Errorf("unknown run: %d", code)
	}
}

func TestChooseRunRef_PrefersAcceptedElseLatest(t *testing.T) {
	refs := []domain.PayrollRunRef{
		{RunRefID: "a", AcceptanceState: domain.AcceptanceSuperseded, SourceRunVersion: 1},
		{RunRefID: "b", AcceptanceState: domain.AcceptanceRejected, SourceRunVersion: 2},
	}
	if r := chooseRunRef(refs); r == nil || r.RunRefID != "b" {
		t.Errorf("latest: %+v", r)
	}
	refs = append(refs, domain.PayrollRunRef{RunRefID: "c", AcceptanceState: domain.AcceptanceAccepted, SourceRunVersion: 1})
	if r := chooseRunRef(refs); r.RunRefID != "c" {
		t.Errorf("accepted: %+v", r)
	}
	if chooseRunRef(nil) != nil {
		t.Error("none")
	}
}
