package bookpop_test

// BR-02b: the book cash balance at the statement date, read from
// general-ledger-svc's account-balances population (one record per currency
// on the cash account). The contract's caller rules come from popclient; these
// tests cover the balance's own checks.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zoiko.io/bank-reconciliation-svc/internal/bookpop"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

type balRec struct {
	RecordID   string            `json:"record_id"`
	Reference  string            `json:"reference"`
	Amount     string            `json:"amount"`
	Currency   string            `json:"currency"`
	Date       string            `json:"date"`
	Attributes map[string]string `json:"attributes"`
}

func bal(account, currency, amount string) balRec {
	return balRec{RecordID: account + ":" + currency, Reference: account, Amount: amount, Currency: currency, Date: "2026-08-14",
		Attributes: map[string]string{"account_code": account, "as_of": "2026-08-15", "entry_count": "3", "max_entry_seq": "9"}}
}

// ledgerBalances serves account-balances from a fixed record set (one page,
// correct declared totals) and records each request.
func ledgerBalances(t *testing.T, recs []balRec) (*httptest.Server, *[]string) {
	t.Helper()
	var reqs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs = append(reqs, r.URL.Path+"?"+r.URL.RawQuery+" principal="+r.Header.Get("X-Principal-Id"))
		totals := map[string]string{}
		for _, x := range recs {
			totals[x.Currency] = x.Amount // one record per currency in these fixtures
		}
		if recs == nil {
			recs = []balRec{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"records": recs, "watermark": "gl13:n=1;entry_seq=9;md5=x",
			"declared_totals": map[string]any{"row_count": len(recs), "totals": totals}})
	}))
	t.Cleanup(srv.Close)
	return srv, &reqs
}

var balQ = bookpop.BalanceQuery{TenantID: "t1", PrincipalID: "freezer-1", LegalEntityID: "le-1", CashAccountCode: "1000", AsOf: "2026-08-15"}

func TestFetchBalance_ReadsTheCashAccountAtTheStatementDate(t *testing.T) {
	srv, reqs := ledgerBalances(t, []balRec{bal("1000", "EUR", "13775.000")})
	b, err := bookpop.NewHTTPSource(srv.URL).FetchBalance(context.Background(), balQ)
	if err != nil {
		t.Fatal(err)
	}
	if b.AccountCode != "1000" || b.AsOf != "2026-08-15" || len(b.Balances) != 1 || b.Balances["EUR"].String() != "13775" ||
		b.Watermark != "gl13:n=1;entry_seq=9;md5=x" || !strings.Contains(b.Source, "account-balances") {
		t.Fatalf("got %+v", b)
	}
	r := (*reqs)[0]
	for _, want := range []string{"/v1/control-populations/account-balances", "account_codes=1000", "normal_balance=DEBIT",
		"as_of=2026-08-15", "legal_entity_id=le-1", "principal=freezer-1"} {
		if !strings.Contains(r, want) {
			t.Fatalf("request %s lacks %s", r, want)
		}
	}
}

// A cash account nobody has posted to has an empty population: a zero balance,
// recorded as no currency rather than invented in one.
func TestFetchBalance_NoPostings_IsEmpty(t *testing.T) {
	srv, _ := ledgerBalances(t, nil)
	b, err := bookpop.NewHTTPSource(srv.URL).FetchBalance(context.Background(), balQ)
	if err != nil || len(b.Balances) != 0 {
		t.Fatalf("got %+v, %v", b, err)
	}
}

// Two currencies on the cash account are both kept (the proof decides what
// that means); the read never nets them.
func TestFetchBalance_TwoCurrencies_BothKept(t *testing.T) {
	srv, _ := ledgerBalances(t, []balRec{bal("1000", "EUR", "10"), bal("1000", "USD", "-3")})
	b, err := bookpop.NewHTTPSource(srv.URL).FetchBalance(context.Background(), balQ)
	if err != nil || len(b.Balances) != 2 || b.Balances["USD"].String() != "-3" {
		t.Fatalf("got %+v, %v", b, err)
	}
}

func TestFetchBalance_OutOfScopeRecords_AreInconsistent(t *testing.T) {
	cases := map[string]balRec{
		"another account":         bal("1100", "EUR", "1"),
		"another cut-off":         func() balRec { r := bal("1000", "EUR", "1"); r.Attributes["as_of"] = "2026-08-16"; return r }(),
		"dated after the cut-off": func() balRec { r := bal("1000", "EUR", "1"); r.Date = "2026-08-16"; return r }(),
		"record id not account:currency": func() balRec {
			r := bal("1000", "EUR", "1")
			r.RecordID = "1000:USD"
			return r
		}(),
		"non-ISO currency": func() balRec { r := bal("1000", "EURO", "1"); return r }(),
	}
	for name, r := range cases {
		t.Run(name, func(t *testing.T) {
			srv, _ := ledgerBalances(t, []balRec{r})
			_, err := bookpop.NewHTTPSource(srv.URL).FetchBalance(context.Background(), balQ)
			if !errors.Is(err, domain.ErrBookSourceInconsistent) {
				t.Fatalf("err = %v, want ErrBookSourceInconsistent", err)
			}
		})
	}
	// The same currency twice is not one balance.
	srv, _ := ledgerBalances(t, []balRec{bal("1000", "EUR", "1"), func() balRec { r := bal("1000", "EUR", "2"); r.RecordID = "1000:EUR"; return r }()})
	if _, err := bookpop.NewHTTPSource(srv.URL).FetchBalance(context.Background(), balQ); !errors.Is(err, domain.ErrBookSourceInconsistent) {
		t.Fatalf("duplicate currency: err = %v", err)
	}
}

func TestFetchBalance_FailsClosed(t *testing.T) {
	for status, want := range map[int]error{http.StatusForbidden: domain.ErrBookSourceForbidden, http.StatusServiceUnavailable: domain.ErrBookSourceUnavailable} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		_, err := bookpop.NewHTTPSource(srv.URL).FetchBalance(context.Background(), balQ)
		srv.Close()
		if !errors.Is(err, want) {
			t.Fatalf("HTTP %d: err = %v, want %v", status, err, want)
		}
	}
	if _, err := bookpop.NewHTTPSource("http://unused").FetchBalance(context.Background(), bookpop.BalanceQuery{TenantID: "t1"}); !errors.Is(err, domain.ErrBookSourceUnavailable) {
		t.Fatalf("missing scope: err = %v", err)
	}
}
