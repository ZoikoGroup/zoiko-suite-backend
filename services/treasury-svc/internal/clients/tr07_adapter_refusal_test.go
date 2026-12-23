package clients_test

// Tracker TR-07: BNK-06's definitive refusal of the prepare call is a
// refusal (ErrPaymentRefused, with BNK-06's code); a timeout, rate limit,
// 5xx, or any failure of the submit call stays "unavailable".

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

func submitAgainst(t *testing.T, prepareStatus, submitStatus int) error {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bnk06/attempts/" {
			if prepareStatus != http.StatusOK {
				w.WriteHeader(prepareStatus)
				_, _ = w.Write([]byte(`{"error":"invalid_amount","message":"too many integer digits"}`))
				return
			}
			_, _ = w.Write([]byte(`{"AttemptID":"a-1","Status":"PREPARED"}`))
			return
		}
		if submitStatus != http.StatusOK {
			w.WriteHeader(submitStatus)
			_, _ = w.Write([]byte(`{"error":"invalid_transition"}`))
			return
		}
		_, _ = w.Write([]byte(`{"AttemptID":"a-1","Status":"SUBMITTED"}`))
	}))
	defer srv.Close()
	tc := clients.NewTransferClients(srv.URL, srv.URL, srv.URL, srv.URL, zap.NewNop())
	_, err := tc.SubmitTreasuryPayment(context.Background(), "tenant-a", "p-1", "corr-1", "ent-1", "tr-1", "src", "tgt", "fp", "10", "USD", time.Now())
	return err
}

func TestTR07_BNK06RefusalIsARefusal(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusConflict, http.StatusUnprocessableEntity, http.StatusForbidden} {
		err := submitAgainst(t, status, http.StatusOK)
		if !errors.Is(err, domain.ErrPaymentRefused) || !strings.Contains(err.Error(), "invalid_amount") {
			t.Fatalf("prepare %d: %v", status, err)
		}
	}
	for _, status := range []int{http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		if err := submitAgainst(t, status, http.StatusOK); !errors.Is(err, domain.ErrPaymentAdapterUnavailable) {
			t.Fatalf("prepare %d: %v", status, err)
		}
	}
	if err := submitAgainst(t, http.StatusOK, http.StatusConflict); !errors.Is(err, domain.ErrPaymentAdapterUnavailable) {
		t.Fatalf("submit 409: %v", err)
	}
	if err := submitAgainst(t, http.StatusOK, http.StatusOK); err != nil {
		t.Fatalf("accepted: %v", err)
	}
}
