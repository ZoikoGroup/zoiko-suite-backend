package handler_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"zoiko.io/treasury-svc/internal/domain"
)

// TR-03: a stale source balance is CASH_SOURCE_STALE (ZS-SVC-E-001 §4's
// stable problem type), a 412 distinct from insufficient or uncertain
// liquidity, on create and before the payment leaves. Nothing is created
// and nothing is sent.
func TestTR03_AStaleSourceBalanceIsCashSourceStale(t *testing.T) {
	stale := fmt.Errorf("%w: the latest balance is as of 2026-12-14T00:00:00Z, older than 24h0m0s", domain.ErrCashSourceStale)

	s := newMockStore()
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{
		TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferApproved,
		Amount: "100", CurrencyCode: "USD", MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1",
	})
	s.liquidityErr = stale
	clients := &capturingTransferClients{}
	r := newTransferRouter(s, &mockAuthz{allowed: true}, clients)
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
	if rr.Code != http.StatusPreconditionFailed || !strings.Contains(rr.Body.String(), `"cash_source_stale"`) {
		t.Fatalf("execute: %d %s, want 412 cash_source_stale", rr.Code, rr.Body.String())
	}
	if clients.lastFingerprint != "" {
		t.Fatal("a payment attempt was sent on a stale balance")
	}

	s.transferErr = stale
	rr = doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers", map[string]any{
		"source_bank_account_id": "acct-src-t1", "target_bank_account_id": "acct-tgt-t1",
		"amount": "10", "currency_code": "USD", "correlation_id": "tr03-create", "value_date": "2099-12-31", "purpose": "test transfer",
	}, "maker-1")
	if rr.Code != http.StatusPreconditionFailed || !strings.Contains(rr.Body.String(), `"cash_source_stale"`) {
		t.Fatalf("create: %d %s, want 412 cash_source_stale", rr.Code, rr.Body.String())
	}
}
