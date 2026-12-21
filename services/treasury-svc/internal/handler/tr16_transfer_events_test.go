package handler_test

import (
	"net/http"
	"reflect"
	"testing"
	"time"

	"zoiko.io/treasury-svc/internal/domain"
)

// TR-16 (A28): each step ExecuteTreasuryTransfer records (submitted, ledger
// posted, intercompany paired) is recorded with the principal who executed
// it, so its event names an actor. Since T8 containment the ledger steps run
// on the Execute after BNK-07's settlement, which may be someone else's.
func TestTR16_ExecuteRecordsEachStepWithTheExecutor(t *testing.T) {
	s := newMockStore()
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{
		TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferAuthorized, IsCrossEntity: true,
		Amount: "100", CurrencyCode: "USD", MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1",
		AuthorizerPrincipalID: "authorizer-1", ValueDate: time.Now().UTC().Format(time.DateOnly), Purpose: "fund subsidiary",
	})
	r := newTransferRouter(s, &mockAuthz{allowed: true}, &mockTransferClients{})
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-7")
	if rr.Code != http.StatusOK {
		t.Fatalf("execute: %d %s", rr.Code, rr.Body.String())
	}
	settled := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	s.transfers["t1"].SettledAt = &settled
	if rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-8"); rr.Code != http.StatusOK {
		t.Fatalf("execute after settlement: %d %s", rr.Code, rr.Body.String())
	}
	want := []string{"submitted:executor-7", "ledger-posted:executor-8", "intercompany-paired:executor-8"}
	if !reflect.DeepEqual(s.stepActors, want) {
		t.Fatalf("steps recorded %v, want %v", s.stepActors, want)
	}
}
