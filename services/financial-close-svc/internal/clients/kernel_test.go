package clients_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/clients"
	"zoiko.io/financial-close-svc/internal/domain"
)

// The kernel client is driven against a stub general-ledger-svc, because what matters is the request it makes (which entity and
// period, which action, which identity) and how it reads the answer — in particular that "could not ask" is never an empty result.

type fakeKernelLedger struct {
	seals   []map[string]string
	headers []http.Header
	// answers by action; the default is 200
	status map[string]int
	// code is the error code a refusal carries, by action (tracker XC-15); none by default
	code map[string]string
	// existing marks a SEAL as a repeat
	existing bool
	// state is the seal's status the kernel answers with, by action; the default is what the action leads to (SEALED, or REOPENED
	// for a REOPEN). A replay answers the seal as it now stands, which may be another state.
	state    map[string]string
	evidence string
	evStatus int
}

func (f *fakeKernelLedger) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/period-seals", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.seals = append(f.seals, b)
		f.headers = append(f.headers, r.Header.Clone())
		st := http.StatusOK
		if s, ok := f.status[b["action"]]; ok {
			st = s
		}
		state := "SEALED"
		if b["action"] == "REOPEN" {
			state = "REOPENED"
		}
		if s, ok := f.state[b["action"]]; ok {
			state = s
		}
		w.WriteHeader(st)
		if c, ok := f.code[b["action"]]; ok && st >= 400 {
			_ = json.NewEncoder(w).Encode(map[string]any{"error": c})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"existing": f.existing, "status": state})
	})
	mux.HandleFunc("/v1/close-evidence", func(w http.ResponseWriter, r *http.Request) {
		f.headers = append(f.headers, r.Header.Clone())
		f.seals = append(f.seals, map[string]string{"entity": r.URL.Query().Get("legal_entity_id"), "period": r.URL.Query().Get("fiscal_period"), "require": r.URL.Query().Get("require")})
		if f.evStatus != 0 {
			w.WriteHeader(f.evStatus)
			return
		}
		_, _ = w.Write([]byte(f.evidence))
	})
	return mux
}

func kernelClient(f *fakeKernelLedger) (*clients.Clients, func()) {
	srv := httptest.NewServer(f.handler())
	c := clients.New("http://unused", srv.URL, "http://unused", "http://unused", "http://unused", "http://unused", "http://unused", "http://unused", zap.NewNop())
	return c, srv.Close
}

func TestKernelCloseEvidenceIsReadAsTheKernelSaysIt(t *testing.T) {
	f := &fakeKernelLedger{evidence: `{"legal_entity_id":"le-1","fiscal_period":"2026-03","ready":false,"blocking_issues":["STAT: revaluation_not_run: 1"]}`}
	c, stop := kernelClient(f)
	defer stop()
	ev, err := c.GetKernelCloseEvidence(context.Background(), "t1", "controller", "le-1", "2026-03", []string{"AR_GL", "AP_GL"})
	if err != nil || ev.Ready || len(ev.BlockingIssues) != 1 {
		t.Fatalf("%+v %v", ev, err)
	}
	if f.seals[0]["entity"] != "le-1" || f.seals[0]["period"] != "2026-03" || f.seals[0]["require"] != "AR_GL,AP_GL" {
		t.Fatalf("%v", f.seals[0])
	}
	h := f.headers[0]
	if h.Get("X-Tenant-Id") != "t1" || h.Get("X-Principal-Id") != "controller" || h.Get("X-Legal-Entity-Id") != "le-1" {
		t.Fatalf("the caller's identity and scope are forwarded: %v", h)
	}
}

func TestKernelCloseEvidenceThatCannotBeReadIsAnError(t *testing.T) {
	for _, st := range []int{http.StatusForbidden, http.StatusInternalServerError, http.StatusServiceUnavailable, http.StatusNotImplemented} {
		f := &fakeKernelLedger{evStatus: st}
		c, stop := kernelClient(f)
		ev, err := c.GetKernelCloseEvidence(context.Background(), "t1", "p", "le-1", "2026-03", nil)
		stop()
		if err == nil || ev != nil || !errors.Is(err, domain.ErrGLServiceUnavailable) {
			t.Fatalf("%d: could not check must be an error, got %+v %v", st, ev, err)
		}
	}
	c := clients.New("http://unused", "http://127.0.0.1:1", "", "", "", "", "", "", zap.NewNop())
	if _, err := c.GetKernelCloseEvidence(context.Background(), "t1", "p", "le-1", "2026-03", nil); !errors.Is(err, domain.ErrGLServiceUnavailable) {
		t.Fatalf("an unreachable kernel: %v", err)
	}
	f := &fakeKernelLedger{evidence: "not json"}
	c, stop := kernelClient(f)
	defer stop()
	if _, err := c.GetKernelCloseEvidence(context.Background(), "t1", "p", "le-1", "2026-03", nil); err == nil {
		t.Fatal("an answer that is not the evidence is an error")
	}
}

