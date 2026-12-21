package handler_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
)

// TR-16c (treasury B38; ZS-FIN-CTO-002 T14): a cross-entity transfer's maker, approver and authorizer are three
// different people; a transfer authorized before that rule by its own approver is not sent.

func tr16cStore(status, authorizer string) *mockStore {
	s := newMockStore()
	s.bankAccounts["src-1"] = &domain.BankAccount{BankAccountID: "src-1", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.bankAccounts["tgt-2"] = &domain.BankAccount{BankAccountID: "tgt-2", LegalEntityID: "ent-456", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{
		TransferID: "t1", TenantID: "tenant-abc", Status: status, IsCrossEntity: true,
		Amount: "250.5", CurrencyCode: "USD", SourceBankAccountID: "src-1", TargetBankAccountID: "tgt-2",
		MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1", AuthorizerPrincipalID: authorizer,
	})
	return s
}

func errorCodeOf(t *testing.T, body []byte) string {
	t.Helper()
	var e struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("decode error body %s: %v", body, err)
	}
	return e.Error
}

func TestTR16c_TheApproverCannotAuthorize(t *testing.T) {
	s := tr16cStore(domain.TransferApproved, "")
	r := newWave12Router(s)
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/authorize", nil, "checker-1")
	if rr.Code != http.StatusForbidden || errorCodeOf(t, rr.Body.Bytes()) != "authorizer_is_approver" {
		t.Fatalf("the approver authorizes: %d %s, want 403 authorizer_is_approver", rr.Code, rr.Body.String())
	}
	if got := s.transfers["t1"]; got.Status != domain.TransferApproved || got.AuthorizerPrincipalID != "" {
		t.Fatalf("a refused authorization changed the transfer: %+v", got)
	}
	rr = doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/authorize", nil, "authorizer-1")
	if rr.Code != http.StatusOK || s.transfers["t1"].AuthorizerPrincipalID != "authorizer-1" {
		t.Fatalf("a third person authorizes: %d %s", rr.Code, rr.Body.String())
	}
}

// A transfer authorized by its approver before migration 000028 is not sent, and is not offered as executable.
func TestTR16c_ALegacySelfAuthorizationIsNotSent(t *testing.T) {
	s := tr16cStore(domain.TransferAuthorized, "checker-1")
	tc := &capturingTransferClients{}
	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, tc, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "ops-1")
	if rr.Code != http.StatusConflict || errorCodeOf(t, rr.Body.Bytes()) != "authorization_not_independent" {
		t.Fatalf("execute: %d %s, want 409 authorization_not_independent", rr.Code, rr.Body.String())
	}
	if tc.lastFingerprint != "" || s.transfers["t1"].Status != domain.TransferAuthorized {
		t.Fatalf("the payment was sent or the transfer moved: fingerprint %q status %s", tc.lastFingerprint, s.transfers["t1"].Status)
	}
	rr = doTransferJSONRequest(t, r, http.MethodGet, "/v1/treasury/transfers/t1/available-actions", nil, "ops-1")
	var actions map[string]bool
	if err := json.Unmarshal(rr.Body.Bytes(), &actions); err != nil || rr.Code != http.StatusOK {
		t.Fatalf("available actions: %d %s", rr.Code, rr.Body.String())
	}
	if actions["can_execute"] || !actions["can_cancel"] {
		t.Fatalf("available actions %v: want can_execute false and can_cancel true", actions)
	}

	// Valid control: the same transfer authorized by a third person is sent.
	s2 := tr16cStore(domain.TransferAuthorized, "authorizer-1")
	tc2 := &capturingTransferClients{}
	h2 := newTestHandler(s2, &mockAuthz{allowed: true}, &mockClients{}, tc2, nil, zap.NewNop(), defaultMockCurrency())
	r2 := chi.NewRouter()
	handler.RegisterRoutes(r2, h2)
	if rr := doTransferJSONRequest(t, r2, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "ops-1"); rr.Code != http.StatusOK || tc2.lastFingerprint == "" {
		t.Fatalf("execute an independent authorization: %d %s", rr.Code, rr.Body.String())
	}
}

// Once sent, a legacy self-authorization no longer blocks: the money has moved and the ledger steps must record it.
func TestTR16c_ASentTransferIsNotHeldBack(t *testing.T) {
	for _, status := range []string{domain.TransferSubmitted, domain.TransferLedgerPosted} {
		tr := &domain.TreasuryTransfer{IsCrossEntity: true, Status: status, CheckerPrincipalID: "checker-1", AuthorizerPrincipalID: "checker-1"}
		if domain.AuthorizationNotIndependent(tr) {
			t.Fatalf("%s is held back", status)
		}
	}
	same := &domain.TreasuryTransfer{IsCrossEntity: false, Status: domain.TransferAuthorized, CheckerPrincipalID: "c", AuthorizerPrincipalID: "c"}
	if domain.AuthorizationNotIndependent(same) {
		t.Fatal("a same-entity transfer has no authorization step to judge")
	}
}
