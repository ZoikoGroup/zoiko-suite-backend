package clients_test

// Tracker TR-16b: the journal's period comes from accounting-period-svc, general-ledger-svc gets the fields it
// requires, and every refusal is told apart from an outage.

import (
	"context"
	"encoding/json"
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

var tr16bDate = time.Date(2027, 3, 31, 23, 59, 59, 0, time.UTC)

func tr16bClient(url string) *clients.TransferClients {
	return clients.NewTransferClients(url, url, url, url, zap.NewNop())
}

func TestTR16b_ResolveAsksForTheEntitysPeriodOnThatDate(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"period_id":"p1","period_key":"FY27-P12","state":"OPEN","posting_allowed":true,"posting_mode":"NORMAL"}`))
	}))
	defer srv.Close()

	p, err := tr16bClient(srv.URL).ResolvePostingPeriod(context.Background(), "tenant-a", "ent-1", tr16bDate)
	if err != nil {
		t.Fatal(err)
	}
	if p.Key != "FY27-P12" || p.Date != "2027-03-31" || !p.PostingAllowed || p.State != "OPEN" {
		t.Fatalf("period %+v", p)
	}
	q := got.URL.Query()
	if got.URL.Path != "/v1/accounting-periods:resolve" || q.Get("legal_entity_id") != "ent-1" || q.Get("date") != "2027-03-31" ||
		q.Get("purpose") != "post" || got.Header.Get("X-Tenant-Id") != "tenant-a" {
		t.Fatalf("request %s %v tenant %q", got.URL.Path, q, got.Header.Get("X-Tenant-Id"))
	}
	// The same question general-ledger-svc's own gate asks: no book or module scope, or the two could name
	// different periods.
	if q.Has("module_scope") || q.Has("book_scope") {
		t.Fatalf("scoped resolve: %v", q)
	}

	// A date given in another zone is still the UTC day of the settlement.
	ist := time.FixedZone("IST", 5*3600+1800)
	if _, err := tr16bClient(srv.URL).ResolvePostingPeriod(context.Background(), "tenant-a", "ent-1", time.Date(2027, 4, 1, 5, 0, 0, 0, ist)); err != nil {
		t.Fatal(err)
	}
	if d := got.URL.Query().Get("date"); d != "2027-03-31" {
		t.Fatalf("date %s, want the UTC day 2027-03-31", d)
	}
}

func TestTR16b_ResolveOutcomes(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		wantErr error
		allowed bool
	}{
		{"closed period is returned, not an error", 200, `{"period_key":"FY27-P12","state":"HARD_CLOSED","posting_allowed":false,"reason":"HARD_CLOSED"}`, nil, false},
		{"no period covers the date", 404, `{"code":"PERIOD_NOT_FOUND","posting_allowed":false}`, domain.ErrAccountingPeriodNotOpen, false},
		{"periods disagree", 409, `{"code":"RULE_AMBIGUOUS","posting_allowed":false}`, domain.ErrAccountingPeriodNotOpen, false},
		{"5xx", 503, `{"code":"DEPENDENCY_UNAVAILABLE","posting_allowed":false}`, domain.ErrAccountingPeriodUnavailable, false},
		{"401", 401, `{"code":"CONTEXT_INVALID"}`, domain.ErrAccountingPeriodUnavailable, false},
		{"no posting_allowed", 200, `{"period_key":"FY27-P12","state":"OPEN"}`, domain.ErrAccountingPeriodUnavailable, false},
		{"no period key", 200, `{"state":"OPEN","posting_allowed":true}`, domain.ErrAccountingPeriodUnavailable, false},
		{"unreadable", 200, `not json`, domain.ErrAccountingPeriodUnavailable, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			}))
			defer srv.Close()
			p, err := tr16bClient(srv.URL).ResolvePostingPeriod(context.Background(), "tenant-a", "ent-1", tr16bDate)
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("err %v, want %v", err, c.wantErr)
				}
				return
			}
			if err != nil || p.PostingAllowed != c.allowed || p.Key != "FY27-P12" {
				t.Fatalf("period %+v err %v", p, err)
			}
		})
	}
}

func TestTR16b_ResolveFailsClosedWithoutAnAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close() // nothing listens there now
	if _, err := tr16bClient(url).ResolvePostingPeriod(context.Background(), "t", "e", tr16bDate); !errors.Is(err, domain.ErrAccountingPeriodUnavailable) {
		t.Fatalf("unreachable: %v", err)
	}
	unconfigured := clients.NewTransferClients(url, url, url, "", zap.NewNop())
	if _, err := unconfigured.ResolvePostingPeriod(context.Background(), "t", "e", tr16bDate); !errors.Is(err, domain.ErrAccountingPeriodUnavailable) {
		t.Fatalf("unconfigured: %v", err)
	}
}

// The body carries every field general-ledger-svc's PostAccountingEvent requires (it answers 400 missing_field
// without transaction_currency and document_date), and the period is REF-05's key, not a calendar month.
func TestTR16b_TheJournalCarriesThePeriodDateAndCurrency(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/postings/events" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"status":"COMMITTED","journal_id":"j-1"}`))
	}))
	defer srv.Close()
	period := domain.PostingPeriod{Key: "FY27-P12", Date: "2027-03-31", State: "OPEN", PostingAllowed: true}
	j, err := tr16bClient(srv.URL).PostTreasuryTransferJournal(context.Background(), "tenant-a", "p-1", "c-1", "ent-1", period, "t-1", "100.00", "JPY", nil)
	if err != nil || j != "j-1" {
		t.Fatalf("journal %q err %v", j, err)
	}
	want := map[string]string{"fiscal_period": "FY27-P12", "transaction_currency": "JPY", "document_date": "2027-03-31",
		"posting_date": "2027-03-31", "source_event_id": "t-1", "legal_entity_id": "ent-1", "correlation_id": "c-1"}
	for k, v := range want {
		if body[k] != v {
			t.Errorf("%s = %v, want %s", k, body[k], v)
		}
	}
}

