package store_test

// BR-01b: a bank statement records cash that actually moved, so every line
// amount and both balances must fit the account currency's ISO 4217 minor
// units on the statement date (currency-registry-svc, REF-02), and every line
// must be in the account currency. Anything else is malformed evidence: BNK-03
// quarantines it with the reason ("ambiguous data must quarantine"; never
// rounded: "Reprocessing never changes original source evidence").

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/banking-connector-svc/internal/domain"
	"zoiko.io/banking-connector-svc/internal/exact"
	"zoiko.io/banking-connector-svc/internal/middleware"
	"zoiko.io/banking-connector-svc/internal/store"
)

var (
	usd = domain.CurrencyRule{Code: "USD", MinorUnits: 2, Known: true}
	bhd = domain.CurrencyRule{Code: "BHD", MinorUnits: 3, Known: true}
	// identityOnly is for the XC-04 tests, which test opening + lines =
	// closing at precisions beyond any real currency: the registry's maximum
	// (6) keeps them testing the identity alone.
	identityOnly = domain.CurrencyRule{Code: "BHD", MinorUnits: 6, Known: true}
)

// seedConnectionIn is a connection whose account currency is currency (what
// BNK-01 resolves for a real connection).
func seedConnectionIn(t *testing.T, ctx context.Context, s *store.PgStore, tenantID, currency string) string {
	t.Helper()
	conn, _, err := s.InitiateConnection(ctx, domain.InitiateConnectionParams{
		TenantID: tenantID, LegalEntityID: "le-x", BankAccountID: "acct-x", BankName: "Test Bank", Currency: currency,
		CreatedByPrincipalID: "auditor-1", CorrelationID: "corr-seed-" + tenantID,
	})
	if err != nil {
		t.Fatalf("seed connection: %v", err)
	}
	return conn.ConnectionID
}

type precisionFixture struct {
	ctx    context.Context
	s      *store.PgStore
	tenant string
	connID string
	text   func(string, ...any) string
	admin  *pgxpool.Pool
}

func newPrecision(t *testing.T, tenant, currency string) *precisionFixture {
	t.Helper()
	admin := openAdminPool(t)
	s := store.NewPgStore(appRolePool(t, admin), store.WithEventRegion("uk"))
	ctx := middleware.WithTenant(context.Background(), tenant)
	f := &precisionFixture{ctx: ctx, s: s, tenant: tenant, connID: seedConnectionIn(t, ctx, s, tenant, currency), admin: admin}
	f.text = func(q string, args ...any) string {
		t.Helper()
		var out string
		if err := admin.QueryRow(ctx, q, args...).Scan(&out); err != nil {
			t.Fatalf("query %q: %v", q, err)
		}
		return out
	}
	return f
}

// ingest takes lines as "amount" (account currency) or "amount CUR".
func (f *precisionFixture) ingest(t *testing.T, hash, opening, closing, lineCurrency string, lines ...string) string {
	t.Helper()
	var ls []domain.StatementLineIn
	for _, l := range lines {
		amount, cur := l, lineCurrency
		if parts := strings.Fields(l); len(parts) == 2 {
			amount, cur = parts[0], parts[1]
		}
		ls = append(ls, domain.StatementLineIn{PostedDate: time.Date(2026, 8, 15, 9, 0, 0, 0, time.UTC),
			Amount: exact.Must(amount), Currency: cur, Description: "line"})
	}
	res, err := f.s.IngestStatement(f.ctx, f.tenant, domain.IngestStatementLinesRequest{
		ConnectionID: f.connID, StatementFormat: domain.FormatBAI2, StatementDate: time.Date(2026, 8, 15, 0, 0, 0, 0, time.UTC),
		ContentHash: hash, OpeningBalance: exact.Must(opening), ClosingBalance: exact.Must(closing), Lines: ls,
	}, "ingestor-1", "corr-"+hash)
	if err != nil {
		t.Fatalf("ingest %s: %v", hash, err)
	}
	return res.Statement.StatementID
}

func (f *precisionFixture) status(t *testing.T, id string) (string, string) {
	t.Helper()
	return f.text(`SELECT status FROM bank_statements WHERE statement_id = $1`, id),
		f.text(`SELECT COALESCE(quarantine_reason, '') FROM bank_statements WHERE statement_id = $1`, id)
}

func (f *precisionFixture) quarantineEvents(t *testing.T, id string) string {
	t.Helper()
	return f.text(`SELECT COUNT(*)::text FROM eventing_outbox WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type LIKE '%quarantined%'`, f.tenant, id)
}

