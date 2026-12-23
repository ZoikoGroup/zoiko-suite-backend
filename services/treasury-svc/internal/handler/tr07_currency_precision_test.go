package handler_test

// Tracker TR-07 (treasury A36) at the HTTP layer: the amount must still fit
// its currency when the payment leaves, and BNK-06's refusal is reported as
// a refusal, not as BNK-06 being unavailable.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
)

func tr07Router(t *testing.T, amount domain.Decimal, currency string, cur handler.CurrencyClient, tc handler.TransferClients) chi.Router {
	t.Helper()
	s := newMockStore()
	s.bankAccounts["src-1"] = &domain.BankAccount{BankAccountID: "src-1", LegalEntityID: "ent-123", CurrencyCode: currency, AccountStatus: "ACTIVE"}
	s.bankAccounts["tgt-2"] = &domain.BankAccount{BankAccountID: "tgt-2", LegalEntityID: "ent-123", CurrencyCode: currency, AccountStatus: "ACTIVE"}
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{
		TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferApproved,
		Amount: amount, CurrencyCode: currency, SourceBankAccountID: "src-1", TargetBankAccountID: "tgt-2",
		MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1", PaymentGeneration: 1,
	})
	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, tc, nil, zap.NewNop(), cur)
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	return r
}

// A transfer whose amount has more decimals than its currency (created
// before create checked it) is refused before BNK-06, with nothing sent.
func TestTR07_ExecuteRechecksTheCurrencysDecimals(t *testing.T) {
	for _, c := range []struct {
		amount   domain.Decimal
		currency string
		want     int
	}{
		{"10.005", "USD", http.StatusPreconditionFailed},
		{"10.0001", "USD", http.StatusPreconditionFailed},
		{"100.5", "JPY", http.StatusPreconditionFailed},
		{"10.05", "USD", http.StatusOK},
		{"10.50", "USD", http.StatusOK}, // a trailing zero is not a decimal place used
		{"100", "JPY", http.StatusOK},
		{"1.005", "BHD", http.StatusOK},
	} {
		tc := &keyCapturingTransferClients{}
		r := tr07Router(t, c.amount, c.currency, realISOMinorUnits(), tc)
		rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
		if rr.Code != c.want {
			t.Fatalf("%s %s: %d %s, want %d", c.amount, c.currency, rr.Code, rr.Body.String(), c.want)
		}
		sent := len(tc.keys) == 1
		if sent != (c.want == http.StatusOK) {
			t.Fatalf("%s %s: payment sent %v", c.amount, c.currency, sent)
		}
		if c.want != http.StatusOK && !strings.Contains(rr.Body.String(), "amount_exceeds_currency_precision") {
			t.Fatalf("%s %s: %s", c.amount, c.currency, rr.Body.String())
		}
	}
}

// The registry unavailable, or not configured: nothing is sent.
func TestTR07_ExecuteFailsClosedWithoutTheCurrencyRegistry(t *testing.T) {
	for name, cur := range map[string]handler.CurrencyClient{
		"unreachable":    &mockCurrency{err: errors.New("dial tcp: refused")},
		"not configured": nil,
	} {
		tc := &keyCapturingTransferClients{}
		rr := doTransferJSONRequest(t, tr07Router(t, "10.05", "USD", cur, tc), http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
		if rr.Code != http.StatusServiceUnavailable || len(tc.keys) != 0 {
			t.Fatalf("%s: %d, sent %d", name, rr.Code, len(tc.keys))
		}
	}
}

type refusingTransferClients struct {
	mockTransferClients
	err error
}

func (c *refusingTransferClients) SubmitTreasuryPayment(ctx context.Context, tenantID, principalID, correlationID, legalEntityID, paymentKey, payerAccountRef, payeeRef, fingerprint string, amount domain.Decimal, currency string, executionDate time.Time) (string, error) {
	return "", c.err
}

func TestTR07_ARefusalByBNK06IsReportedAsARefusal(t *testing.T) {
	for _, c := range []struct {
		err  error
		code int
		body string
	}{
		{fmt.Errorf("%w: 400 invalid_amount too large", domain.ErrPaymentRefused), http.StatusUnprocessableEntity, "payment_refused"},
		{domain.ErrPaymentAdapterUnavailable, http.StatusServiceUnavailable, "dependency_unavailable"},
	} {
		rr := doTransferJSONRequest(t, tr07Router(t, "10.05", "USD", realISOMinorUnits(), &refusingTransferClients{err: c.err}),
			http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
		if rr.Code != c.code || !strings.Contains(rr.Body.String(), c.body) {
			t.Fatalf("%v: %d %s", c.err, rr.Code, rr.Body.String())
		}
	}
}
