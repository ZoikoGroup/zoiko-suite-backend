package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/banking-connector-svc/internal/authz"
	"zoiko.io/banking-connector-svc/internal/clients"
	"zoiko.io/banking-connector-svc/internal/domain"
	"zoiko.io/banking-connector-svc/internal/middleware"
	"zoiko.io/banking-connector-svc/internal/store"
	"zoiko.io/contract/banking"
	"zoiko.io/identity-envelope/apicontract"
)

// TR-18b2b (B18): every refusal is an RFC 9457 problem document, and a
// command on a REVOKED connection carries the Banking §4 CONNECTION_REVOKED
// type.

// problemRouter mounts the BNK-02 routes behind the request-id and capture
// middlewares, as cmd/server does.
func problemRouter(t *testing.T, bnk store.BNK02Store, accounts clients.BankAccountClient) (http.Handler, *store.MemoryStore) {
	t.Helper()
	mem := store.NewMemoryStore()
	h := New(mem, authz.NewClient(newGrantingAuthzServer(t).URL), zap.NewNop())
	r := chi.NewRouter()
	r.Use(middleware.TenantContext)
	r.Use(apicontract.CaptureRequest)
	RegisterBNK02Routes(r, h, bnk, accounts, &fakeVault{})
	return apicontract.RequestID(r), mem
}

func sendProblem(t *testing.T, h http.Handler, method, path string, body any, principal bool) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-ID", "tenant-bnk02-handler")
	if principal {
		req.Header.Set("X-Principal-Id", "ops-1")
	}
	req.Header.Set("X-Request-Id", "req-18b2b-0001")
	req.Header.Set("X-Correlation-ID", "corr-18b2b")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// asProblem checks the §12 members every refusal carries and returns the body.
