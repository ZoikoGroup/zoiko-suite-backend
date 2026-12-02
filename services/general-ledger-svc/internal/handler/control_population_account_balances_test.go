package handler_test

// BR-02b: the account-balances control population, the BOOK-side balance
// bank-reconciliation-svc's balance proof compares with a statement's closing
// balance ("Statement closing balance = book cash balance +/- approved
// reconciling items", ZS-CONTROL-001 §14). These tests cover the wire
// contract; the arithmetic is tested against Postgres in
// internal/store/control_population_account_balances_integration_test.go.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"zoiko.io/general-ledger-svc/internal/domain"
)

type acctBalStub struct {
	page  *domain.ControlPopulationPage
	err   error
	calls []domain.AccountBalancesQuery
}

func (s *stubStore) QueryAccountBalancesPopulation(_ context.Context, tenantID string, q domain.AccountBalancesQuery) (*domain.ControlPopulationPage, error) {
	s.acctBal.calls = append(s.acctBal.calls, q)
	if s.acctBal.err != nil {
		return nil, s.acctBal.err
	}
	if s.acctBal.page != nil {
		return s.acctBal.page, nil
	}
	return &domain.ControlPopulationPage{}, nil
}

const abBase = "/v1/control-populations/account-balances"

func abURL(extra string) string {
	return abBase + "?legal_entity_id=" + cpEntity + "&account_codes=1000&normal_balance=DEBIT&as_of=2026-08-15" + extra
}

func TestAccountBalances_BadRequests(t *testing.T) {
	cases := map[string]string{
		"missing as_of":               abBase + "?legal_entity_id=" + cpEntity + "&account_codes=1000&normal_balance=DEBIT",
		"empty as_of":                 abBase + "?legal_entity_id=" + cpEntity + "&account_codes=1000&normal_balance=DEBIT&as_of=",
		"as_of not a date":            abBase + "?legal_entity_id=" + cpEntity + "&account_codes=1000&normal_balance=DEBIT&as_of=2026-02-30",
		"as_of wrong format":          abBase + "?legal_entity_id=" + cpEntity + "&account_codes=1000&normal_balance=DEBIT&as_of=15/08/2026",
		"as_of with time":             abBase + "?legal_entity_id=" + cpEntity + "&account_codes=1000&normal_balance=DEBIT&as_of=2026-08-15T00:00:00Z",
		"repeated as_of":              abURL("&as_of=2026-08-16"),
		"missing entity":              abBase + "?account_codes=1000&normal_balance=DEBIT&as_of=2026-08-15",
		"bad entity":                  abBase + "?legal_entity_id=x&account_codes=1000&normal_balance=DEBIT&as_of=2026-08-15",
		"missing account_codes":       abBase + "?legal_entity_id=" + cpEntity + "&normal_balance=DEBIT&as_of=2026-08-15",
		"empty code in list":          abBase + "?legal_entity_id=" + cpEntity + "&account_codes=1000,,1010&normal_balance=DEBIT&as_of=2026-08-15",
		"too many codes":              abBase + "?legal_entity_id=" + cpEntity + "&account_codes=" + codes(21) + "&normal_balance=DEBIT&as_of=2026-08-15",
		"missing normal_balance":      abBase + "?legal_entity_id=" + cpEntity + "&account_codes=1000&as_of=2026-08-15",
		"lower-case normal_balance":   abBase + "?legal_entity_id=" + cpEntity + "&account_codes=1000&normal_balance=debit&as_of=2026-08-15",
		"period_id not allowed":       abURL("&period_id=2026-08"),
		"date_from not allowed":       abURL("&date_from=2026-08-01"),
		"fiscal_period not allowed":   abURL("&fiscal_period=2026-08"),
		"unknown param":               abURL("&bogus=1"),
		"bad limit":                   abURL("&limit=5001"),
		"bad cursor":                  abURL("&cursor=***"),
		"control-character cursor":    abURL("&cursor=" + base64.RawURLEncoding.EncodeToString([]byte("1000\x00USD"))),
		"empty account_codes element": abBase + "?legal_entity_id=" + cpEntity + "&account_codes=&normal_balance=DEBIT&as_of=2026-08-15",
	}
	for name, url := range cases {
		t.Run(name, func(t *testing.T) {
			s := newStubStore()
			resp := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{}), http.MethodGet, url, nil, "svc-1")
			if resp.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d: %s", resp.Code, resp.Body.String())
			}
			if len(s.acctBal.calls) != 0 {
				t.Fatal("store must not be queried for an invalid request")
			}
		})
	}
}

