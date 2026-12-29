package handler_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5/middleware"

	"zoiko.io/contract/banking"
	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
	"zoiko.io/treasury-svc/internal/problem"
)

type tr18bProblem struct {
	Type          string `json:"type"`
	Title         string `json:"title"`
	Status        int    `json:"status"`
	Detail        string `json:"detail"`
	Instance      string `json:"instance"`
	Code          string `json:"code"`
	Error         string `json:"error"`
	Message       string `json:"message"`
	RequestID     string `json:"request_id"`
	CorrelationID string `json:"correlation_id"`
	Retryable     bool   `json:"retryable"`
}

// tr18bServe runs a request through the routes the way cmd/server wires them:
// chi's RequestID outside, problem.Capture innermost.
func tr18bServe(t *testing.T, routes http.Handler, method, path, principal string) (*httptest.ResponseRecorder, tr18bProblem) {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Request-Id", "req-tr18b")
	req.Header.Set("X-Correlation-ID", "corr-tr18b")
	if principal != "" {
		req.Header.Set("X-Principal-Id", principal)
	}
	rr := httptest.NewRecorder()
	middleware.RequestID(problem.Capture(routes)).ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	var p tr18bProblem
	if err := json.Unmarshal(rr.Body.Bytes(), &p); err != nil {
		t.Fatalf("not JSON: %s", rr.Body.String())
	}
	if ct := rr.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("Content-Type %q: %s", ct, rr.Body.String())
	}
	if p.Status != rr.Code || p.Code == "" || p.Error != p.Code || p.Message != "" ||
		p.RequestID != "req-tr18b" || p.CorrelationID != "corr-tr18b" || p.Instance != "urn:zoikosuite:problem:req-tr18b" {
		t.Fatalf("not a complete §12 problem: %d %s", rr.Code, rr.Body.String())
	}
	return rr, p
}

// TR-18b (B52): a §4 condition answers with the Banking type; the code, the
// status and nothing being sent are unchanged.
func TestTR18b_ATreasuryRefusalIsABankingProblem(t *testing.T) {
	s := newMockStore()
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{
		TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferApproved,
		Amount: "100", CurrencyCode: "USD", MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1",
	})
	s.liquidityErr = fmt.Errorf("%w: the latest balance is old", domain.ErrCashSourceStale)
	clients := &capturingTransferClients{}
	rr, p := tr18bServe(t, newTransferRouter(s, &mockAuthz{allowed: true}, clients), http.MethodPost, "/v1/treasury/transfers/t1/execute", "executor-1")
	if rr.Code != http.StatusPreconditionFailed || p.Code != "cash_source_stale" ||
		p.Type != banking.ProblemCashSourceStale.URI() || p.Title != banking.ProblemCashSourceStale.Title() ||
		p.Detail == "" || p.Retryable || clients.lastFingerprint != "" {
		t.Fatalf("%d %+v", rr.Code, p)
	}
}

// Any other refusal keeps its code's own type; an outage is retryable.
func TestTR18b_OtherRefusalsKeepTheirOwnType(t *testing.T) {
	s := newMockStore()
	routes := newTransferRouter(s, &mockAuthz{allowed: true}, &capturingTransferClients{})

	rr, p := tr18bServe(t, routes, http.MethodGet, "/v1/treasury/transfers/missing", "reader-1")
	if rr.Code != http.StatusNotFound || p.Code != "transfer_not_found" ||
		p.Type != "https://api.zoikosuite.com/problems/transfer-not-found" || p.Title != "Not Found" {
		t.Fatalf("%d %+v", rr.Code, p)
	}

	rr, p = tr18bServe(t, routes, http.MethodGet, "/v1/treasury/transfers/missing", "")
	if rr.Code != http.StatusUnauthorized || p.Code != "identity_missing" || p.Retryable {
		t.Fatalf("%d %+v", rr.Code, p)
	}

	rr, p = tr18bServe(t, newTransferRouter(s, &mockAuthz{err: domain.ErrAuthzServiceUnavailable}, &capturingTransferClients{}),
		http.MethodGet, "/v1/treasury/transfers?legal_entity_id=ent-src", "reader-1")
	if rr.Code != http.StatusServiceUnavailable || p.Code != "authz_unavailable" || !p.Retryable {
		t.Fatalf("%d %+v", rr.Code, p)
	}
}

// A refusal whose code's own type would differ from its §4 type: the §4 type
// wins (protected fields changed after approval is TREASURY_AUTH_INVALIDATED).
func TestTR18b_TheSection4TypeReplacesTheCodesOwn(t *testing.T) {
	s := newMockStore()
	s.transferErr = domain.ErrTransferHashMismatch
	routes := newTransferRouter(s, &mockAuthz{allowed: true}, &capturingTransferClients{})
	req := httptest.NewRequest(http.MethodPost, "/v1/treasury/transfers", strings.NewReader(`{"source_bank_account_id":"acct-src-t1",
		"target_bank_account_id":"acct-tgt-t1","amount":"10","currency_code":"USD","correlation_id":"tr18b","value_date":"2099-12-31","purpose":"test"}`))
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "maker-1")
	withAccounts(s, &domain.TreasuryTransfer{TransferID: "t1", TenantID: "tenant-abc"})
	rr := httptest.NewRecorder()
	problem.Capture(routes).ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	var p tr18bProblem
	_ = json.Unmarshal(rr.Body.Bytes(), &p)
	if rr.Code != http.StatusConflict || p.Code != "protected_fields_changed" || p.Error != p.Code ||
		p.Type != "https://api.zoikosuite.com/problems/treasury-auth-invalidated" ||
		p.Title != banking.ProblemTreasuryAuthInvalidated.Title() {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
}

// A step-up refusal keeps the members the console needs to start one.
func TestTR18b_AStepUpRefusalKeepsItsDecision(t *testing.T) {
	rr := tr14Read(t, tr14Store(), &mockAuthz{allowed: true, stepUp: true}, &tr14Vault{}, tr14Headers)
	var body struct {
		Code             string   `json:"code"`
		Error            string   `json:"error"`
		Detail           string   `json:"detail"`
		ReasonCodes      []string `json:"reason_codes"`
		AccessDecisionID string   `json:"access_decision_id"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	if rr.Code != http.StatusForbidden || rr.Header().Get("Content-Type") != "application/problem+json" ||
		body.Code != "step_up_required" || body.Error != body.Code || body.Detail == "" ||
		len(body.ReasonCodes) != 1 || body.ReasonCodes[0] != "STEP_UP_REQUIRED" || body.AccessDecisionID != "dec-step-up" {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
}
