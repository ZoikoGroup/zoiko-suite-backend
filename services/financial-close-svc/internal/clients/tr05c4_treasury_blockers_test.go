package clients_test

// Tracker TR-05c4: treasury's close blockers as the close reads them. Anything but a well-formed answer about this entity
// and day is an error, never "nothing blocks".

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"zoiko.io/financial-close-svc/internal/domain"
)

func treasuryBlockersServer(t *testing.T, status int, body string, got **http.Request) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got != nil {
			*got = r
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

var marchEnd = time.Date(2024, 3, 31, 23, 59, 59, 0, time.UTC)

func TestGetTreasuryCloseBlockers_RequestAndDecode(t *testing.T) {
	var got *http.Request
	srv := treasuryBlockersServer(t, http.StatusOK, `{"legal_entity_id":"le-1","through":"2024-03-31","blockers":[
		{"kind":"LEG_VALUE_DATES_DIFFER","transfer_id":"tr-1","source_legal_entity_id":"le-1","target_legal_entity_id":"le-2",
		 "amount":"100.0000","currency_code":"USD","affects_from":"2024-03-29","debit_value_date":"2024-03-29",
		 "credit_value_date":"2024-04-01","reason":"the legs settled on different bank value dates"}]}`, &got)
	b, err := newClients(t, "http://ledger.invalid").WithBankingURLs(srv.URL, "http://bankrec.invalid").
		GetTreasuryCloseBlockers(t.Context(), "tenant-1", "controller-1", "le-1", marchEnd)
	if err != nil {
		t.Fatal(err)
	}
	if got.URL.Path != "/v1/treasury/close-blockers" || got.URL.Query().Get("legal_entity_id") != "le-1" || got.URL.Query().Get("through") != "2024-03-31" {
		t.Fatalf("request %s", got.URL)
	}
	if got.Header.Get("X-Tenant-Id") != "tenant-1" || got.Header.Get("X-Principal-Id") != "controller-1" {
		t.Fatalf("headers %v", got.Header)
	}
	if len(b) != 1 || b[0].TransferID != "tr-1" || b[0].Kind != domain.TreasuryBlockerLegDatesDiffer || b[0].Amount != "100.0000" ||
		b[0].DebitValueDate == nil || *b[0].DebitValueDate != "2024-03-29" || b[0].CreditValueDate == nil || *b[0].CreditValueDate != "2024-04-01" {
		t.Fatalf("blockers %+v", b)
	}
	// The day is the UTC calendar day of the time given, whatever its zone.
	east := time.FixedZone("UTC+5", 5*3600)
	srv2 := treasuryBlockersServer(t, http.StatusOK, `{"legal_entity_id":"le-1","through":"2024-03-31","blockers":[]}`, &got)
	if b, err := newClients(t, "http://ledger.invalid").WithBankingURLs(srv2.URL, "").
		GetTreasuryCloseBlockers(t.Context(), "t", "p", "le-1", time.Date(2024, 4, 1, 2, 0, 0, 0, east)); err != nil || len(b) != 0 {
		t.Fatalf("empty list: %v %v", b, err)
	}
	if got.URL.Query().Get("through") != "2024-03-31" {
		t.Fatalf("through %s", got.URL.Query().Get("through"))
	}
}

func TestGetTreasuryCloseBlockers_AnythingElseIsAnError(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"forbidden", http.StatusForbidden, `{"error":"forbidden"}`, domain.ErrTreasuryCloseBlockersForbidden},
		{"not deployed", http.StatusNotFound, ``, domain.ErrTreasuryUnavailable},
		{"not configured in treasury", http.StatusServiceUnavailable, `{"error":"transfer_legs_unavailable"}`, domain.ErrTreasuryUnavailable},
		{"not JSON", http.StatusOK, `<html>`, domain.ErrTreasuryUnavailable},
		{"no blocker list", http.StatusOK, `{"legal_entity_id":"le-1","through":"2024-03-31"}`, domain.ErrTreasuryUnavailable},
		{"a null blocker list", http.StatusOK, `{"legal_entity_id":"le-1","through":"2024-03-31","blockers":null}`, domain.ErrTreasuryUnavailable},
		{"another entity", http.StatusOK, `{"legal_entity_id":"le-2","through":"2024-03-31","blockers":[]}`, domain.ErrTreasuryUnavailable},
		{"another day", http.StatusOK, `{"legal_entity_id":"le-1","through":"2024-03-30","blockers":[]}`, domain.ErrTreasuryUnavailable},
		{"a blocker of other entities", http.StatusOK, `{"legal_entity_id":"le-1","through":"2024-03-31","blockers":[
			{"kind":"JOURNAL_HELD","transfer_id":"tr-9","source_legal_entity_id":"le-7","target_legal_entity_id":"le-8"}]}`, domain.ErrTreasuryUnavailable},
		{"a blocker without a transfer", http.StatusOK, `{"legal_entity_id":"le-1","through":"2024-03-31","blockers":[
			{"kind":"JOURNAL_HELD","source_legal_entity_id":"le-1","target_legal_entity_id":"le-2"}]}`, domain.ErrTreasuryUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := treasuryBlockersServer(t, c.status, c.body, nil)
			b, err := newClients(t, "http://ledger.invalid").WithBankingURLs(srv.URL, "").
				GetTreasuryCloseBlockers(t.Context(), "t", "p", "le-1", marchEnd)
			if !errors.Is(err, c.want) || b != nil {
				t.Fatalf("got %v %v, want %v", b, err, c.want)
			}
		})
	}
	// The receiving entity is this one: its blocker counts.
	srv := treasuryBlockersServer(t, http.StatusOK, `{"legal_entity_id":"le-2","through":"2024-03-31","blockers":[
		{"kind":"JOURNAL_HELD","transfer_id":"tr-1","source_legal_entity_id":"le-1","target_legal_entity_id":"le-2"}]}`, nil)
	if b, err := newClients(t, "http://ledger.invalid").WithBankingURLs(srv.URL, "").
		GetTreasuryCloseBlockers(t.Context(), "t", "p", "le-2", marchEnd); err != nil || len(b) != 1 {
		t.Fatalf("receiving entity: %v %v", b, err)
	}
	unset := newClients(t, "http://ledger.invalid")
	if _, err := unset.GetTreasuryCloseBlockers(t.Context(), "t", "p", "le-1", marchEnd); !errors.Is(err, domain.ErrTreasuryUnavailable) {
		t.Fatalf("unconfigured treasury: %v", err)
	}
	if _, err := newClients(t, "http://ledger.invalid").WithBankingURLs("http://127.0.0.1:1", "").
		GetTreasuryCloseBlockers(t.Context(), "t", "p", "le-1", marchEnd); !errors.Is(err, domain.ErrTreasuryUnavailable) {
		t.Fatalf("unreachable treasury: %v", err)
	}
}
