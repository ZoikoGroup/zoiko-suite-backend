package bankpop_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zoiko.io/bank-reconciliation-svc/internal/bankpop"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

const day = "2026-11-30"

type rec struct {
	RecordID   string            `json:"record_id"`
	Reference  string            `json:"reference"`
	Amount     string            `json:"amount"`
	Currency   string            `json:"currency"`
	Date       string            `json:"date"`
	Attributes map[string]string `json:"attributes"`
}

// stmt is a statement with no activity (opening = closing = 100).
func stmt(id, status string) rec { return stmtBal(id, status, "100", "100") }

// stmtBal is a statement with the given opening and closing balance (the
// closing balance is the record amount, the opening an attribute).
func stmtBal(id, status, opening, closing string) rec {
	return rec{RecordID: id, Reference: "a1|" + day, Amount: closing, Currency: "EUR", Date: day,
		Attributes: map[string]string{"bank_account_id": "a1", "status": status, "opening_balance": opening}}
}

func line(id, stmtID, status, amount string) rec {
	return rec{RecordID: id, Reference: "ref-" + id, Amount: amount, Currency: "EUR", Date: day,
		Attributes: map[string]string{"bank_account_id": "a1", "statement_id": stmtID, "statement_status": status,
			"line_seq": "1", "posted_date": day, "canonical_transaction_id": ""}}
}

// connector serves the two populations from fixed record sets, each a single
// page with correct declared totals.
func connector(t *testing.T, stmts, lines []rec) (*httptest.Server, *[]string) {
	t.Helper()
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path+"?"+r.URL.RawQuery)
		recs := stmts
		if strings.HasSuffix(r.URL.Path, "/bank-statement-lines") {
			recs = lines
		}
		totals := map[string]float64{}
		for _, x := range recs {
			var f float64
			_ = json.Unmarshal([]byte(x.Amount), &f)
			totals[x.Currency] += f
		}
		ts := map[string]string{}
		for c, v := range totals {
			b, _ := json.Marshal(v)
			ts[c] = string(b)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"records": recs, "watermark": "wm-" + r.URL.Path[len(r.URL.Path)-5:],
			"declared_totals": map[string]any{"row_count": len(recs), "totals": ts}})
	}))
	t.Cleanup(srv.Close)
	return srv, &paths
}

var q = bankpop.Query{TenantID: "t1", PrincipalID: "freezer-1", LegalEntityID: "le-1", BankAccountID: "a1", StatementDate: day}

func TestFetch_AcceptedStatementLines(t *testing.T) {
	srv, paths := connector(t,
		[]rec{stmtBal("s-ok", "ACCEPTED", "10000", "13800"), stmt("s-bad", "QUARANTINED")},
		[]rec{line("l1", "s-ok", "ACCEPTED", "5000"), line("l2", "s-ok", "ACCEPTED", "-1200"), line("l3", "s-bad", "QUARANTINED", "7")})
	pop, err := bankpop.NewHTTPSource(srv.URL).Fetch(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if pop.StatementID != "s-ok" || len(pop.Lines) != 2 || pop.Lines[1].Amount.String() != "-1200" {
		t.Fatalf("got %+v", pop)
	}
	// BR-02b: the statement's own balances travel with its lines (the
	// quarantined statement's line is not part of the identity).
	if pop.Currency != "EUR" || pop.OpeningBalance.String() != "10000" || pop.ClosingBalance.String() != "13800" {
		t.Fatalf("statement balances: %q %q %q", pop.Currency, pop.OpeningBalance, pop.ClosingBalance)
	}
	if len(pop.Excluded) != 1 || pop.Excluded[0].StatementID != "s-bad" || pop.Excluded[0].LineCount != 1 {
		t.Fatalf("the quarantined statement must be recorded as excluded with its line count: %+v", pop.Excluded)
	}
	if !strings.Contains(pop.Watermark, "statements=") || !strings.Contains(pop.Watermark, ";lines=") || pop.Source == "" {
		t.Fatalf("both watermarks and the query must be recorded: %q / %q", pop.Watermark, pop.Source)
	}
	for _, p := range *paths {
		for _, want := range []string{"bank_account_id=a1", "date_from=" + day, "date_to=" + day, "legal_entity_id=le-1"} {
			if !strings.Contains(p, want) {
				t.Fatalf("request %s lacks %s", p, want)
			}
		}
	}
}

// A no-activity day: one ACCEPTED statement, zero lines. Valid, not missing.
func TestFetch_EmptyAcceptedStatement(t *testing.T) {
	srv, _ := connector(t, []rec{stmt("s-ok", "ACCEPTED")}, []rec{})
	pop, err := bankpop.NewHTTPSource(srv.URL).Fetch(context.Background(), q)
	if err != nil || pop.StatementID != "s-ok" || len(pop.Lines) != 0 {
		t.Fatalf("got %+v, %v", pop, err)
	}
}

func TestFetch_StatementRules(t *testing.T) {
	cases := map[string]struct {
		stmts, lines []rec
		want         error
	}{
		"no statement":            {nil, nil, domain.ErrStatementMissing},
		"only a quarantined one":  {[]rec{stmt("s1", "QUARANTINED")}, nil, domain.ErrStatementMissing},
		"received, not accepted":  {[]rec{stmt("s1", "RECEIVED")}, nil, domain.ErrStatementNotAccepted},
		"validating":              {[]rec{stmt("s1", "ACCEPTED"), stmt("s2", "VALIDATING")}, nil, domain.ErrStatementNotAccepted},
		"two accepted":            {[]rec{stmt("s1", "ACCEPTED"), stmt("s2", "ACCEPTED")}, nil, domain.ErrStatementAmbiguous},
		"unknown status":          {[]rec{stmt("s1", "PARSED")}, nil, domain.ErrBankSourceInconsistent},
		"statement other account": {[]rec{func() rec { r := stmt("s1", "ACCEPTED"); r.Attributes["bank_account_id"] = "a2"; return r }()}, nil, domain.ErrBankSourceInconsistent},
		"line other date":         {[]rec{stmt("s1", "ACCEPTED")}, []rec{func() rec { r := line("l1", "s1", "ACCEPTED", "1"); r.Date = "2026-11-29"; return r }()}, domain.ErrBankSourceInconsistent},
		"line of unseen statement (ingested between the reads)": {[]rec{stmt("s1", "ACCEPTED")}, []rec{line("l1", "s9", "ACCEPTED", "1")}, domain.ErrBankSourceInconsistent},
		"statement changed status between the reads":            {[]rec{stmt("s1", "ACCEPTED")}, []rec{line("l1", "s1", "QUARANTINED", "1")}, domain.ErrBankSourceInconsistent},
		"non-ISO currency": {[]rec{stmt("s1", "ACCEPTED")}, []rec{func() rec { r := line("l1", "s1", "ACCEPTED", "1"); r.Currency = "EURO"; return r }()}, domain.ErrBankSourceInconsistent},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			srv, _ := connector(t, c.stmts, c.lines)
			_, err := bankpop.NewHTTPSource(srv.URL).Fetch(context.Background(), q)
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
		})
	}
}

