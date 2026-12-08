package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.uber.org/zap"

	"zoiko.io/contract-lifecycle-svc/internal/authz"
	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// --- stub store: deviations (mirrors the rules the real store enforces) ---

func (s *stubStore) CreateDeviation(_ context.Context, d *domain.Deviation, a store.Audit) error {
	s.lastAudit = a
	c, ok := s.contracts[d.ContractID]
	if !ok {
		return domain.ErrContractNotFound
	}
	switch c.Status {
	case domain.ContractStatusDraft, domain.ContractStatusReview, domain.ContractStatusApproved:
	default:
		return domain.ErrDeviationContractStatus
	}
	d.DeviationID = "dev-" + string(rune('a'+len(s.deviations[d.ContractID])))
	d.LegalEntityID = c.LegalEntityID
	d.Status = domain.DeviationStatusOpen
	d.RaisedBy = a.ActorID
	d.RaisedAt = time.Now().UTC()
	s.deviations[d.ContractID] = append(s.deviations[d.ContractID], d)
	return nil
}

func (s *stubStore) DecideDeviation(_ context.Context, contractID, deviationID string, decision domain.DeviationDecision, note string, a store.Audit) (*domain.Deviation, error) {
	s.lastAudit = a
	if _, ok := s.contracts[contractID]; !ok {
		return nil, domain.ErrContractNotFound
	}
	for _, d := range s.deviations[contractID] {
		if d.DeviationID != deviationID {
			continue
		}
		switch decision {
		case domain.DeviationDecisionClear, domain.DeviationDecisionReject:
			if d.Status != domain.DeviationStatusOpen {
				return nil, domain.ErrDeviationNotDecidable
			}
			if d.RaisedBy == a.ActorID {
				return nil, domain.ErrDeviationSelfDecision
			}
			if decision == domain.DeviationDecisionClear {
				d.Status = domain.DeviationStatusCleared
			} else {
				d.Status = domain.DeviationStatusRejected
			}
		case domain.DeviationDecisionWithdraw:
			if d.Status != domain.DeviationStatusOpen && d.Status != domain.DeviationStatusRejected {
				return nil, domain.ErrDeviationNotDecidable
			}
			if d.RaisedBy != a.ActorID {
				return nil, domain.ErrDeviationWithdrawNotRaiser
			}
			d.Status = domain.DeviationStatusWithdrawn
		}
		by := a.ActorID
		d.DecidedBy = &by
		if note != "" {
			d.DecisionNote = &note
		}
		return d, nil
	}
	return nil, domain.ErrDeviationNotFound
}

func (s *stubStore) ListDeviations(_ context.Context, contractID string) ([]domain.Deviation, error) {
	var out []domain.Deviation
	for _, d := range s.deviations[contractID] {
		out = append(out, *d)
	}
	return out, nil
}

// --- stub signer-authority client ---

type stubSigner struct {
	err error
	// last records what the gate asked, so a test can pin the evaluated
	// principal, value and currency.
	gotSignatory, gotEntity, gotCurrency string
	gotAmount                            float64
	gotRequireLimit                      bool
	calls                                int
}

func (s *stubSigner) CheckSignerAuthority(_ context.Context, signatoryID, legalEntityID string, amount float64, currency string, requireLimit bool) error {
	s.calls++
	s.gotSignatory, s.gotEntity, s.gotAmount, s.gotCurrency, s.gotRequireLimit = signatoryID, legalEntityID, amount, currency, requireLimit
	return s.err
}

// --- helpers ---

// gateFixture is an APPROVED contract with signature sent: everything but the
// signer and deviation checks passes.
func gateFixture(t *testing.T, signer SignerAuthorityClient) (*stubStore, http.Handler) {
	t.Helper()
	st := newStubStore()
	st.contracts["ctr-001"] = &domain.Contract{
		ContractID: "ctr-001", TenantID: "tenant-test-01", LegalEntityID: "le-001",
		Status: domain.ContractStatusApproved, SignatureStatus: domain.SignatureStatusSent,
		TotalValue: 250000, Currency: "EUR",
	}
	h := New(st, &stubAuthzClient{}, &stubGovernanceLogClient{}, zap.NewNop())
	if signer != nil {
		h.WithSignerAuthority(signer, true)
	}
	return st, newChiRouter(h)
}

