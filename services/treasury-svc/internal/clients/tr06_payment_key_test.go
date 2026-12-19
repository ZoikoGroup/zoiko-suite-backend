package clients_test

// Tracker TR-06: the payment key is BNK-06's idempotency key, authorization
// id and (prefixed) source reference, so a resubmission is a new payment
// and a retry of the same submission is the same one.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/clients"
	"zoiko.io/treasury-svc/internal/domain"
)

func TestTR06_SubmitTreasuryPaymentUsesThePaymentKey(t *testing.T) {
	for _, c := range []struct {
		generation int
		key        string
	}{{1, "tr-1"}, {2, "tr-1:2"}} {
		var got map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/bnk06/attempts/" {
				_ = json.NewDecoder(r.Body).Decode(&got)
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"AttemptID": "a-1", "Status": "SUBMITTED"})
		}))
		tc := clients.NewTransferClients(srv.URL, srv.URL, srv.URL, srv.URL, zap.NewNop())
		key := domain.TransferPaymentKey("tr-1", c.generation)
		if _, err := tc.SubmitTreasuryPayment(context.Background(), "tenant-a", "p-1", "corr-1", "ent-1", key, "src", "tgt", "fp", "10", "USD", time.Now()); err != nil {
			t.Fatal(err)
		}
		srv.Close()
		if got["IdempotencyKey"] != c.key || got["AuthorizationID"] != c.key || got["SourceReference"] != "treasury-transfer:"+c.key {
			t.Fatalf("generation %d: sent %v", c.generation, got)
		}
		id, gen, ok := domain.ParseTransferSourceReference(got["SourceReference"].(string))
		if !ok || id != "tr-1" || gen != c.generation {
			t.Fatalf("generation %d: source reference reads back as %q %d %v", c.generation, id, gen, ok)
		}
	}
}
