package handler_test

import (
	"net/http"
	"testing"

	"zoiko.io/payment-run-svc/internal/domain"
)

// Tracker PY-07: the amount handed to Banking is exact. An upstream amount that is not an exact cent
// value is refused at CreateRun rather than rounded, and only the stored text is ever sent.

func TestCreateRun_SubCentItemRefused(t *testing.T) {
	e := newEnv()
	e.add("auth-subcent", 10.005)
	w := doRequest(e.router, http.MethodPost, "/ap11/runs/", runRequest("auth-subcent"), testTenant)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for a sub-cent amount, got %d: %s", w.Code, w.Body.String())
	}
	if len(e.store.runs) != 0 {
		t.Fatalf("a refused amount must create nothing, got %d runs", len(e.store.runs))
	}
}

func TestCreateRun_AmountTooLargeForFloatRefused(t *testing.T) {
	e := newEnv()
	e.add("auth-huge", 12345678901234.56) // 16 significant digits: the float64 is not that amount
	w := doRequest(e.router, http.MethodPost, "/ap11/runs/", runRequest("auth-huge"), testTenant)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for an amount a float64 cannot carry exactly, got %d: %s", w.Code, w.Body.String())
	}
	if len(e.store.runs) != 0 {
		t.Fatalf("a refused amount must create nothing, got %d runs", len(e.store.runs))
	}
}

func TestSubmit_SendsExactTextOfLargestFloatSafeAmount(t *testing.T) {
	e := newEnv()
	e.add("auth-big", 9999999999999.99)
	run := e.lockedRun(t, "auth-big")
	if w := e.submit(run.RunID, "idem-big"); w.Code != http.StatusOK {
		t.Fatalf("submit: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if len(e.provider.prepared) != 1 || e.provider.prepared[0].Amount != "9999999999999.99" {
		t.Fatalf("expected Banking to receive \"9999999999999.99\", got %+v", e.provider.prepared)
	}
}

func TestSubmit_MalformedStoredAmountIsNeverSent(t *testing.T) {
	for _, bad := range []string{"", "10.005", "0.00", "-1.00", "1e3"} {
		e := newEnv()
		e.add("auth-bad", 100)
		run := e.lockedRun(t, "auth-bad")
		ins := e.instructions(t, run.RunID)
		e.store.instructions[ins[0].InstructionID].NetAmountText = bad
		_ = e.submit(run.RunID, "idem-bad")
		if len(e.provider.prepared) != 0 {
			t.Fatalf("amount %q: nothing may be sent to Banking, got %+v", bad, e.provider.prepared)
		}
		if got := e.store.instructions[ins[0].InstructionID].Status; got != domain.InstructionPending {
			t.Fatalf("amount %q: the instruction must stay PENDING, got %s", bad, got)
		}
	}
}