func TestFetch_SourceFailuresFailClosed(t *testing.T) {
	for status, want := range map[int]error{http.StatusForbidden: domain.ErrBankSourceForbidden, http.StatusBadGateway: domain.ErrBankSourceUnavailable} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		_, err := bankpop.NewHTTPSource(srv.URL).Fetch(context.Background(), q)
		srv.Close()
		if !errors.Is(err, want) {
			t.Fatalf("HTTP %d: err = %v, want %v", status, err, want)
		}
	}
}

// BR-02b: the frozen bank side must satisfy opening + lines = closing exactly
// (Banking spec §9; ZS-CONTROL-001 §14). BNK-03 already guards this at
// acceptance (XC-04); re-checking what was actually read means a statement
// whose lines and balances disagree can never become a balance proof's
// evidence. Anything that prevents the check is inconsistent too.
func TestFetch_StatementBalanceIdentity(t *testing.T) {
	ok := func(stmts, lines []rec) {
		t.Helper()
		srv, _ := connector(t, stmts, lines)
		if _, err := bankpop.NewHTTPSource(srv.URL).Fetch(context.Background(), q); err != nil {
			t.Fatalf("a consistent statement must be accepted: %v", err)
		}
	}
	ok([]rec{stmtBal("s1", "ACCEPTED", "0.001", "0.004")}, []rec{line("l1", "s1", "ACCEPTED", "0.001"), line("l2", "s1", "ACCEPTED", "0.002")})
	ok([]rec{stmtBal("s1", "ACCEPTED", "-50", "-50")}, nil) // overdrawn, no activity

	cases := map[string]struct{ stmts, lines []rec }{
		"one cent out": {[]rec{stmtBal("s1", "ACCEPTED", "10000", "13800.01")},
			[]rec{line("l1", "s1", "ACCEPTED", "5000"), line("l2", "s1", "ACCEPTED", "-1200")}},
		"one thousandth out": {[]rec{stmtBal("s1", "ACCEPTED", "0.001", "0.003")},
			[]rec{line("l1", "s1", "ACCEPTED", "0.001"), line("l2", "s1", "ACCEPTED", "0.002")}},
		"empty statement whose balances moved": {[]rec{stmtBal("s1", "ACCEPTED", "100", "100.5")}, nil},
		"no opening balance (older connector)": {[]rec{func() rec { r := stmt("s1", "ACCEPTED"); delete(r.Attributes, "opening_balance"); return r }()}, nil},
		"malformed opening balance":            {[]rec{stmtBal("s1", "ACCEPTED", "1,000.00", "1000")}, nil},
		"line in another currency": {[]rec{stmtBal("s1", "ACCEPTED", "0", "5")},
			[]rec{func() rec { r := line("l1", "s1", "ACCEPTED", "5"); r.Currency = "USD"; return r }()}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			srv, _ := connector(t, c.stmts, c.lines)
			_, err := bankpop.NewHTTPSource(srv.URL).Fetch(context.Background(), q)
			if !errors.Is(err, domain.ErrBankSourceInconsistent) {
				t.Fatalf("err = %v, want ErrBankSourceInconsistent", err)
			}
		})
	}
}
