package jurisdiction

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/domain"
)

// A caller's own mistake (an unknown jurisdiction id, facts the rules reject,
// a calculation the caller may not run) is an answer from a healthy
// jurisdiction-rules-svc, not a failure. Counted as failures, five of them
// opened the breaker and every caller's create or clock start answered 503
// jurisdiction_service_unavailable for 30 s (live test 17 Dec 2026).

func TestValidateExists_UnknownJurisdictionsDoNotOpenBreaker(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/known") {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	v := NewHTTPValidator(srv.URL, zap.NewNop())
	for i := 0; i < 10; i++ {
		if err := v.ValidateExists(context.Background(), "missing"); !errors.Is(err, domain.ErrJurisdictionNotFound) {
			t.Fatalf("call %d: want ErrJurisdictionNotFound, got %v", i+1, err)
		}
	}
	if err := v.ValidateExists(context.Background(), "known"); err != nil {
		t.Fatalf("a known jurisdiction after 10 unknown ones: %v (breaker opened by caller errors)", err)
	}
}

func TestValidateExists_OutagesStillOpenBreaker(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	v := NewHTTPValidator(srv.URL, zap.NewNop())
	for i := 0; i < 8; i++ {
		if err := v.ValidateExists(context.Background(), "x"); !errors.Is(err, domain.ErrJurisdictionServiceUnavailable) {
			t.Fatalf("call %d: want ErrJurisdictionServiceUnavailable, got %v", i+1, err)
		}
	}
	if n := atomic.LoadInt32(&calls); n != 5 {
		t.Fatalf("the breaker should open after 5 server failures; the server saw %d calls", n)
	}
}

func TestCalculate_CallerRefusalsDoNotOpenBreaker(t *testing.T) {
	cases := []struct {
		name   string
		status int
		want   error
	}{
		{"bad facts", http.StatusBadRequest, domain.ErrInvalidField},
		{"not permitted", http.StatusForbidden, domain.ErrAuthorizationDenied},
		{"idempotency conflict", http.StatusConflict, domain.ErrConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Idempotency-Key") == "good" {
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"decision_id":"d1","calculation":{"outcome":"DUE_DATE_CALCULATED"}}`))
					return
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"error":"refused"}`))
			}))
			defer srv.Close()

			c := NewHTTPCalculator(srv.URL, zap.NewNop())
			for i := 0; i < 10; i++ {
				if _, err := c.Calculate(context.Background(), CalculationRequest{Jurisdiction: "GB", ObligationCode: "VAT_RETURN"}, "bad"); !errors.Is(err, tc.want) {
					t.Fatalf("call %d: want %v, got %v", i+1, tc.want, err)
				}
			}
			out, err := c.Calculate(context.Background(), CalculationRequest{Jurisdiction: "GB", ObligationCode: "VAT_RETURN"}, "good")
			if err != nil || out == nil || out.Outcome != domain.CalculationOutcomeCalculated {
				t.Fatalf("a good calculation after 10 refusals: %+v %v (breaker opened by caller errors)", out, err)
			}
		})
	}
}
