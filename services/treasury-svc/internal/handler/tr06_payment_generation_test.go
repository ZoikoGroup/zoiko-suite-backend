package handler_test

// Tracker TR-06 (treasury A24) at the HTTP layer: a resubmitted transfer
// sends its payment under a new payment key, waits while the previous
// payment is unresolved, and BNK-06's fingerprint check is answered only
// for the transfer's current payment generation.

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
)

type keyCapturingTransferClients struct {
	mockTransferClients
	keys []string
}

func (c *keyCapturingTransferClients) SubmitTreasuryPayment(ctx context.Context, tenantID, principalID, correlationID, legalEntityID, paymentKey, payerAccountRef, payeeRef, fingerprint string, amount domain.Decimal, currency string, executionDate time.Time) (string, error) {
	c.keys = append(c.keys, paymentKey)
	return "attempt-" + paymentKey, nil
}

func tr06Router(t *testing.T, generation int, priorOpen bool) (chi.Router, *keyCapturingTransferClients) {
	t.Helper()
	s := newMockStore()
	s.bankAccounts["src-1"] = &domain.BankAccount{BankAccountID: "src-1", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.bankAccounts["tgt-2"] = &domain.BankAccount{BankAccountID: "tgt-2", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{
		TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferApproved,
		Amount: "250.5", CurrencyCode: "USD", SourceBankAccountID: "src-1", TargetBankAccountID: "tgt-2",
		MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1",
		PaymentGeneration: generation, PriorPaymentOpen: priorOpen,
	})
	tc := &keyCapturingTransferClients{}
	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, tc, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	return r, tc
}

func TestTR06_EachSubmissionSendsItsOwnPaymentKey(t *testing.T) {
	for _, c := range []struct {
		generation int
		want       string
	}{{1, "t1"}, {2, "t1:2"}, {7, "t1:7"}} {
		r, tc := tr06Router(t, c.generation, false)
		rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
		if rr.Code != http.StatusOK {
			t.Fatalf("generation %d: %d %s", c.generation, rr.Code, rr.Body.String())
		}
		if len(tc.keys) != 1 || tc.keys[0] != c.want {
			t.Fatalf("generation %d: sent %v, want [%s]", c.generation, tc.keys, c.want)
		}
	}
}

// ZS-SVC-E-001 §2 invariant 16: no new attempt while the original is
// unresolved.
func TestTR06_ANewPaymentWaitsForThePreviousOne(t *testing.T) {
	r, tc := tr06Router(t, 2, true)
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "prior_payment_unresolved") {
		t.Fatalf("previous payment unresolved: %d %s", rr.Code, rr.Body.String())
	}
	if len(tc.keys) != 0 {
		t.Fatalf("payment sent: %v", tc.keys)
	}
}

// BNK-06 asks for the fingerprint by the attempt's authorization id, the
// payment key. Only the current generation's is answered.
func TestTR06_TheFingerprintIsAnsweredForTheCurrentPaymentOnly(t *testing.T) {
	r, _ := tr06Router(t, 2, false)
	for key, want := range map[string]int{
		"t1:2":  http.StatusOK,
		"t1":    http.StatusConflict, // the first payment, replaced
		"t1:3":  http.StatusConflict, // not issued
		"t1:1":  http.StatusNotFound, // generation 1 is written "t1"
		"t1:x":  http.StatusNotFound,
		"t1:":   http.StatusNotFound,
		"t1:02": http.StatusNotFound,
	} {
		rr := doTransferJSONRequest(t, r, http.MethodGet, "/v1/treasury/transfers/"+key+"/fingerprint", nil, "usr-999")
		if rr.Code != want {
			t.Fatalf("%s: %d %s, want %d", key, rr.Code, rr.Body.String(), want)
		}
	}
	r1, _ := tr06Router(t, 1, false)
	if rr := doTransferJSONRequest(t, r1, http.MethodGet, "/v1/treasury/transfers/t1/fingerprint", nil, "usr-999"); rr.Code != http.StatusOK {
		t.Fatalf("first payment, unchanged key: %d", rr.Code)
	}
}