func do(router http.Handler, method, path string, body interface{}, principal string) *httptest.ResponseRecorder {
	req := buildRequest(method, path, body)
	if principal != "" {
		req.Header.Set("X-Principal-Id", principal)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

type gateBody struct {
	Code      string                     `json:"code"`
	Readiness *domain.ExecutionReadiness `json:"readiness"`
}

func decodeGate(t *testing.T, w *httptest.ResponseRecorder) gateBody {
	t.Helper()
	var b gateBody
	if err := json.NewDecoder(w.Body).Decode(&b); err != nil {
		t.Fatalf("decode: %v — %s", err, w.Body.String())
	}
	return b
}

func checkStatus(r *domain.ExecutionReadiness, code string) domain.CheckStatus {
	for _, c := range r.Checks {
		if c.Code == code {
			return c.Status
		}
	}
	return ""
}

func execBody() domain.RecordExecutionRequest {
	return domain.RecordExecutionRequest{SignedBy: "Jane Signer", SignatoryPrincipalID: "signer-001"}
}

// --- execution gate ---

func TestRecordExecution_RequiresNamedSignatory(t *testing.T) {
	_, router := gateFixture(t, &stubSigner{})
	w := do(router, http.MethodPost, "/v1/contracts/ctr-001/record-execution",
		domain.RecordExecutionRequest{SignedBy: "Jane Signer"}, "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 without signatory_principal_id, got %d — %s", w.Code, w.Body.String())
	}
	if decodeGate(t, w).Code != "signatory_required" {
		t.Fatalf("expected code signatory_required, got %s", w.Body.String())
	}
}

func TestRecordExecution_EvaluatesTheSignatoryNotTheCaller(t *testing.T) {
	signer := &stubSigner{}
	st, router := gateFixture(t, signer)
	w := do(router, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "recorder-9")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d — %s", w.Code, w.Body.String())
	}
	if signer.gotSignatory != "signer-001" {
		t.Errorf("gate evaluated %q, want the named signatory signer-001", signer.gotSignatory)
	}
	if signer.gotEntity != "le-001" || signer.gotAmount != 250000 || signer.gotCurrency != "EUR" {
		t.Errorf("gate evaluated entity=%q amount=%v currency=%q, want le-001 / 250000 / EUR",
			signer.gotEntity, signer.gotAmount, signer.gotCurrency)
	}
	if !signer.gotRequireLimit {
		t.Error("expected the authority limit to be required")
	}
	if st.lastAudit.ActorID != "recorder-9" {
		t.Errorf("recording actor = %q, want the caller recorder-9", st.lastAudit.ActorID)
	}
}

func TestRecordExecution_SignatoryOverLimit_Returns422AndWritesNothing(t *testing.T) {
	signer := &stubSigner{err: &authz.SignerDeniedError{Basis: "authority_limit:exceeded:upper_limit"}}
	st, router := gateFixture(t, signer)
	w := do(router, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d — %s", w.Code, w.Body.String())
	}
	b := decodeGate(t, w)
	if b.Code != "execution_blocked" || b.Readiness == nil {
		t.Fatalf("expected execution_blocked with a readiness body, got %s", w.Body.String())
	}
	if got := checkStatus(b.Readiness, domain.CheckSignatoryAuthority); got != domain.CheckBlocked {
		t.Errorf("signatory_authority = %q, want BLOCKED", got)
	}
	if st.contracts["ctr-001"].Status != domain.ContractStatusApproved {
		t.Errorf("contract moved to %s despite the refusal", st.contracts["ctr-001"].Status)
	}
}

func TestRecordExecution_AuthzUnavailable_FailsClosedWith503(t *testing.T) {
	_, router := gateFixture(t, &stubSigner{err: authz.ErrAuthzServiceUnavailable})
	w := do(router, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d — %s", w.Code, w.Body.String())
	}
	if decodeGate(t, w).Code != "execution_gate_unavailable" {
		t.Fatalf("expected execution_gate_unavailable, got %s", w.Body.String())
	}
}

func TestRecordExecution_NoSignerConfigured_FailsClosed(t *testing.T) {
	_, router := gateFixture(t, nil)
	w := do(router, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 with no signer-authority checker, got %d — %s", w.Code, w.Body.String())
	}
}

func TestRecordExecution_WrongStatusKeeps409BeforeTheGate(t *testing.T) {
	signer := &stubSigner{}
	st, router := gateFixture(t, signer)
	st.contracts["ctr-001"].Status = domain.ContractStatusReview
	w := do(router, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d — %s", w.Code, w.Body.String())
	}
	if signer.calls != 0 {
		t.Errorf("authorization-svc was asked about a contract that was not even APPROVED (%d calls)", signer.calls)
	}
}

