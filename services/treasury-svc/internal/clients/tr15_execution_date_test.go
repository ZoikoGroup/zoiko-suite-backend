package clients_test

// Tracker TR-15 (A26): BNK-06 is asked to execute a treasury transfer on the
// date passed in (the approved value date), not on the day of submission.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/clients"
)

func TestTR15_SubmitTreasuryPaymentSendsTheExecutionDate(t *testing.T) {
	var got struct{ ExecutionDate time.Time }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bnk06/attempts/" {
			_ = json.NewDecoder(r.Body).Decode(&got)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"AttemptID": "a-1", "Status": "SUBMITTED"})
	}))
	defer srv.Close()
	tc := clients.NewTransferClients(srv.URL, srv.URL, srv.URL, srv.URL, zap.NewNop())
	valueDate := time.Date(2099, 12, 31, 0, 0, 0, 0, time.UTC)
	if _, err := tc.SubmitTreasuryPayment(context.Background(), "tenant-a", "p-1", "corr-1", "ent-1", "tr-1", "src", "tgt", "fp", "10", "USD", valueDate); err != nil {
		t.Fatal(err)
	}
	// BNK-06 compares the UTC calendar date (domain.SubjectDifferences).
	if !got.ExecutionDate.Equal(valueDate) || got.ExecutionDate.UTC().Format(time.DateOnly) != "2099-12-31" {
		t.Fatalf("ExecutionDate sent %v, want %v", got.ExecutionDate, valueDate)
	}
}
