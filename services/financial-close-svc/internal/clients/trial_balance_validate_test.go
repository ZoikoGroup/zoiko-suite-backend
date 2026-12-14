package clients_test

// ACC-15 negative path 4: a close and an ACC-16 snapshot certify only a trial balance general-ledger-svc has validated
// against the ledger at its watermark.

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/financial-close-svc/internal/domain"
)

// validatingLedger compiles tb-1 and answers its validation with validateStatus (and body status VALIDATED on 200,
// unless validatedAs overrides it).
func validatingLedger(t *testing.T, validateStatus int, validatedAs string) (*httptest.Server, *[]string) {
	t.Helper()
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		snap := map[string]any{
			"trial_balance_snapshot_id": "tb-1", "ledger_watermark": 7, "status": "GENERATED",
			"lines": []map[string]any{{"account_code": "1000", "net_balance": "250.00"}, {"account_code": "4000", "net_balance": "-250.00"}},
		}
		switch r.URL.Path {
		case "/v1/trial-balance/compile":
			w.WriteHeader(http.StatusCreated)
		case "/v1/trial-balance/tb-1/validate":
			if r.Header.Get("X-Tenant-Id") != "tenant-1" || r.Header.Get("Idempotency-Key") == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(validateStatus)
			if validateStatus != http.StatusOK {
				return
			}
			snap["status"] = validatedAs
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(snap)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestCompileValidatedTrialBalance(t *testing.T) {
	srv, calls := validatingLedger(t, http.StatusOK, "VALIDATED")
	balances, err := newClients(t, srv.URL).CompileValidatedTrialBalance(t.Context(), "tenant-1", "le-1", "2026-01", "principal-1")
	if err != nil || balances["1000"] != 250 || len(*calls) != 2 || (*calls)[1] != "POST /v1/trial-balance/tb-1/validate" {
		t.Fatalf("%v %v %v", balances, err, *calls)
	}
	dec, err := newClients(t, srv.URL).CompileTrialBalanceDecimal(t.Context(), "tenant-1", "le-1", "2026-01", "principal-1")
	if err != nil || dec.Lines["1000"] != "250.00" || dec.TrialBalanceSnapshotID != "tb-1" {
		t.Fatalf("the ACC-16 path validates too: %+v %v", dec, err)
	}

	for _, c := range []struct {
		name   string
		status int
		as     string
		want   error
	}{
		{"mismatch", http.StatusUnprocessableEntity, "", domain.ErrTrialBalanceMismatch},
		{"no validate grant", http.StatusForbidden, "", domain.ErrGLAccessDenied},
		{"outage", http.StatusServiceUnavailable, "", domain.ErrGLServiceUnavailable},
		{"superseded", http.StatusConflict, "", domain.ErrGLServiceUnavailable},
		{"200 without a validated dataset", http.StatusOK, "GENERATED", domain.ErrGLServiceUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv, _ := validatingLedger(t, c.status, c.as)
			if _, err := newClients(t, srv.URL).CompileValidatedTrialBalance(t.Context(), "tenant-1", "le-1", "2026-01", "principal-1"); !errors.Is(err, c.want) {
				t.Fatalf("close: want %v, got %v", c.want, err)
			}
			if _, err := newClients(t, srv.URL).CompileTrialBalanceDecimal(t.Context(), "tenant-1", "le-1", "2026-01", "principal-1"); !errors.Is(err, c.want) {
				t.Fatalf("ACC-16: want %v, got %v", c.want, err)
			}
		})
	}
}