// --- deviations ---

func raise(t *testing.T, router http.Handler, principal string) string {
	t.Helper()
	w := do(router, http.MethodPost, "/v1/contracts/ctr-001/deviations",
		domain.RaiseDeviationRequest{Description: "Uncapped liability", RiskLevel: domain.DeviationRiskHigh}, principal)
	if w.Code != http.StatusCreated {
		t.Fatalf("raise: expected 201, got %d — %s", w.Code, w.Body.String())
	}
	var d domain.Deviation
	_ = json.NewDecoder(w.Body).Decode(&d)
	return d.DeviationID
}

func TestDeviation_OpenBlocksExecutionUntilClearedByAnotherPrincipal(t *testing.T) {
	_, router := gateFixture(t, &stubSigner{})
	devID := raise(t, router, "drafter-1")

	w := do(router, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 with an open deviation, got %d — %s", w.Code, w.Body.String())
	}
	if got := checkStatus(decodeGate(t, w).Readiness, domain.CheckDeviationsCleared); got != domain.CheckBlocked {
		t.Errorf("deviations_cleared = %q, want BLOCKED", got)
	}

	// The raiser cannot clear their own deviation.
	w = do(router, http.MethodPost, "/v1/contracts/ctr-001/deviations/"+devID+"/clear", nil, "drafter-1")
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when the raiser clears, got %d — %s", w.Code, w.Body.String())
	}

	w = do(router, http.MethodPost, "/v1/contracts/ctr-001/deviations/"+devID+"/clear",
		domain.DecideDeviationRequest{Note: "accepted by GC"}, "counsel-2")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 when another principal clears, got %d — %s", w.Code, w.Body.String())
	}

	w = do(router, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 once the deviation is cleared, got %d — %s", w.Code, w.Body.String())
	}
}

func TestDeviation_RejectedStillBlocksUntilWithdrawnByRaiser(t *testing.T) {
	_, router := gateFixture(t, &stubSigner{})
	devID := raise(t, router, "drafter-1")

	if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/deviations/"+devID+"/reject", nil, "counsel-2"); w.Code != http.StatusOK {
		t.Fatalf("reject: expected 200, got %d — %s", w.Code, w.Body.String())
	}
	if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), ""); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected a rejected deviation to keep blocking, got %d — %s", w.Code, w.Body.String())
	}
	// Someone else cannot withdraw it.
	if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/deviations/"+devID+"/withdraw", nil, "counsel-2"); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when a non-raiser withdraws, got %d — %s", w.Code, w.Body.String())
	}
	if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/deviations/"+devID+"/withdraw", nil, "drafter-1"); w.Code != http.StatusOK {
		t.Fatalf("withdraw by raiser: expected 200, got %d — %s", w.Code, w.Body.String())
	}
	if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), ""); w.Code != http.StatusOK {
		t.Fatalf("expected 200 after withdrawal, got %d — %s", w.Code, w.Body.String())
	}
}

func TestDeviation_Decisions_Return404And409(t *testing.T) {
	_, router := gateFixture(t, &stubSigner{})
	if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/deviations/dev-nope/clear", nil, "counsel-2"); w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for an unknown deviation, got %d — %s", w.Code, w.Body.String())
	}
	devID := raise(t, router, "drafter-1")
	if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/deviations/"+devID+"/clear", nil, "counsel-2"); w.Code != http.StatusOK {
		t.Fatalf("clear: expected 200, got %d", w.Code)
	}
	if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/deviations/"+devID+"/clear", nil, "counsel-3"); w.Code != http.StatusConflict {
		t.Fatalf("expected 409 clearing an already-cleared deviation, got %d — %s", w.Code, w.Body.String())
	}
}

func TestDeviation_Raise_Validation(t *testing.T) {
	st, router := gateFixture(t, &stubSigner{})
	if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/deviations", domain.RaiseDeviationRequest{}, ""); w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 without a description, got %d", w.Code)
	}
	if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/deviations",
		domain.RaiseDeviationRequest{Description: "x", RiskLevel: "EXTREME"}, ""); w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for an unknown risk level, got %d", w.Code)
	}
	if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/deviations",
		domain.RaiseDeviationRequest{Description: "x", RaisedBy: "someone-else"}, ""); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 actor_mismatch, got %d", w.Code)
	}
	st.contracts["ctr-001"].Status = domain.ContractStatusEffective
	if w := do(router, http.MethodPost, "/v1/contracts/ctr-001/deviations",
		domain.RaiseDeviationRequest{Description: "x"}, ""); w.Code != http.StatusConflict {
		t.Fatalf("expected 409 raising against an executed contract, got %d — %s", w.Code, w.Body.String())
	}
}

