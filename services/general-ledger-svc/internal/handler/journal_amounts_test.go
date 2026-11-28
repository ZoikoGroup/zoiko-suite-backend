package handler_test

// ZS-DATA-001 D06: journal amounts are exact decimals. A JSON number is never passed through float64, an amount the
// ledger cannot hold exactly is refused rather than rounded by Postgres, and the wire format stays a JSON number.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/general-ledger-svc/internal/domain"
	svcenvelope "zoiko.io/general-ledger-svc/internal/envelope"
	"zoiko.io/general-ledger-svc/internal/handler"
	svcmiddleware "zoiko.io/general-ledger-svc/internal/middleware"
)

// rawJournal is validCreateReq with the two line amounts given as raw JSON, exactly as a client sends them.
func rawJournal(t *testing.T, debit, credit string) map[string]any {
	t.Helper()
	b, _ := json.Marshal(validCreateReq())
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	lines := m["lines"].([]any)
	lines[0].(map[string]any)["debit_amount"] = json.RawMessage(debit)
	lines[1].(map[string]any)["credit_amount"] = json.RawMessage(credit)
	return m
}

func TestCreateJournal_AmountsAreExact(t *testing.T) {
	for name, c := range map[string]struct{ debit, credit, want string }{
		"numbers":                       {`100.30`, `100.3`, "100.3"},
		"strings":                       {`"100.30"`, `"100.3"`, "100.3"},
		"past float64's exact integers": {`9007199254740993`, `"9007199254740993"`, "9007199254740993"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStubStore()
			r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
			rec := doRequest(r, http.MethodPost, "/v1/journals/", rawJournal(t, c.debit, c.credit), "principal-1")
			if rec.Code != http.StatusCreated {
				t.Fatalf("got %d %s", rec.Code, rec.Body.String())
			}
			for _, ls := range s.lines {
				if ls[0].DebitAmount != domain.MustAmount(c.want) || ls[1].CreditAmount != domain.MustAmount(c.want) {
					t.Fatalf("stored %q/%q, want %s exactly", ls[0].DebitAmount, ls[1].CreditAmount, c.want)
				}
			}
			if !strings.Contains(rec.Body.String(), `"debit_amount":`+c.want) {
				t.Errorf("the response must carry the amount as a JSON number: %s", rec.Body.String())
			}
		})
	}
}

// The money columns hold 12 decimals and 26 integer digits (NUMERIC(38,12)): beyond that Postgres would round or
// overflow, so it is refused here. Per-currency precision is the next test's.
func TestCreateJournal_AmountBeyondLedgerPrecisionRefused(t *testing.T) {
	for _, bad := range [][2]string{{`100.0000000000005`, `100.0000000000005`}, {`"1000000000000000000000000000"`, `1`}, {`-5`, `5`}, {`"abc"`, `1`}, {`1e400`, `1`}} {
		s := newStubStore()
		rec := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{}), http.MethodPost, "/v1/journals/", rawJournal(t, bad[0], bad[1]), "principal-1")
		if rec.Code != http.StatusBadRequest || len(s.journals) != 0 {
			t.Errorf("%v: want 400 and nothing stored, got %d (%d journals)", bad, rec.Code, len(s.journals))
		}
	}
}

// fakeCurrency is REF-02: minor units per currency; err makes it unreachable.
type fakeCurrency struct {
	units map[string]int
	err   error
	asked []string
}

func (f *fakeCurrency) MinorUnits(_ context.Context, code string, asOf time.Time) (int, error) {
	f.asked = append(f.asked, code+"@"+asOf.Format("2006-01-02"))
	if f.err != nil {
		return 0, f.err
	}
	return f.units[code], nil
}

func currencyRouter(s *stubStore, c handler.CurrencyUnits) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	r.Use(svcenvelope.MiddlewareWithMode(svcenvelope.ServicePolicy(), svcenvelope.ModeObserve, nil))
	handler.RegisterRoutes(r, handler.New(s, &stubPublisher{}, &stubAuthZ{}, &stubClose{}, zap.NewNop()).WithCurrencyUnits(c))
	return r
}

// The precision belongs to the currency (REF-02), not to the column: USD 2, JPY 0, KWD 3.
func TestCreateJournal_AmountPrecisionIsTheCurrencys(t *testing.T) {
	cur := &fakeCurrency{units: map[string]int{"GBP": 2, "JPY": 0, "KWD": 3}}
	for _, c := range []struct {
		currency, amount string
		status           int
	}{
		{"GBP", `100.25`, http.StatusCreated},
		{"GBP", `100.005`, http.StatusBadRequest},
		{"GBP", `100`, http.StatusCreated},
		{"JPY", `1500`, http.StatusCreated},
		{"JPY", `1500.5`, http.StatusBadRequest},
		{"KWD", `100.125`, http.StatusCreated},
	} {
		s := newStubStore()
		body := rawJournal(t, c.amount, c.amount)
		body["currency_code"] = c.currency
		rec := doRequest(currencyRouter(s, cur), http.MethodPost, "/v1/journals/", body, "principal-1")
		if rec.Code != c.status {
			t.Errorf("%s %s: want %d, got %d %s", c.currency, c.amount, c.status, rec.Code, rec.Body.String())
		}
		if c.status == http.StatusBadRequest && !strings.Contains(rec.Body.String(), "amount_precision_exceeded") {
			t.Errorf("%s %s: want amount_precision_exceeded, got %s", c.currency, c.amount, rec.Body.String())
		}
	}
	if len(cur.asked) == 0 || !strings.HasSuffix(cur.asked[0], "@2026-07-31") {
		t.Errorf("precision is asked as of the posting date, asked %v", cur.asked)
	}
}

// REF-02 not answering refuses the journal; a whole amount needs no lookup at all.
func TestCreateJournal_CurrencyRegistryDownFailsClosed(t *testing.T) {
	cur := &fakeCurrency{err: errors.New("currency registry answered 503")}
	s := newStubStore()
	rec := doRequest(currencyRouter(s, cur), http.MethodPost, "/v1/journals/", rawJournal(t, `100.25`, `100.25`), "principal-1")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "currency_registry_unavailable") || len(s.journals) != 0 {
		t.Fatalf("want 503 and nothing stored, got %d %s", rec.Code, rec.Body.String())
	}
	cur.asked = nil
	if rec := doRequest(currencyRouter(newStubStore(), cur), http.MethodPost, "/v1/journals/", rawJournal(t, `100`, `100`), "principal-1"); rec.Code != http.StatusCreated || len(cur.asked) != 0 {
		t.Fatalf("a whole amount fits every currency without asking: %d, asked %v", rec.Code, cur.asked)
	}
}