func TestKernelSealRequestsAndWhatTheyReport(t *testing.T) {
	f := &fakeKernelLedger{status: map[string]int{"SEAL": http.StatusCreated}}
	c, stop := kernelClient(f)
	defer stop()
	changed, err := c.ApplyKernelPeriodSeal(context.Background(), "t1", "controller", "le-1", "2026-03", "SEAL", "", "", "k-seal")
	if err != nil || !changed {
		t.Fatalf("a new seal: %v %v", changed, err)
	}
	if f.seals[0]["legal_entity_id"] != "le-1" || f.seals[0]["fiscal_period"] != "2026-03" || f.seals[0]["action"] != "SEAL" {
		t.Fatalf("%v", f.seals[0])
	}
	if f.headers[0].Get("Idempotency-Key") != "k-seal" || f.headers[0].Get("X-Request-Id") == "" || f.headers[0].Get("X-Correlation-ID") == "" {
		t.Fatal("a write to the kernel carries its envelope")
	}
	f.existing, f.status["SEAL"] = true, http.StatusOK
	if changed, err = c.ApplyKernelPeriodSeal(context.Background(), "t1", "controller", "le-1", "2026-03", "SEAL", "", "", "k-seal"); err != nil || changed {
		t.Fatalf("a repeat changes nothing: %v %v", changed, err)
	}
	f.existing = false

	// a reopen under authority carries the authority and the reason
	if _, err = c.ApplyKernelPeriodSeal(context.Background(), "t1", "cfo", "le-1", "2026-03", "REOPEN", "reopen-request:r-1", "misposting", "reopen-request:r-1"); err != nil {
		t.Fatal(err)
	}
	last := f.seals[len(f.seals)-1]
	if last["action"] != "REOPEN" || last["authority_ref"] != "reopen-request:r-1" || last["reason"] != "misposting" {
		t.Fatalf("%v", last)
	}
	// a period the kernel never sealed (closed before it kept seals) has nothing to reopen: that is not a failure
	f.status["REOPEN"], f.code = http.StatusConflict, map[string]string{"REOPEN": "state_conflict"}
	if changed, err = c.ApplyKernelPeriodSeal(context.Background(), "t1", "cfo", "le-1", "2026-03", "REOPEN", "a", "r", "k-reopen"); err != nil || changed {
		t.Fatalf("%v %v", changed, err)
	}
	// a refusal or an outage is an error
	f.status["SEAL"] = http.StatusForbidden
	if _, err = c.ApplyKernelPeriodSeal(context.Background(), "t1", "controller", "le-1", "2026-03", "SEAL", "", "", "k-seal"); err == nil {
		t.Fatal("a refused seal must stop the close")
	}
	f.status["SEAL"] = http.StatusServiceUnavailable
	if _, err = c.ApplyKernelPeriodSeal(context.Background(), "t1", "controller", "le-1", "2026-03", "SEAL", "", "", "k-seal"); err == nil {
		t.Fatal("an outage must stop the close")
	}
}

func TestResealFallsBackToSealForAPeriodClosedBeforeSeals(t *testing.T) {
	f := &fakeKernelLedger{status: map[string]int{"RESEAL": http.StatusConflict, "SEAL": http.StatusCreated}, code: map[string]string{"RESEAL": "state_conflict"}}
	c, stop := kernelClient(f)
	defer stop()
	changed, err := c.ApplyKernelPeriodSeal(context.Background(), "t1", "controller", "le-1", "2026-03", "RESEAL", "", "", "k-reseal")
	if err != nil || !changed || len(f.seals) != 2 || f.seals[0]["action"] != "RESEAL" || f.seals[1]["action"] != "SEAL" {
		t.Fatalf("%v %v %v", changed, err, f.seals)
	}
}