// general-ledger-svc's refusals of the period are definitive (409 accounting_period_not_open upstream), told apart
// from an outage or any other refusal (503).
func TestTR16b_LedgerPeriodRefusalsAreNotOutages(t *testing.T) {
	cases := []struct {
		status int
		code   string
		want   error
	}{
		{412, "period_locked", domain.ErrAccountingPeriodNotOpen},
		{412, "soft_close_override_required", domain.ErrAccountingPeriodNotOpen},
		{412, "period_not_registered", domain.ErrAccountingPeriodNotOpen},
		{409, "period_ambiguous", domain.ErrAccountingPeriodNotOpen},
		{503, "period_authority_unavailable", domain.ErrGLServiceUnavailable},
		{400, "missing_field", domain.ErrGLServiceUnavailable},
		{412, "something_else", domain.ErrGLServiceUnavailable},
	}
	for _, c := range cases {
		t.Run(c.code, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(`{"error":"` + c.code + `","detail":"x"}`))
			}))
			defer srv.Close()
			_, err := tr16bClient(srv.URL).PostTreasuryTransferJournal(context.Background(), "t", "p", "c", "e",
				domain.PostingPeriod{Key: "FY27-P12", Date: "2027-03-31", PostingAllowed: true}, "t-1", "1", "USD", nil)
			if !errors.Is(err, c.want) {
				t.Fatalf("err %v, want %v", err, c.want)
			}
			if errors.Is(c.want, domain.ErrAccountingPeriodNotOpen) && !strings.Contains(err.Error(), c.code) {
				t.Fatalf("the refusal should name general-ledger-svc's code: %v", err)
			}
		})
	}
}

func TestTR16b_FindTheJournalAlreadyCommitted(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		wantID    string
		wantFound bool
		wantErr   error
	}{
		{"committed", 200, `{"status":"COMMITTED","journal_id":"j-9"}`, "j-9", true, nil},
		{"none", 404, `{"error":"posting_execution_not_found"}`, "", false, nil},
		{"failed execution has no journal", 200, `{"status":"FAILED"}`, "", false, nil},
		{"submitted, not committed", 200, `{"status":"SUBMITTED","journal_id":"j-9"}`, "", false, nil},
		{"outage", 503, `{"error":"store_unavailable"}`, "", false, domain.ErrGLServiceUnavailable},
		{"not allowed to look", 403, `{"error":"forbidden"}`, "", false, domain.ErrGLServiceUnavailable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var q string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v1/postings/by-source" {
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
				q = r.URL.Query().Get("source_event_id")
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			}))
			defer srv.Close()
			id, found, err := tr16bClient(srv.URL).FindTreasuryTransferJournal(context.Background(), "t", "p", "c", "t-1&x=y")
			if !errors.Is(err, c.wantErr) || id != c.wantID || found != c.wantFound {
				t.Fatalf("got %q %v %v", id, found, err)
			}
			if q != "t-1&x=y" {
				t.Fatalf("source_event_id not escaped: %q", q)
			}
		})
	}
}