// Amounts within each currency's minor units validate, whatever the stored
// scale (XC-04 stores at least four decimals: 250.0000 is a valid USD amount).
func TestBR01b_AmountsThatFitTheirCurrencyValidate(t *testing.T) {
	for _, c := range []struct {
		cur              string
		rule             domain.CurrencyRule
		opening, closing string
		lines            []string
	}{
		{"JPY", domain.CurrencyRule{Code: "JPY", MinorUnits: 0, Known: true}, "1000", "2500", []string{"1500"}},
		{"USD", usd, "1000.00", "1250", []string{"250.0000", "0"}},
		{"BHD", bhd, "100.000", "112.345", []string{"12.345"}},
		{"CLF", domain.CurrencyRule{Code: "CLF", MinorUnits: 4, Known: true}, "0", "1.2345", []string{"1.2345"}},
		{"USD (empty statement)", usd, "77.10", "77.10", nil},
	} {
		t.Run(c.cur, func(t *testing.T) {
			f := newPrecision(t, "tenant-br01b-ok-"+strings.Fields(c.cur)[0]+fmt.Sprint(len(c.lines)), c.rule.Code)
			id := f.ingest(t, "ok", c.opening, c.closing, c.rule.Code, c.lines...)
			if err := f.s.ValidateStatement(f.ctx, f.tenant, id, "validator-1", "corr", c.rule); err != nil {
				t.Fatalf("must validate: %v", err)
			}
			if st, _ := f.status(t, id); st != domain.StatementValidating {
				t.Fatalf("status %s", st)
			}
		})
	}
}

// An amount with more decimals than its currency allows is malformed
// evidence: QUARANTINED with a reason naming it, the quarantine event emitted,
// and nothing rounded. Each case balances exactly, so XC-04's identity check
// alone would have accepted it.
func TestBR01b_OverPrecisionIsQuarantined(t *testing.T) {
	for name, c := range map[string]struct {
		rule             domain.CurrencyRule
		opening, closing string
		lines            []string
		want             []string
	}{
		"USD line with 3 decimals": {usd, "1000.00", "1250.00", []string{"250.005", "-0.005"},
			[]string{"line 1 amount 250.005 has 3 decimals", "line 2 amount -0.005 has 3 decimals", "USD allows 2"}},
		"JPY line with a fraction": {domain.CurrencyRule{Code: "JPY", MinorUnits: 0, Known: true}, "1000", "2500.5", []string{"1500.5"},
			[]string{"line 1 amount 1500.5 has 1 decimal", "closing_balance 2500.5 has 1 decimal", "JPY allows 0"}},
		"BHD line with 4 decimals": {bhd, "0", "1.2345", []string{"1.2345"},
			[]string{"line 1 amount 1.2345 has 4 decimals", "BHD allows 3"}},
		"only the opening balance": {usd, "1000.001", "1000.001", nil,
			[]string{"opening_balance 1000.001 has 3 decimals", "closing_balance 1000.001 has 3 decimals"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPrecision(t, "tenant-br01b-bad-"+strings.ReplaceAll(name[:8], " ", ""), c.rule.Code)
			id := f.ingest(t, "bad", c.opening, c.closing, c.rule.Code, c.lines...)
			err := f.s.ValidateStatement(f.ctx, f.tenant, id, "validator-1", "corr", c.rule)
			if err != domain.ErrStatementCurrencyInvalid {
				t.Fatalf("err = %v, want ErrStatementCurrencyInvalid", err)
			}
			st, reason := f.status(t, id)
			if st != domain.StatementQuarantine {
				t.Fatalf("status %s, want QUARANTINED", st)
			}
			for _, w := range c.want {
				if !strings.Contains(reason, w) {
					t.Fatalf("reason %q lacks %q", reason, w)
				}
			}
			if f.quarantineEvents(t, id) != "1" {
				t.Fatal("the quarantine must be announced exactly once")
			}
			if len(c.lines) > 0 {
				if got := f.text(`SELECT amount::text FROM bank_statement_lines WHERE statement_id = $1 AND line_seq = 1`, id); exact.Must(got).String() != exact.Must(c.lines[0]).String() {
					t.Fatalf("the evidence must not be rounded: stored %s", got)
				}
			}
		})
	}
}

