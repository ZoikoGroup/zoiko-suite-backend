package clients_test

// Tracker TR-18b2c (payment-initiation-adapter B19): BNK-06 now refuses with an
// RFC 9457 problem document. Treasury still reads its code and sentence, and
// still reads the bodies of services that have not moved.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/clients"
	"zoiko.io/treasury-svc/internal/domain"
)

func prepareRefusedWith(t *testing.T, contentType, body string) error {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	tc := clients.NewTransferClients(srv.URL, srv.URL, srv.URL, srv.URL, zap.NewNop())
	_, err := tc.SubmitTreasuryPayment(context.Background(), "tenant-a", "p-1", "corr-1", "ent-1", "tr-1", "src", "tgt", "fp", "10", "USD", time.Now())
	return err
}

func TestTR18b2c_TreasuryReadsEveryRefusalShape(t *testing.T) {
	for _, c := range []struct {
		name, contentType, body string
		want, absent            []string
	}{
		{"problem document", "application/problem+json",
			`{"type":"https://api.zoikosuite.com/problems/payment-subject-changed","title":"Payment Subject Changed","status":422,` +
				`"code":"authorized_subject_mismatch","error":"authorized_subject_mismatch","detail":"the payment does not match what was authorized: amount"}`,
			[]string{"422 authorized_subject_mismatch the payment does not match what was authorized: amount"}, nil},
		{"pre-B19 adapter: sentence in error, code beside it", "application/json",
			`{"error":"payer account is not ACTIVE","code":"payer_account_unverified"}`,
			[]string{"422 payer_account_unverified "}, []string{"payer account is not ACTIVE"}},
		{"error and message", "application/json", `{"error":"invalid_amount","message":"too many integer digits"}`,
			[]string{"422 invalid_amount too many integer digits"}, nil},
		{"error and detail (general-ledger-svc)", "application/json", `{"error":"posting_rule_ambiguous","detail":"two rules match"}`,
			[]string{"422 posting_rule_ambiguous two rules match"}, nil},
		{"a numeric code loses only itself", "application/json", `{"code":422,"error":"invalid_amount","detail":"d"}`,
			[]string{"422 invalid_amount d"}, nil},
		{"detail wins over message", "application/json", `{"error":"invalid_amount","message":"m-legacy","detail":"d-new"}`,
			[]string{"422 invalid_amount d-new"}, []string{"m-legacy"}},
		{"an empty code falls back to error", "application/json", `{"code":"","error":"invalid_amount","detail":"","message":"m"}`,
			[]string{"422 invalid_amount m"}, nil},
		{"not JSON", "text/plain", `oops`, []string{"422  "}, nil},
	} {
		err := prepareRefusedWith(t, c.contentType, c.body)
		if !errors.Is(err, domain.ErrPaymentRefused) {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		for _, s := range c.want {
			if !strings.Contains(err.Error(), s) {
				t.Errorf("%s: %q lacks %q", c.name, err.Error(), s)
			}
		}
		for _, s := range c.absent {
			if strings.Contains(err.Error(), s) {
				t.Errorf("%s: %q has %q", c.name, err.Error(), s)
			}
		}
	}
}