func asProblem(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	if rec.Code != status || rec.Header().Get("Content-Type") != "application/problem+json" {
		t.Fatalf("want %d problem+json, got %d %q: %s", status, rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	if body["code"] != code || body["error"] != code || body["status"] != float64(status) ||
		body["request_id"] != "req-18b2b-0001" || body["correlation_id"] != "corr-18b2b" ||
		body["instance"] != "urn:zoikosuite:problem:req-18b2b-0001" {
		t.Fatalf("want code %s with the request's ids: %v", code, body)
	}
	if rec.Header().Get("X-Request-Id") != "req-18b2b-0001" {
		t.Fatalf("X-Request-Id = %q", rec.Header().Get("X-Request-Id"))
	}
	return body
}

var lifecycleCommands = []string{
	"complete-authorization", "activate", "refresh", "trigger-reconsent", "reconsent",
	"suspend", "revoke", "reconnect", "rotate-credential",
}

func credentialBody() map[string]any {
	future := time.Now().Add(time.Hour)
	return map[string]any{
		"token_lease_ref": "lease-new", "token_expires_at": future,
		"new_token_lease_ref": "lease-new", "new_token_expires_at": future, "reason": "r",
	}
}

// Every lifecycle command on a REVOKED connection: CONNECTION_REVOKED, and the
// store is never reached.
func TestTR18b2b_EveryCommandOnARevokedConnectionIsConnectionRevoked(t *testing.T) {
	for _, cmd := range lifecycleCommands {
		bnk := &fakeBNK02Store{}
		h, mem := problemRouter(t, bnk, &fakeBankAccounts{})
		conn := &domain.BankConnection{LegalEntityID: "le-r", Status: domain.ConnStatusRevoked}
		seedHandlerConnection(t, mem, conn)

		rec := sendProblem(t, h, http.MethodPost, "/v1/banking/connections/"+conn.ConnectionID+"/"+cmd, credentialBody(), true)
		body := asProblem(t, rec, http.StatusConflict, "connection_revoked")
		if body["type"] != banking.ProblemConnectionRevoked.URI() || body["title"] != banking.ProblemConnectionRevoked.Title() {
			t.Errorf("%s: %v", cmd, body)
		}
		if bnk.completeCalled || bnk.activateCalled || bnk.suspendCalled || bnk.reconnectCalled {
			t.Errorf("%s reached the store", cmd)
		}
	}
}

// A connection that is merely in the wrong lifecycle step is not "revoked".
func TestTR18b2b_AWrongStepIsAnInvalidTransition(t *testing.T) {
	wrong := map[string]string{
		"complete-authorization": domain.ConnStatusActive,
		"activate":               domain.ConnStatusRequested,
		"refresh":                domain.ConnStatusRequested,
		"trigger-reconsent":      domain.ConnStatusRequested,
		"suspend":                domain.ConnStatusSuspended,
		"reconnect":              domain.ConnStatusActive,
		"rotate-credential":      domain.ConnStatusReconsentRequired,
	}
	for cmd, status := range wrong {
		h, mem := problemRouter(t, &fakeBNK02Store{}, &fakeBankAccounts{})
		conn := &domain.BankConnection{LegalEntityID: "le-w", Status: status}
		seedHandlerConnection(t, mem, conn)
		rec := sendProblem(t, h, http.MethodPost, "/v1/banking/connections/"+conn.ConnectionID+"/"+cmd, credentialBody(), true)
		body := asProblem(t, rec, http.StatusConflict, "invalid_transition")
		if d, _ := body["detail"].(string); body["type"] != "https://api.zoikosuite.com/problems/invalid-transition" || !strings.HasPrefix(d, "bank connection is not") {
			t.Errorf("%s from %s: %v", cmd, status, body)
		}
	}
}

// writeError's split: a code stays the code with no detail; a sentence is the
// detail under the status's code.
func TestTR18b2b_WriteErrorSplitsCodeFromSentence(t *testing.T) {
	rec := httptest.NewRecorder()
	writeError(rec, http.StatusUnauthorized, "missing_tenant_scope")
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if _, has := body["detail"]; has || body["code"] != "missing_tenant_scope" || body["error"] != "missing_tenant_scope" {
		t.Errorf("a code is not a detail: %v", body)
	}

	rec = httptest.NewRecorder()
	writeError(rec, http.StatusInternalServerError, "failed to list statements")
	body = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["detail"] != "failed to list statements" || body["code"] != "internal_error" || body["error"] != "internal_error" {
		t.Errorf("a sentence is the detail: %v", body)
	}
}

// suspendErrStore answers the suspend CAS with err, as the store does when the
// connection changed between the handler's read and its write.
type suspendErrStore struct {
	fakeBNK02Store
	err error
}

func (s *suspendErrStore) SuspendConnection(_ context.Context, _ domain.SuspendConnectionParams) (*domain.BankConnection, error) {
	return nil, s.err
}

func TestTR18b2b_TheStoresReasonDecidesTheProblem(t *testing.T) {
	for _, c := range []struct {
		err    error
		status int
		code   string
		typ    string
	}{
		{domain.ErrConnectionRevoked, http.StatusConflict, "connection_revoked", banking.ProblemConnectionRevoked.URI()},
		{domain.ErrInvalidConnectionTransition, http.StatusConflict, "invalid_transition", "https://api.zoikosuite.com/problems/invalid-transition"},
		{domain.ErrConnectionNotFound, http.StatusNotFound, "connection_not_found", "https://api.zoikosuite.com/problems/connection-not-found"},
		{errors.New("db down"), http.StatusInternalServerError, "internal_error", "https://api.zoikosuite.com/problems/internal-error"},
	} {
		h, mem := problemRouter(t, &suspendErrStore{err: c.err}, &fakeBankAccounts{})
		conn := &domain.BankConnection{LegalEntityID: "le-s", Status: domain.ConnStatusActive}
		seedHandlerConnection(t, mem, conn)
		rec := sendProblem(t, h, http.MethodPost, "/v1/banking/connections/"+conn.ConnectionID+"/suspend", map[string]any{"reason": "r"}, true)
		if body := asProblem(t, rec, c.status, c.code); body["type"] != c.typ {
			t.Errorf("%v: %v", c.err, body)
		}
	}
}

// BNK-01 verification: an account treasury-svc cannot vouch for is
// BANK_ACCOUNT_UNVERIFIED; another entity's account keeps its own type.
func TestTR18b2b_BankAccountRefusals(t *testing.T) {
	body := map[string]any{"legal_entity_id": "le-a", "bank_account_id": "acct-1", "bank_name": "Bank", "correlation_id": "corr-a"}

	h, _ := problemRouter(t, &fakeBNK02Store{}, &fakeBankAccounts{err: clients.ErrBankAccountUnavailable})
	p := asProblem(t, sendProblem(t, h, http.MethodPost, "/v1/banking/connections/request", body, true),
		http.StatusFailedDependency, "bank_account_unverified")
	if p["type"] != banking.ProblemBankAccountUnverified.URI() || p["title"] != banking.ProblemBankAccountUnverified.Title() {
		t.Errorf("%v", p)
	}

	bnk := &fakeBNK02Store{}
	h, _ = problemRouter(t, bnk, &fakeBankAccounts{ref: &clients.BankAccountRef{
		BankAccountID: "acct-1", TenantID: "tenant-bnk02-handler", LegalEntityID: "le-b", CurrencyCode: "USD",
	}})
	p = asProblem(t, sendProblem(t, h, http.MethodPost, "/v1/banking/connections/request", body, true),
		http.StatusUnprocessableEntity, "bank_account_entity_mismatch")
	if p["type"] != "https://api.zoikosuite.com/problems/bank-account-entity-mismatch" || bnk.initiateCalled {
		t.Errorf("%v", p)
	}
}

// A refusal whose site names no code: the status's code, the sentence as detail.
func TestTR18b2b_ASentenceBecomesTheDetail(t *testing.T) {
	h, _ := problemRouter(t, &fakeBNK02Store{}, &fakeBankAccounts{})
	p := asProblem(t, sendProblem(t, h, http.MethodPost, "/v1/banking/connections/request", map[string]any{}, true),
		http.StatusBadRequest, "invalid_request")
	if p["detail"] != "legal_entity_id, bank_account_id, bank_name and correlation_id are required" {
		t.Errorf("%v", p)
	}
}

func TestTR18b2b_IdentityRefusals(t *testing.T) {
	h, mem := problemRouter(t, &fakeBNK02Store{}, &fakeBankAccounts{})
	conn := &domain.BankConnection{LegalEntityID: "le-i", Status: domain.ConnStatusActive}
	seedHandlerConnection(t, mem, conn)
	asProblem(t, sendProblem(t, h, http.MethodPost, "/v1/banking/connections/"+conn.ConnectionID+"/suspend", map[string]any{}, false),
		http.StatusUnauthorized, "identity_missing")

	req := httptest.NewRequest(http.MethodGet, "/v1/banking/connections/x/events", nil)
	req.Header.Set("X-Request-Id", "req-18b2b-0001")
	req.Header.Set("X-Correlation-ID", "corr-18b2b")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if p := asProblem(t, rec, http.StatusUnauthorized, "missing_tenant_scope"); p["detail"] == "" {
		t.Errorf("%v", p)
	}
}