// A line in another currency than the account is malformed too.
func TestBR01b_LineInAnotherCurrencyIsQuarantined(t *testing.T) {
	f := newPrecision(t, "tenant-br01b-cur", "USD")
	id := f.ingest(t, "cur", "0", "15", "USD", "10", "5 EUR")
	if err := f.s.ValidateStatement(f.ctx, f.tenant, id, "validator-1", "corr", usd); err != domain.ErrStatementCurrencyInvalid {
		t.Fatalf("err = %v", err)
	}
	if st, reason := f.status(t, id); st != domain.StatementQuarantine || !strings.Contains(reason, "line 2 is in EUR, the account currency is USD") {
		t.Fatalf("status %s, reason %q", st, reason)
	}
}

// A currency the registry doesn't know (or with no minor unit in force on
// the statement date) can't be validated: quarantined, with that reason.
func TestBR01b_UnknownCurrencyIsQuarantined(t *testing.T) {
	f := newPrecision(t, "tenant-br01b-unknown", "XTS")
	id := f.ingest(t, "unk", "0", "1", "XTS", "1")
	err := f.s.ValidateStatement(f.ctx, f.tenant, id, "validator-1", "corr", domain.CurrencyRule{Code: "XTS"})
	if err != domain.ErrStatementCurrencyInvalid {
		t.Fatalf("err = %v", err)
	}
	if st, reason := f.status(t, id); st != domain.StatementQuarantine || !strings.Contains(reason, "currency XTS has no ISO 4217 minor unit in currency-registry-svc on 2026-08-15") {
		t.Fatalf("status %s, reason %q", st, reason)
	}
}

// When the amounts are wrong AND the identity fails, the reason says both, so
// the person fixing the file sees everything at once.
func TestBR01b_ReasonNamesEveryProblem(t *testing.T) {
	f := newPrecision(t, "tenant-br01b-both", "USD")
	id := f.ingest(t, "both", "1000.00", "5000.00", "USD", "100.505")
	if err := f.s.ValidateStatement(f.ctx, f.tenant, id, "validator-1", "corr", usd); err != domain.ErrStatementCurrencyInvalid {
		t.Fatalf("err = %v", err)
	}
	_, reason := f.status(t, id)
	for _, w := range []string{"line 1 amount 100.505 has 3 decimals", "does not equal closing_balance"} {
		if !strings.Contains(reason, w) {
			t.Fatalf("reason %q lacks %q", reason, w)
		}
	}
}

// Many bad lines: the reason lists the first five and counts the rest.
func TestBR01b_ReasonIsBounded(t *testing.T) {
	f := newPrecision(t, "tenant-br01b-many", "USD")
	lines := []string{"0.001", "0.002", "0.003", "0.004", "0.005", "0.006", "-0.021"}
	id := f.ingest(t, "many", "0", "0", "USD", lines...)
	if err := f.s.ValidateStatement(f.ctx, f.tenant, id, "validator-1", "corr", usd); err != domain.ErrStatementCurrencyInvalid {
		t.Fatalf("err = %v", err)
	}
	_, reason := f.status(t, id)
	if !strings.Contains(reason, "line 5 amount 0.005") || strings.Contains(reason, "line 6 amount") || !strings.Contains(reason, "and 2 more") {
		t.Fatalf("reason %q: want lines 1-5 and \"and 2 more\"", reason)
	}
}

// A rule for another currency than the account's is a wiring fault: refused,
// the statement stays RECEIVED, nothing announced.
func TestBR01b_RuleForAnotherCurrencyIsRefused(t *testing.T) {
	f := newPrecision(t, "tenant-br01b-wrongrule", "BHD")
	id := f.ingest(t, "wr", "0", "1.234", "BHD", "1.234")
	if err := f.s.ValidateStatement(f.ctx, f.tenant, id, "validator-1", "corr", usd); err != domain.ErrCurrencyRuleMismatch {
		t.Fatalf("err = %v, want ErrCurrencyRuleMismatch", err)
	}
	if st, _ := f.status(t, id); st != domain.StatementReceived || f.quarantineEvents(t, id) != "0" {
		t.Fatalf("status %s: must stay RECEIVED and unannounced", st)
	}
	// The right rule then validates it: the refusal changed nothing.
	if err := f.s.ValidateStatement(f.ctx, f.tenant, id, "validator-1", "corr", bhd); err != nil {
		t.Fatal(err)
	}
}

