package handler_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"zoiko.io/treasury-svc/internal/domain"
)

// TR-02: liquidity is decided again just before a payment leaves. A
// refusal sends nothing to BNK-06 and leaves the transfer where it was.
func TestTR02_ExecuteRefusesATransferTheAccountCannotCover(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code string
	}{
		{"insufficient", fmt.Errorf("%w: available 50.00", domain.ErrInsufficientLiquidity), "insufficient_liquidity"},
		{"uncertain", fmt.Errorf("%w: no balance is on file", domain.ErrLiquidityUncertain), "liquidity_uncertain"},
		{"below minimum", fmt.Errorf("%w: 10.00 would remain", domain.ErrMinimumBalanceBreach), "minimum_balance_breach"},
		{"restrictions unknown (TR-09)", domain.ErrRestrictionsUnknown, "restrictions_unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newMockStore()
			s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{
				TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferApproved,
				Amount: "100", CurrencyCode: "USD", MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1",
			})
			s.liquidityErr = tc.err
			clients := &capturingTransferClients{}
			r := newTransferRouter(s, &mockAuthz{allowed: true}, clients)

			rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
			if rr.Code != http.StatusPreconditionFailed || !strings.Contains(rr.Body.String(), `"`+tc.code+`"`) {
				t.Fatalf("execute: %d %s, want 412 %s", rr.Code, rr.Body.String(), tc.code)
			}
			if clients.lastFingerprint != "" {
				t.Fatal("a payment attempt was sent for a transfer the account cannot cover")
			}
			if got := s.transfers["t1"].Status; got != domain.TransferApproved {
				t.Fatalf("transfer moved to %s", got)
			}
		})
	}
}

// The recheck runs for the transfer being executed, and a covered transfer
// still leaves; a transfer already with the bank is not rechecked.
func TestTR02_ExecuteChecksLiquidityOnlyBeforeThePaymentLeaves(t *testing.T) {
	s := newMockStore()
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{
		TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferApproved,
		Amount: "100", CurrencyCode: "USD", MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1",
	})
	clients := &capturingTransferClients{}
	r := newTransferRouter(s, &mockAuthz{allowed: true}, clients)

	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("execute: %d %s", rr.Code, rr.Body.String())
	}
	if len(s.liquidityChecks) != 1 || s.liquidityChecks[0] != "t1" {
		t.Fatalf("liquidity checks = %v, want [t1]", s.liquidityChecks)
	}
	if clients.lastFingerprint == "" {
		t.Fatal("a covered transfer was not sent")
	}

	// Now with the bank (or done): a later refusal cannot stop money that
	// has already moved, so it is not asked.
	s.liquidityErr = domain.ErrInsufficientLiquidity
	s.liquidityChecks = nil
	rr = doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("re-execute: %d %s", rr.Code, rr.Body.String())
	}
	if len(s.liquidityChecks) != 0 {
		t.Fatalf("liquidity rechecked after submission: %v", s.liquidityChecks)
	}
}