// The kernel binds a REOPEN or RESEAL to its Idempotency-Key (tracker ID-14), so the client sends the caller's key, not one of its
// own: only then is a resend of the same command recognised as one. A resend is answered with the seal as it now stands, so a success
// whose seal is not in the state the action leads to is not reported as done.
func TestKernelSealCarriesTheCallersKeyAndChecksTheOutcome(t *testing.T) {
	f := &fakeKernelLedger{}
	c, stop := kernelClient(f)
	defer stop()
	for i := 0; i < 2; i++ {
		if _, err := c.ApplyKernelPeriodSeal(context.Background(), "t1", "cfo", "le-1", "2026-03", "REOPEN", "reopen-request:r-1", "misposting", "reopen-request:r-1"); err != nil {
			t.Fatal(err)
		}
	}
	if f.headers[0].Get("Idempotency-Key") != "reopen-request:r-1" || f.headers[1].Get("Idempotency-Key") != "reopen-request:r-1" {
		t.Fatalf("a resend carries the same key: %q %q", f.headers[0].Get("Idempotency-Key"), f.headers[1].Get("Idempotency-Key"))
	}

	// a REOPEN answered with a seal that is SEALED (replayed after the period was sealed again) did not reopen it
	f.state = map[string]string{"REOPEN": "SEALED", "RESEAL": "REOPENED", "SEAL": "REOPENED"}
	for _, action := range []string{"REOPEN", "RESEAL", "SEAL"} {
		changed, err := c.ApplyKernelPeriodSeal(context.Background(), "t1", "cfo", "le-1", "2026-03", action, "a", "r", "k-"+action)
		if !errors.Is(err, domain.ErrGLServiceUnavailable) || changed {
			t.Fatalf("%s answered in the wrong state must not be reported as done: %v %v", action, changed, err)
		}
	}
	// the RESEAL that falls back to SEAL is checked against the SEAL it became
	f.status = map[string]int{"RESEAL": http.StatusConflict, "SEAL": http.StatusCreated}
	f.code = map[string]string{"RESEAL": "state_conflict"}
	f.state = map[string]string{"SEAL": "SEALED"}
	if changed, err := c.ApplyKernelPeriodSeal(context.Background(), "t1", "controller", "le-1", "2026-03", "RESEAL", "", "", "k-fallback"); err != nil || !changed {
		t.Fatalf("a RESEAL that fell back to a SEAL is done when the period is sealed: %v %v", changed, err)
	}
	// an answer that is not a seal at all is not a success either
	f.status, f.state = nil, map[string]string{"SEAL": ""}
	if _, err := c.ApplyKernelPeriodSeal(context.Background(), "t1", "controller", "le-1", "2026-03", "SEAL", "", "", "k-empty"); !errors.Is(err, domain.ErrGLServiceUnavailable) {
		t.Fatalf("a 200 without a seal state: %v", err)
	}
}

// Tracker XC-15. general-ledger-svc answers 409 for different reasons, and the client must not read any of them as "done". A SEAL
// refused as state_conflict means the period's seal was reopened (an aborted close lifts the seal it took), so a retried close
// seals it again with RESEAL; it used to read the 409 as "already sealed" and close with GL open to postings.
func TestASealOfAReopenedPeriodSealsItAgain(t *testing.T) {
	f := &fakeKernelLedger{status: map[string]int{"SEAL": http.StatusConflict}, code: map[string]string{"SEAL": "state_conflict"}}
	c, stop := kernelClient(f)
	defer stop()
	changed, err := c.ApplyKernelPeriodSeal(context.Background(), "t1", "controller", "le-1", "2026-03", "SEAL", "", "", "period-close:a1:SEAL")
	if err != nil || !changed {
		t.Fatalf("a reopened period is sealed again: %v %v", changed, err)
	}
	if len(f.seals) != 2 || f.seals[0]["action"] != "SEAL" || f.seals[1]["action"] != "RESEAL" {
		t.Fatalf("SEAL, then RESEAL: %v", f.seals)
	}
	if f.headers[1].Get("Idempotency-Key") != "period-close:a1:SEAL" {
		t.Fatalf("the RESEAL is this attempt's command, under its key: %q", f.headers[1].Get("Idempotency-Key"))
	}
	// the RESEAL is checked like any other: answered with a seal that is not SEALED, it is not done
	f.seals, f.headers, f.state = nil, nil, map[string]string{"RESEAL": "REOPENED"}
	if _, err := c.ApplyKernelPeriodSeal(context.Background(), "t1", "controller", "le-1", "2026-03", "SEAL", "", "", "k2"); !errors.Is(err, domain.ErrGLServiceUnavailable) {
		t.Fatalf("a RESEAL answered REOPENED: %v", err)
	}
}

func TestA409ThatIsNotAStateRefusalStopsTheClose(t *testing.T) {
	for _, action := range []string{"SEAL", "RESEAL", "REOPEN"} {
		for name, code := range map[string]string{"key used for another request": "idempotency_key_conflict", "no code": "", "another code": "rule_overlap"} {
			f := &fakeKernelLedger{status: map[string]int{action: http.StatusConflict}}
			if code != "" {
				f.code = map[string]string{action: code}
			}
			c, stop := kernelClient(f)
			changed, err := c.ApplyKernelPeriodSeal(context.Background(), "t1", "controller", "le-1", "2026-03", action, "a", "r", "k-"+action)
			stop()
			if !errors.Is(err, domain.ErrGLServiceUnavailable) || changed || len(f.seals) != 1 {
				t.Errorf("%s, %s: must be an error and try nothing else: %v %v %v", action, name, changed, err, f.seals)
			}
		}
	}
	// both sealing actions refused by state: the seal moved under the request; one switch, then stop
	f := &fakeKernelLedger{status: map[string]int{"SEAL": http.StatusConflict, "RESEAL": http.StatusConflict},
		code: map[string]string{"SEAL": "state_conflict", "RESEAL": "state_conflict"}}
	c, stop := kernelClient(f)
	defer stop()
	if _, err := c.ApplyKernelPeriodSeal(context.Background(), "t1", "controller", "le-1", "2026-03", "SEAL", "", "", "k"); !errors.Is(err, domain.ErrGLServiceUnavailable) || len(f.seals) != 2 {
		t.Fatalf("SEAL then RESEAL both refused: %v %v", err, f.seals)
	}
}
