package bookpop_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/bank-reconciliation-svc/internal/bookpop"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

type rec struct {
	RecordID   string            `json:"record_id"`
	Reference  string            `json:"reference"`
	Amount     string            `json:"amount"`
	Currency   string            `json:"currency"`
	Date       string            `json:"date"`
	Attributes map[string]string `json:"attributes"`
}

type page struct {
	Records        []rec          `json:"records"`
	NextCursor     string         `json:"next_cursor"`
	Watermark      string         `json:"watermark"`
	DeclaredTotals map[string]any `json:"declared_totals,omitempty"`
}

func posting(id, journal, amount string) rec {
	return rec{RecordID: id, Reference: "ref-" + id, Amount: amount, Currency: "EUR", Date: "2026-11-30",
		Attributes: map[string]string{"journal_id": journal, "account_code": "1000"}}
}

func declared(rows int, eur string) map[string]any {
	return map[string]any{"row_count": rows, "totals": map[string]string{"EUR": eur}}
}

var q = bookpop.Query{TenantID: "t1", PrincipalID: "freezer-1", LegalEntityID: "11111111-1111-1111-1111-111111111111",
	CashAccountCode: "1000", StatementDate: "2026-11-30", CorrelationID: "c1"}

// serve answers page i (by cursor "", "c1", "c2", ...) and records the requests.
func serve(t *testing.T, status int, pages ...page) (*httptest.Server, *[]*http.Request) {
	t.Helper()
	var seen []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r)
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		i := 0
		if c := r.URL.Query().Get("cursor"); c != "" {
			i = int(c[1] - '0')
		}
		_ = json.NewEncoder(w).Encode(pages[i])
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func TestFetch_TwoPages_QueryHeadersAndExactItems(t *testing.T) {
	d := declared(3, "3800.004")
	srv, seen := serve(t, http.StatusOK,
		page{Records: []rec{posting("a", "j1", "5000"), posting("b", "j2", "-1200")}, NextCursor: "c1", Watermark: "w1", DeclaredTotals: d},
		page{Records: []rec{posting("c", "j3", "0.004")}, Watermark: "w1", DeclaredTotals: d},
	)
	pop, err := bookpop.NewHTTPSource(srv.URL).Fetch(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if len(pop.Items) != 3 || pop.Watermark != "w1" || pop.CashAccountCode != "1000" {
		t.Fatalf("got %+v", pop)
	}
	if pop.Items[2].Amount.String() != "0.004" || pop.Items[1].JournalID != "j2" {
		t.Fatalf("items not exact: %+v", pop.Items)
	}
	r := (*seen)[0]
	qs := r.URL.Query()
	for k, want := range map[string]string{"account_codes": "1000", "normal_balance": "DEBIT", "date_from": "2026-11-30",
		"date_to": "2026-11-30", "legal_entity_id": q.LegalEntityID} {
		if qs.Get(k) != want {
			t.Errorf("query %s = %q, want %q", k, qs.Get(k), want)
		}
	}
	if r.URL.Path != "/v1/control-populations/account-postings" {
		t.Errorf("path %s", r.URL.Path)
	}
	if r.Header.Get("X-Principal-Id") != "freezer-1" || r.Header.Get("X-Tenant-Id") != "t1" {
		t.Error("the freezing principal and tenant must be forwarded")
	}
	if pop.Source == "" {
		t.Error("the source query must be recorded so the population can be re-read")
	}
}

func TestFetch_EmptyPopulationIsValid(t *testing.T) {
	srv, _ := serve(t, http.StatusOK, page{Records: []rec{}, Watermark: "w0", DeclaredTotals: map[string]any{"row_count": 0, "totals": map[string]string{}}})
	pop, err := bookpop.NewHTTPSource(srv.URL).Fetch(context.Background(), q)
	if err != nil || len(pop.Items) != 0 || pop.Watermark != "w0" {
		t.Fatalf("an empty book day is a valid population: %+v, %v", pop, err)
	}
}

// Every way a source can be untrustworthy fails closed.
func TestFetch_FailsClosed(t *testing.T) {
	d := declared(1, "5000")
	cases := map[string]struct {
		status int
		pages  []page
		want   error
	}{
		"no watermark":          {200, []page{{Records: []rec{posting("a", "j1", "5000")}, DeclaredTotals: d}}, domain.ErrBookSourceInconsistent},
		"no declared totals":    {200, []page{{Records: []rec{posting("a", "j1", "5000")}, Watermark: "w"}}, domain.ErrBookSourceInconsistent},
		"count doesn't tie":     {200, []page{{Records: []rec{posting("a", "j1", "5000")}, Watermark: "w", DeclaredTotals: declared(2, "5000")}}, domain.ErrBookSourceInconsistent},
		"total doesn't tie":     {200, []page{{Records: []rec{posting("a", "j1", "5000")}, Watermark: "w", DeclaredTotals: declared(1, "5000.01")}}, domain.ErrBookSourceInconsistent},
		"watermark moved":       {200, []page{{Records: []rec{posting("a", "j1", "5000")}, NextCursor: "c1", Watermark: "w1", DeclaredTotals: declared(2, "5001")}, {Records: []rec{posting("b", "j2", "1")}, Watermark: "w2", DeclaredTotals: declared(2, "5001")}}, domain.ErrBookSourceInconsistent},
		"cursor stuck":          {200, []page{{Records: []rec{posting("a", "j1", "5000")}, NextCursor: "c0", Watermark: "w", DeclaredTotals: d}}, domain.ErrBookSourceInconsistent},
		"outside the date":      {200, []page{{Records: []rec{func() rec { r := posting("a", "j1", "5000"); r.Date = "2026-11-29"; return r }()}, Watermark: "w", DeclaredTotals: d}}, domain.ErrBookSourceInconsistent},
		"other account":         {200, []page{{Records: []rec{func() rec { r := posting("a", "j1", "5000"); r.Attributes["account_code"] = "1010"; return r }()}, Watermark: "w", DeclaredTotals: d}}, domain.ErrBookSourceInconsistent},
		"no journal":            {200, []page{{Records: []rec{posting("a", "", "5000")}, Watermark: "w", DeclaredTotals: d}}, domain.ErrBookSourceInconsistent},
		"inexact amount":        {200, []page{{Records: []rec{posting("a", "j1", "1/3")}, Watermark: "w", DeclaredTotals: d}}, domain.ErrBookSourceInconsistent},
		"principal not allowed": {http.StatusForbidden, nil, domain.ErrBookSourceForbidden},
		"ledger down":           {http.StatusServiceUnavailable, nil, domain.ErrBookSourceUnavailable},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			srv, _ := serve(t, c.status, c.pages...)
			_, err := bookpop.NewHTTPSource(srv.URL).Fetch(context.Background(), q)
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if !bookpop.IsSourceError(err) {
				t.Fatal("IsSourceError must recognise it")
			}
		})
	}
}

