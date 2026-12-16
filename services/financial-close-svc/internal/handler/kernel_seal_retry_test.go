package handler_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/clients"
	"zoiko.io/financial-close-svc/internal/domain"
	"zoiko.io/financial-close-svc/internal/handler"
	"zoiko.io/financial-close-svc/internal/middleware"
)

// sealLedger is general-ledger-svc's POST /v1/period-seals as its store implements it (internal/store/period_seal.go): one seal
// per period, SEALED or REOPENED; SEAL of a sealed period is 200 existing, SEAL of a reopened one 409 state_conflict; REOPEN needs
// SEALED and RESEAL needs REOPENED, else 409 state_conflict; REOPEN and RESEAL are bound to their Idempotency-Key, a replay answers
// the seal as it stands and another request under the key is 409 idempotency_key_conflict. Unlike the stub kernel, it keeps state,
// so a test sees what the ledger is left with.
type sealLedger struct {
	mu     sync.Mutex
	status map[string]string           // period -> SEALED | REOPENED
	keys   map[string]string           // key -> action|period|authority|reason
	calls  []string                    // action per request, in order
	evid   *domain.KernelCloseEvidence // close evidence answer
}

func newSealLedger() *sealLedger {
	return &sealLedger{status: map[string]string{}, keys: map[string]string{}, evid: &domain.KernelCloseEvidence{Ready: true}}
}

func (l *sealLedger) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/period-seals", func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		defer l.mu.Unlock()
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		action, period := b["action"], b["fiscal_period"]
		l.calls = append(l.calls, action)
		refuse := func(code string) {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
		}
		answer := func(st int, existing bool) {
			w.WriteHeader(st)
			_ = json.NewEncoder(w).Encode(map[string]any{"existing": existing, "status": l.status[period]})
		}
		cur, found := l.status[period]
		if action == "REOPEN" || action == "RESEAL" {
			key, req := r.Header.Get("Idempotency-Key"), action+"|"+period+"|"+b["authority_ref"]+"|"+b["reason"]
			if claimed, ok := l.keys[key]; ok {
				if claimed != req {
					refuse("idempotency_key_conflict")
					return
				}
				answer(http.StatusOK, false)
				return
			}
			defer func() {
				if l.status[period] != cur { // the action took effect: its key is claimed
					l.keys[key] = req
				}
			}()
		}
		switch action {
		case "SEAL":
			switch {
			case !found:
				l.status[period] = "SEALED"
				answer(http.StatusCreated, false)
			case cur == "SEALED":
				answer(http.StatusOK, true)
			default:
				refuse("state_conflict")
			}
		case "REOPEN":
			if cur != "SEALED" {
				refuse("state_conflict")
				return
			}
			l.status[period] = "REOPENED"
			answer(http.StatusOK, false)
		case "RESEAL":
			if cur != "REOPENED" {
				refuse("state_conflict")
				return
			}
			l.status[period] = "SEALED"
			answer(http.StatusOK, false)
		}
	})
	mux.HandleFunc("/v1/close-evidence", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(l.evid)
	})
	return mux
}

func (l *sealLedger) state(period string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.status[period]
}

// Tracker XC-15. A close that fails after it sealed the period lifts its seal (REOPEN), so the ledger's seal is REOPENED. The
// retried close sends SEAL, which the ledger refuses with 409 state_conflict. The client used to read any 409 as "already sealed",
// so the retry completed the close while the ledger stayed open to postings: the posting-vs-close race PC-01 closed, back through
// an ordinary retry. Driven through the real client against a ledger that keeps state.
func TestARetriedCloseLeavesTheLedgerSealed(t *testing.T) {
	ledger := newSealLedger()
	srv := httptest.NewServer(ledger.handler())
	defer srv.Close()
	kc := clients.New("http://unused", srv.URL, "http://unused", "http://unused", "http://unused", "http://unused", "http://unused", "http://unused", zap.NewNop())

	s := newStubStore()
	reviewPeriod(s, "fp-1")
	period := s.periods["fp-1"].PeriodName
	cl := closeClients()
	cl.uploadErr = errors.New("vault down") // the first attempt fails after it sealed the period
	r := chi.NewRouter()
	r.Use(middleware.TenantContext())
	handler.RegisterRoutes(r, handler.New(s, &stubAuthZ{}, cl, testSigningKey, zap.NewNop()).SetKernelClose(kc, false, true, nil))

	if rr := doReq(r, http.MethodPost, "/v1/close/periods/fp-1/hard-close", nil, "controller-1"); rr.Code == http.StatusOK {
		t.Fatalf("the first attempt fails: %d", rr.Code)
	}
	if got := ledger.state(period); got != "REOPENED" {
		t.Fatalf("the failed attempt lifts the seal it took: %q", got)
	}

	cl.uploadErr = nil
	rr := doReq(r, http.MethodPost, "/v1/close/periods/fp-1/hard-close", nil, "controller-1")
	if rr.Code != http.StatusOK || s.periods["fp-1"].CloseStatus != domain.PeriodHardClosed {
		t.Fatalf("the retry closes: %d %s", rr.Code, rr.Body.String())
	}
	if got := ledger.state(period); got != "SEALED" {
		t.Fatalf("the period is hard closed but the ledger's seal is %q: postings can still reach it (calls %v)", got, ledger.calls)
	}
	if got := strings.Join(ledger.calls, ","); got != "SEAL,REOPEN,SEAL,RESEAL" {
		t.Fatalf("seal, lift, then the retry seals the reopened period again: %s", got)
	}
}

// The same retry where the second attempt fails too: the seal it took by RESEAL is its own, so it lifts it again, and a third
// attempt can still close.
func TestARetriedCloseThatFailsAgainLiftsTheSealItRetook(t *testing.T) {
	ledger := newSealLedger()
	srv := httptest.NewServer(ledger.handler())
	defer srv.Close()
	kc := clients.New("http://unused", srv.URL, "http://unused", "http://unused", "http://unused", "http://unused", "http://unused", "http://unused", zap.NewNop())

	s := newStubStore()
	reviewPeriod(s, "fp-1")
	period := s.periods["fp-1"].PeriodName
	cl := closeClients()
	cl.uploadErr = errors.New("vault down")
	r := chi.NewRouter()
	r.Use(middleware.TenantContext())
	handler.RegisterRoutes(r, handler.New(s, &stubAuthZ{}, cl, testSigningKey, zap.NewNop()).SetKernelClose(kc, false, true, nil))

	for i := 0; i < 2; i++ {
		if rr := doReq(r, http.MethodPost, "/v1/close/periods/fp-1/hard-close", nil, "controller-1"); rr.Code == http.StatusOK {
			t.Fatalf("attempt %d fails: %d", i+1, rr.Code)
		}
		if got := ledger.state(period); got != "REOPENED" {
			t.Fatalf("attempt %d lifts the seal it took: %q (calls %v)", i+1, got, ledger.calls)
		}
	}
	cl.uploadErr = nil
	if rr := doReq(r, http.MethodPost, "/v1/close/periods/fp-1/hard-close", nil, "controller-1"); rr.Code != http.StatusOK || ledger.state(period) != "SEALED" {
		t.Fatalf("the third attempt closes and seals: %d %q %v", rr.Code, ledger.state(period), ledger.calls)
	}
}
