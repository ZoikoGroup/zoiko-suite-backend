package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/payroll-run-svc/internal/domain"
)

var apHash = strings.Repeat("ab", 32)

type apStore struct {
	run      *domain.PayrollRun
	state    domain.RunApprovals
	recorded []domain.RunApprovalReceipt
	events   []domain.OutboxEvent
}

func (s *apStore) GetPayrollRun(context.Context, string) (*domain.PayrollRun, error) {
	if s.run == nil {
		return nil, domain.ErrPayrollRunNotFound
	}
	return s.run, nil
}
func (s *apStore) GetRunApprovals(context.Context, string) (*domain.RunApprovals, error) {
	a := s.state
	a.Receipts = append([]domain.RunApprovalReceipt{}, s.recorded...)
	a.Summarize()
	return &a, nil
}
func (s *apStore) FindRunApprovalByKey(_ context.Context, _, key string) (*domain.RunApprovalReceipt, error) {
	for i := range s.recorded {
		if s.recorded[i].IdempotencyKey == key {
			return &s.recorded[i], nil
		}
	}
	return nil, nil
}
func (s *apStore) RecordRunApproval(_ context.Context, rc domain.RunApprovalReceipt, ev func(domain.RunApprovalReceipt, *domain.RunApprovals) (domain.OutboxEvent, error)) (*domain.RunApprovalReceipt, *domain.RunApprovals, bool, error) {
	rc.CalculationVersion = s.state.CalculationVersion
	s.recorded = append(s.recorded, rc)
	a, _ := s.GetRunApprovals(context.Background(), rc.RunID)
	e, err := ev(rc, a)
	if err != nil {
		return nil, nil, false, err
	}
	s.events = append(s.events, e)
	return &rc, a, false, nil
}

type apSigner struct {
	outcome string
	got     []SignerCheck
	who     []string
}

func (s *apSigner) DecideSigner(_ context.Context, principal, _ string, c SignerCheck) (*SignerDecision, error) {
	s.got = append(s.got, c)
	s.who = append(s.who, principal)
	codes := []string{}
	if s.outcome == "DENIED" {
		codes = []string{"NO_AUTHORITY_LIMIT_CONFIGURED"}
	}
	return &SignerDecision{Outcome: s.outcome, Basis: "rbac:role=PAYROLL_PAYMENT_APPROVER", AccessDecisionID: "dec-1", PolicySetVersion: "cfg.1", ReasonCodes: codes}, nil
}

func apFixture() *apStore {
	cur := "GBP"
	return &apStore{
		run:   &domain.PayrollRun{RunID: rdRunID, LegalEntityID: "le1", Status: domain.PayrollRunStatusCalculated, TotalNetPay: 3094, PaymentCurrency: &cur},
		state: domain.RunApprovals{RunID: rdRunID, Status: "CALCULATED", CalculationVersion: 1, CalculationHash: apHash, Required: 2, InitiatedBy: "maker", CalculatedBy: "calc"},
	}
}