func TestFetch_UnreachableFailsClosed(t *testing.T) {
	_, err := bookpop.NewHTTPSource("http://127.0.0.1:1").Fetch(context.Background(), q)
	if !errors.Is(err, domain.ErrBookSourceUnavailable) {
		t.Fatalf("err = %v", err)
	}
}

// BR-04c: a window read asks for the date range, carries the journal's status,
// reversal link and posting time, and refuses anything outside what it asked.
func TestFetchWindow_RangeAttributesAndRefusals(t *testing.T) {
	wq := bookpop.WindowQuery{TenantID: "t1", PrincipalID: "freezer-1", LegalEntityID: "11111111-1111-1111-1111-111111111111",
		CashAccountCode: "1000", DateFrom: "2026-11-27", DateTo: "2026-11-30", CorrelationID: "c1"}
	early := posting("a", "j1", "250")
	early.Date = "2026-11-28"
	early.Attributes["journal_status"] = "FINALIZED"
	early.Attributes["posted_at"] = "2026-11-28T10:00:00Z"
	rev := posting("b", "j2", "-250")
	rev.Date = "2026-11-29"
	rev.Attributes["reversal_of_journal_id"] = "j1"
	srv, seen := serve(t, http.StatusOK, page{Records: []rec{early, rev}, Watermark: "w1", DeclaredTotals: declared(2, "0")})
	w, err := bookpop.NewHTTPSource(srv.URL).FetchWindow(context.Background(), wq)
	if err != nil {
		t.Fatal(err)
	}
	got := (*seen)[0].URL.Query()
	if got.Get("date_from") != "2026-11-27" || got.Get("date_to") != "2026-11-30" || got.Get("account_codes") != "1000" {
		t.Fatalf("query %v", got)
	}
	if len(w.Items) != 2 || w.Items[0].JournalStatus != "FINALIZED" || w.Items[0].PostedAt != "2026-11-28T10:00:00Z" || w.Items[1].ReversalOf != "j1" {
		t.Fatalf("%+v", w.Items)
	}

	for name, mut := range map[string]func(r *rec){
		"a posting after the window":  func(r *rec) { r.Date = "2026-12-01" },
		"a posting before the window": func(r *rec) { r.Date = "2026-11-26" },
		"another account":             func(r *rec) { r.Attributes["account_code"] = "2000" },
		"no journal":                  func(r *rec) { delete(r.Attributes, "journal_id") },
	} {
		bad := posting("c", "j3", "5")
		bad.Date = "2026-11-29"
		mut(&bad)
		srv, _ := serve(t, http.StatusOK, page{Records: []rec{bad}, Watermark: "w1", DeclaredTotals: declared(1, "5")})
		if _, err := bookpop.NewHTTPSource(srv.URL).FetchWindow(context.Background(), wq); !errors.Is(err, domain.ErrBookSourceInconsistent) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	wq.DateTo = ""
	if _, err := bookpop.NewHTTPSource("http://unused").FetchWindow(context.Background(), wq); !errors.Is(err, domain.ErrBookSourceUnavailable) {
		t.Fatalf("an incomplete query is refused: %v", err)
	}
}

func TestFetchOrigins_CarriesTheRecordedOrigin(t *testing.T) {
	withOrigin := posting("a", "j1", "100")
	withOrigin.Attributes["origin_system"] = "payment-run-svc"
	withOrigin.Attributes["origin_object_type"] = "PAYMENT_INSTRUCTION"
	withOrigin.Attributes["origin_object_id"] = "PI-1"
	noOrigin := posting("b", "j2", "50")
	partial := posting("c", "j3", "5") // a type with no id is not an origin
	partial.Attributes["origin_object_type"] = "PAYMENT_INSTRUCTION"
	srv, _ := serve(t, http.StatusOK, page{Records: []rec{withOrigin, noOrigin, partial}, Watermark: "w1", DeclaredTotals: declared(3, "155")})
	pop, err := bookpop.NewHTTPSource(srv.URL).FetchOrigins(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if len(pop.Records) != 3 || pop.Watermark != "w1" || pop.Source == "" {
		t.Fatalf("%+v", pop)
	}
	if o := pop.Records[0]; o.System != "payment-run-svc" || o.ObjectType != "PAYMENT_INSTRUCTION" || o.ObjectID != "PI-1" || o.Item.JournalID != "j1" {
		t.Fatalf("%+v", o)
	}
	for _, o := range pop.Records[1:] {
		if o.ObjectID != "" || o.ObjectType != "" || o.System != "" {
			t.Fatalf("no recorded origin means none: %+v", o)
		}
	}
}

func TestFetchOrigins_FailsClosedLikeFetch(t *testing.T) {
	bad := posting("a", "j1", "100")
	bad.Date = "2026-12-01"
	srv, _ := serve(t, http.StatusOK, page{Records: []rec{bad}, Watermark: "w1", DeclaredTotals: declared(1, "100")})
	if _, err := bookpop.NewHTTPSource(srv.URL).FetchOrigins(context.Background(), q); !errors.Is(err, domain.ErrBookSourceInconsistent) {
		t.Fatalf("%v", err)
	}
	srv2, _ := serve(t, http.StatusForbidden)
	if _, err := bookpop.NewHTTPSource(srv2.URL).FetchOrigins(context.Background(), q); !errors.Is(err, domain.ErrBookSourceForbidden) {
		t.Fatalf("%v", err)
	}
}