func TestAccountBalances_HappyPath(t *testing.T) {
	s := newStubStore()
	s.acctBal.page = &domain.ControlPopulationPage{
		Records: []domain.ControlPopulationRecord{{
			RecordID: "1000:EUR", Reference: "1000", Amount: "13800.00", Currency: "EUR", Date: "2026-08-15",
			Attributes: map[string]string{"account_code": "1000", "as_of": "2026-08-15", "entry_count": "3", "max_entry_seq": "42"},
		}},
		Watermark:      "gl13:n=1;entry_seq=42;md5=z",
		DeclaredTotals: domain.ControlDeclaredTotals{RowCount: 1, Totals: map[string]string{"EUR": "13800.00"}},
	}
	az := &cpRecordingAuthZ{}
	resp := doRequest(newRouterWithAuthz(s, az), http.MethodGet, abURL("&limit=10"), nil, "svc-1")
	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.Code, resp.Body.String())
	}
	var body wave4Body
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Records) != 1 || body.Records[0].Amount != "13800.00" || body.Watermark != "gl13:n=1;entry_seq=42;md5=z" ||
		body.DeclaredTotals.Totals["EUR"] != "13800.00" {
		t.Fatalf("unexpected body: %s", resp.Body.String())
	}
	if az.action != "GL_CONTROL_POPULATION_READ" {
		t.Fatalf("unexpected authz action %q", az.action)
	}
	c := s.acctBal.calls[0]
	if c.LegalEntityID != cpEntity || len(c.AccountCodes) != 1 || c.AccountCodes[0] != "1000" || c.NormalBalance != "DEBIT" ||
		c.AsOf != "2026-08-15" || c.Limit != 10 || c.AfterRecordID != "" {
		t.Fatalf("unexpected store query: %+v", c)
	}

	// The cursor round-trips the composite record id.
	cur := base64.RawURLEncoding.EncodeToString([]byte("1000:EUR"))
	s2 := newStubStore()
	if resp := doRequest(newRouter(s2, &stubPublisher{}, &stubAuthZ{}), http.MethodGet, abURL("&cursor="+cur), nil, "svc-1"); resp.Code != http.StatusOK {
		t.Fatalf("cursor: %d", resp.Code)
	}
	if s2.acctBal.calls[0].AfterRecordID != "1000:EUR" {
		t.Fatalf("cursor not decoded: %+v", s2.acctBal.calls[0])
	}

	// An account nobody posted to is an empty population ([] not null): the
	// consumer reads that as a zero balance.
	resp = doRequest(newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{}), http.MethodGet, abURL(""), nil, "svc-1")
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(resp.Body.Bytes(), &raw)
	if string(raw["records"]) != "[]" {
		t.Fatalf("empty population encoding wrong: %s", resp.Body.String())
	}
}

func TestAccountBalances_FailsClosed(t *testing.T) {
	s := newStubStore()
	if resp := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{err: domain.ErrAuthorizationDenied}), http.MethodGet, abURL(""), nil, "svc-1"); resp.Code != http.StatusForbidden {
		t.Fatalf("denied: expected 403, got %d", resp.Code)
	}
	if resp := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{err: errors.New("authz down")}), http.MethodGet, abURL(""), nil, "svc-1"); resp.Code != http.StatusServiceUnavailable {
		t.Fatalf("authz down: expected 503, got %d", resp.Code)
	}
	if len(s.acctBal.calls) != 0 {
		t.Fatal("store must not be called when authorization fails")
	}
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	if resp := doRequestAs(r, http.MethodGet, abURL(""), nil, "svc-1", ""); resp.Code != http.StatusUnauthorized {
		t.Fatalf("missing tenant: expected 401, got %d", resp.Code)
	}
	s.acctBal.err = domain.ErrControlPopulationTooLarge
	if resp := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{}), http.MethodGet, abURL(""), nil, "svc-1"); resp.Code != http.StatusUnprocessableEntity {
		t.Fatalf("too large: expected 422, got %d", resp.Code)
	}
	s.acctBal.err = errors.New("db down")
	if resp := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{}), http.MethodGet, abURL(""), nil, "svc-1"); resp.Code != http.StatusServiceUnavailable {
		t.Fatalf("store down: expected 503, got %d", resp.Code)
	}
}