func TestDeviation_AuthzDeny_Returns403(t *testing.T) {
	st := newStubStore()
	st.contracts["ctr-001"] = &domain.Contract{ContractID: "ctr-001", LegalEntityID: "le-001", Status: domain.ContractStatusDraft}
	router := newChiRouter(New(st, &stubAuthzClient{deny: true}, &stubGovernanceLogClient{}, zap.NewNop()))
	w := do(router, http.MethodPost, "/v1/contracts/ctr-001/deviations", domain.RaiseDeviationRequest{Description: "x"}, "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d — %s", w.Code, w.Body.String())
	}
	if len(st.deviations["ctr-001"]) != 0 {
		t.Fatal("deviation was recorded despite the denial")
	}
}

func TestDeviations_List(t *testing.T) {
	_, router := gateFixture(t, &stubSigner{})
	raise(t, router, "drafter-1")
	w := do(router, http.MethodGet, "/v1/contracts/ctr-001/deviations", nil, "")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var body struct {
		Deviations []domain.Deviation `json:"deviations"`
		Total      int                `json:"total"`
	}
	_ = json.NewDecoder(w.Body).Decode(&body)
	if body.Total != 1 || len(body.Deviations) != 1 {
		t.Fatalf("expected one deviation, got %+v", body)
	}
}

// --- readiness ---

func TestExecutionReadiness_ReportsEveryBlockerAtOnce(t *testing.T) {
	st, router := gateFixture(t, &stubSigner{err: &authz.SignerDeniedError{Basis: "no_grant"}})
	st.contracts["ctr-001"].SignatureStatus = domain.SignatureStatusNotRequested
	raise(t, router, "drafter-1")

	w := do(router, http.MethodGet, "/v1/contracts/ctr-001/execution-readiness?signatory_principal_id=signer-001", nil, "")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d — %s", w.Code, w.Body.String())
	}
	var r domain.ExecutionReadiness
	_ = json.NewDecoder(w.Body).Decode(&r)
	if r.Ready {
		t.Fatal("expected not ready")
	}
	want := map[string]domain.CheckStatus{
		domain.CheckContractApproved:   domain.CheckPass,
		domain.CheckSignatureSent:      domain.CheckBlocked,
		domain.CheckDeviationsCleared:  domain.CheckBlocked,
		domain.CheckSignatoryAuthority: domain.CheckBlocked,
	}
	for code, status := range want {
		if got := checkStatus(&r, code); got != status {
			t.Errorf("%s = %q, want %q", code, got, status)
		}
	}
}

func TestExecutionReadiness_ReadyWhenEverythingPasses(t *testing.T) {
	_, router := gateFixture(t, &stubSigner{})
	w := do(router, http.MethodGet, "/v1/contracts/ctr-001/execution-readiness?signatory_principal_id=signer-001", nil, "")
	var r domain.ExecutionReadiness
	_ = json.NewDecoder(w.Body).Decode(&r)
	if !r.Ready {
		t.Fatalf("expected ready, got %+v", r)
	}
}

func TestExecutionReadiness_WithoutSignatory_IsNotEvaluatedAndNotReady(t *testing.T) {
	signer := &stubSigner{}
	_, router := gateFixture(t, signer)
	w := do(router, http.MethodGet, "/v1/contracts/ctr-001/execution-readiness", nil, "")
	var r domain.ExecutionReadiness
	_ = json.NewDecoder(w.Body).Decode(&r)
	if r.Ready {
		t.Fatal("a gate with no signatory must not be ready")
	}
	if got := checkStatus(&r, domain.CheckSignatoryAuthority); got != domain.CheckNotEvaluated {
		t.Errorf("signatory_authority = %q, want NOT_EVALUATED", got)
	}
	if signer.calls != 0 {
		t.Errorf("authorization-svc was asked with no signatory named (%d calls)", signer.calls)
	}
}

func TestExecutionReadiness_RequiresPrincipalAndKnownContract(t *testing.T) {
	_, router := gateFixture(t, &stubSigner{})
	req := buildRequest(http.MethodGet, "/v1/contracts/ctr-001/execution-readiness", nil)
	req.Header.Del("X-Principal-Id")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without a principal, got %d", w.Code)
	}
	if w := do(router, http.MethodGet, "/v1/contracts/ctr-404/execution-readiness", nil, ""); w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}
