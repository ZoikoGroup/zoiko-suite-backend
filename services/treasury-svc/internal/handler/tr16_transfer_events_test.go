package handler_test

import (
	"net/http"
	"reflect"
	"testing"

	"zoiko.io/treasury-svc/internal/domain"
)

// TR-16 (A28): each step ExecuteTreasuryTransfer records (submitted, ledger
// posted, intercompany paired) is recorded with the principal who executed
// it, so its event names an actor.
func TestTR16_ExecuteRecordsEachStepWithTheExecutor(t *testing.T) {
	s := newMockStore()
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{
		TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferAuthorized, IsCrossEntity: true,
		Amount: "100", CurrencyCode: "USD", MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1",
		AuthorizerPrincipalID: "authorizer-1", ValueDate: "2099-12-31", Purpose: "fund subsidiary",
	})
	rr := doTransferJSONRequest(t, newTransferRouter(s, &mockAuthz{allowed: true}, &mockTransferClients{}), http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-7")
	if rr.Code != http.StatusOK {
		t.Fatalf("execute: %d %s", rr.Code, rr.Body.String())
	}
	want := []string{"submitted:executor-7", "ledger-posted:executor-7", "intercompany-paired:executor-7"}
	if !reflect.DeepEqual(s.stepActors, want) {
		t.Fatalf("steps recorded %v, want %v", s.stepActors, want)
	}
}