// What the handler reads to resolve the rule: account currency, statement
// date and status; another tenant's statement is not found.
func TestBR01b_StatementCurrencyContext(t *testing.T) {
	f := newPrecision(t, "tenant-br01b-ctx", "BHD")
	id := f.ingest(t, "ctx", "0", "0", "BHD")
	c, err := f.s.StatementCurrencyContext(f.ctx, f.tenant, id)
	if err != nil {
		t.Fatal(err)
	}
	if c.Currency != "BHD" || !c.StatementDate.Equal(time.Date(2026, 8, 15, 0, 0, 0, 0, time.UTC)) || c.Status != domain.StatementReceived {
		t.Fatalf("got %+v", c)
	}
	other := middleware.WithTenant(context.Background(), "tenant-br01b-other")
	if _, err := f.s.StatementCurrencyContext(other, "tenant-br01b-other", id); err != domain.ErrStatementNotFound {
		t.Fatalf("another tenant: err = %v", err)
	}
	if _, err := f.s.StatementCurrencyContext(f.ctx, f.tenant, "00000000-0000-0000-0000-000000000000"); err != domain.ErrStatementNotFound {
		t.Fatalf("unknown: err = %v", err)
	}
}

// Existing data is report-only (user decision 2026-12-02, as for XC-04): the
// review report lists live statements whose stored figures don't fit their
// account currency, takes the minor units from the registry export (never
// hard-coded), flags a currency missing from it, and changes nothing.
func TestBR01b_ReviewReport(t *testing.T) {
	f := newPrecision(t, "tenant-br01b-report", "USD")
	permissive := domain.CurrencyRule{Code: "USD", MinorUnits: 6, Known: true} // as validation was before BR-01b
	accept := func(id string, rule domain.CurrencyRule) {
		t.Helper()
		if err := f.s.ValidateStatement(f.ctx, f.tenant, id, "v-1", "c", rule); err != nil {
			t.Fatal(err)
		}
		if err := f.s.AcceptStatement(f.ctx, f.tenant, id, "a-1", "c"); err != nil {
			t.Fatal(err)
		}
	}
	good := f.ingest(t, "rep-good", "1000.00", "1250", "USD", "250.0000")
	accept(good, usd)
	old := f.ingest(t, "rep-old", "1000.00", "1250.00", "USD", "250.005", "-0.005")
	accept(old, permissive) // accepted before BR-01b existed
	quarantined := f.ingest(t, "rep-q", "0", "0.001", "USD", "0.001")
	if err := f.s.ValidateStatement(f.ctx, f.tenant, quarantined, "v-1", "c", usd); err != domain.ErrStatementCurrencyInvalid {
		t.Fatalf("setup: %v", err)
	}
	// Another tenant's JPY account: JPY is not in the export below.
	jpyTenant := "tenant-br01b-report-jpy"
	jpyCtx := middleware.WithTenant(context.Background(), jpyTenant)
	jpyConn := seedConnectionIn(t, jpyCtx, f.s, jpyTenant, "JPY")
	jpy, err := f.s.IngestStatement(jpyCtx, jpyTenant, domain.IngestStatementLinesRequest{ConnectionID: jpyConn, StatementFormat: domain.FormatBAI2,
		StatementDate: time.Date(2026, 8, 15, 0, 0, 0, 0, time.UTC), ContentHash: "rep-jpy", OpeningBalance: exact.Must("0"), ClosingBalance: exact.Must("0")}, "i-1", "c-jpy")
	if err != nil {
		t.Fatal(err)
	}

	before := f.text(`SELECT md5(string_agg(statement_id || status || opening_balance::text || closing_balance::text || quarantine_reason, ',' ORDER BY statement_id)) FROM bank_statements`)
	sql, err := os.ReadFile("../../deployments/reports/br01b_statement_minor_units.sql")
	if err != nil {
		t.Fatal(err)
	}
	q := strings.ReplaceAll(string(sql), ":'minor_units'", `'{"USD": 2, "EUR": 2}'`)
	rows, err := f.admin.Query(f.ctx, q)
	if err != nil {
		t.Fatalf("report SQL: %v", err)
	}
	var got []string
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			t.Fatal(err)
		}
		if vals[0] != f.tenant && vals[0] != jpyTenant {
			continue
		}
		got = append(got, fmt.Sprintf("%s|%s|%v|%v", vals[1], vals[6], vals[7], vals[8]))
	}
	rows.Close()
	want := []string{
		old + "|line amount has 3 decimals, USD allows 2|1|250.005",
		old + "|line amount has 3 decimals, USD allows 2|2|-0.005",
		jpy.Statement.StatementID + "|currency missing from the supplied minor units|<nil>|<nil>",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("report rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if after := f.text(`SELECT md5(string_agg(statement_id || status || opening_balance::text || closing_balance::text || quarantine_reason, ',' ORDER BY statement_id)) FROM bank_statements`); after != before {
		t.Fatal("the report must not change any statement")
	}
}