func apDo(t *testing.T, st *apStore, sg *apSigner, principal, key string, body any) *httptest.ResponseRecorder {
	t.Helper()
	r := chi.NewRouter()
	RegisterRunApprovalRoutes(r, NewRunApproval(st, rdAuthz{}, sg, zap.NewNop()))
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/v1/payroll/runs/"+rdRunID+"/approval", bytes.NewReader(raw))
	if principal != "" {
		req.Header.Set("X-Principal-Id", principal)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	req.Header.Set("X-Tenant-Id", "t1")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func approve(hash string) map[string]any {
	return map[string]any{"decision": "APPROVE", "expected_calculation_hash": hash, "reason": "checked against the register"}
}

func code(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	s, _ := m["error_code"].(string)
	return s
}

func TestRunApproval_Guards(t *testing.T) {
	st, sg := apFixture(), &apSigner{outcome: "GRANTED"}
	if rec := apDo(t, st, sg, "", "k1", approve(apHash)); rec.Code != 401 {
		t.Errorf("no principal: %d", rec.Code)
	}
	if rec := apDo(t, st, sg, "signer", "", approve(apHash)); rec.Code != 400 {
		t.Errorf("no idempotency key: %d", rec.Code)
	}
	if rec := apDo(t, st, sg, "signer", "k1", map[string]any{"decision": "APPROVE", "expected_calculation_hash": apHash, "reason": "x", "extra": 1}); rec.Code != 400 {
		t.Errorf("unknown field: %d", rec.Code)
	}
	if rec := apDo(t, st, sg, "signer", "k1", approve(strings.Repeat("cd", 32))); rec.Code != 409 || code(t, rec) != "STALE_CALCULATION_SNAPSHOT" {
		t.Errorf("stale snapshot: %d %s", rec.Code, rec.Body)
	}
	if len(sg.got) != 0 {
		t.Error("nothing is decided before the request is valid and current")
	}
}

// AT-13: the maker cannot be the checker, whether they initiated or calculated the run.
func TestRunApproval_MakerCheckerConflictFailsServerSide(t *testing.T) {
	for _, who := range []string{"maker", "calc"} {
		st, sg := apFixture(), &apSigner{outcome: "GRANTED"}
		rec := apDo(t, st, sg, who, "k-"+who, approve(apHash))
		if rec.Code != 403 || code(t, rec) != "MAKER_CHECKER_CONFLICT" || len(st.recorded) != 0 {
			t.Errorf("%s signed their own run: %d %s", who, rec.Code, rec.Body)
		}
	}
}

// AT-12: without an authorized signer (no limit configured, no grant) approval is blocked.
func TestRunApproval_MissingAuthorizedSignerBlocks(t *testing.T) {
	st, sg := apFixture(), &apSigner{outcome: "DENIED"}
	rec := apDo(t, st, sg, "signer", "k1", approve(apHash))
	if rec.Code != 403 || code(t, rec) != "SIGNER_NOT_AUTHORIZED" || len(st.recorded) != 0 {
		t.Fatalf("denied signer recorded: %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "NO_AUTHORITY_LIMIT_CONFIGURED") {
		t.Error("the refusal must say why")
	}
	st2, sg2 := apFixture(), &apSigner{outcome: "STEP_UP"}
	if rec := apDo(t, st2, sg2, "signer", "k1", approve(apHash)); rec.Code != 403 || code(t, rec) != "STEP_UP_REQUIRED" {
		t.Errorf("step-up: %d %s", rec.Code, rec.Body)
	}
}

func TestRunApproval_RecordsAReceiptBoundToTheSnapshot(t *testing.T) {
	st, sg := apFixture(), &apSigner{outcome: "GRANTED"}
	rec := apDo(t, st, sg, "signer", "k1", approve(apHash))
	if rec.Code != 201 {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	c := sg.got[0]
	if c.Action != domain.ActionRunApprove || c.Amount != "3094.00" || c.Currency != "GBP" || c.ResourceOwner != "calc" || c.PreparerID != "calc" || c.RequestorID != "maker" {
		t.Errorf("signer check: %+v", c)
	}
	r := st.recorded[0]
	if r.CalculationHash != apHash || r.ApproverID != "signer" || r.AccessDecisionID != "dec-1" || r.AmountBasis != domain.ApprovalAmountBasisNet {
		t.Errorf("receipt: %+v", r)
	}
	if len(st.events) != 1 || st.events[0].EventType != domain.EventRunApprovalRecorded || st.events[0].ObjectID != rdRunID {
		t.Errorf("event: %+v", st.events)
	}
	var out approvalResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Approvals.Collected != 1 || out.Approvals.Complete {
		t.Errorf("one of two signers: %+v", out.Approvals)
	}
}

// AT-14: replaying the command with the same idempotency key does not add a signature.
func TestRunApproval_ReplayDoesNotDuplicateSignatures(t *testing.T) {
	st, sg := apFixture(), &apSigner{outcome: "GRANTED"}
	if rec := apDo(t, st, sg, "signer", "k1", approve(apHash)); rec.Code != 201 {
		t.Fatalf("first: %d", rec.Code)
	}
	rec := apDo(t, st, sg, "signer", "k1", approve(apHash))
	if rec.Code != 200 || len(st.recorded) != 1 || len(sg.got) != 1 {
		t.Fatalf("replay: %d recorded=%d decisions=%d", rec.Code, len(st.recorded), len(sg.got))
	}
	var out approvalResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if !out.Replayed || out.Receipt.ReceiptID != st.recorded[0].ReceiptID {
		t.Errorf("replay must return the original receipt: %+v", out)
	}
	other := approve(apHash)
	other["reason"] = "something else"
	if rec := apDo(t, st, sg, "signer", "k1", other); rec.Code != 409 || code(t, rec) != "IDEMPOTENCY_KEY_REUSED" {
		t.Errorf("same key, different request: %d %s", rec.Code, rec.Body)
	}
}

func TestRunApproval_OnlyACalculatedRunAwaitsApproval(t *testing.T) {
	st, sg := apFixture(), &apSigner{outcome: "GRANTED"}
	st.state.Status = "COMPLETED"
	if rec := apDo(t, st, sg, "signer", "k1", approve(apHash)); rec.Code != 409 || code(t, rec) != "INVALID_STATE" {
		t.Errorf("completed run: %d %s", rec.Code, rec.Body)
	}
	st2 := apFixture()
	st2.run.PaymentCurrency = nil
	if rec := apDo(t, st2, sg, "signer", "k1", approve(apHash)); rec.Code != 422 {
		t.Errorf("no currency: %d", rec.Code)
	}
}
