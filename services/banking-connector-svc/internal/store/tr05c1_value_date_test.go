//go:build integration

package store_test

// TR-05c1: a statement line carries the bank's value date beside its booking date, and every read and event that
// carries the line's facts carries it too. A line the bank gave no value date for has none, wherever it is read: the
// booking date is never put in its place (ZS-FIN-CTO-003 Q18 "do not fabricate date").

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/banking-connector-svc/internal/domain"
	"zoiko.io/banking-connector-svc/internal/exact"
	"zoiko.io/banking-connector-svc/internal/middleware"
	"zoiko.io/banking-connector-svc/internal/store"
)

func strp(s string) *string { return &s }

func valueOf(p *string) string {
	if p == nil {
		return "<none>"
	}
	return *p
}

type vdFx struct {
	t      *testing.T
	admin  *pgxpool.Pool
	app    *pgxpool.Pool
	s      *store.PgStore
	tenant string
	ctx    context.Context
	conn   string
}

func newVDFx(t *testing.T, tenant string) *vdFx {
	t.Helper()
	admin := openAdminPool(t)
	app := appRolePool(t, admin)
	s := store.NewPgStore(app, store.WithEventRegion("uk"))
	ctx := middleware.WithTenant(context.Background(), tenant)
	f := &vdFx{t: t, admin: admin, app: app, s: s, tenant: tenant, ctx: ctx, conn: seedConnection(t, ctx, s, tenant)}
	for _, code := range []string{"DR", "CR"} {
		if _, err := s.CreateTransactionMapping(ctx, domain.CreateTransactionMappingParams{TenantID: tenant, BankCode: code, Category: code, ActorPrincipalID: "ops"}); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

var booked = time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)

// ingest stores one statement whose lines are given by value date (nil: the bank gave none) and bank code.
func (f *vdFx) ingest(hash string, lines ...domain.StatementLineIn) *domain.IngestStatementResult {
	f.t.Helper()
	sum := new(big.Rat)
	for i := range lines {
		lines[i].PostedDate, lines[i].Currency = booked, "USD"
		sum.Add(sum, lines[i].Amount.Rat())
	}
	total := exact.Must(sum.FloatString(2))
	res, err := f.s.IngestStatement(f.ctx, f.tenant, domain.IngestStatementLinesRequest{
		ConnectionID: f.conn, StatementFormat: domain.FormatBAI2, StatementDate: booked, ContentHash: hash,
		OpeningBalance: exact.Must("0"), ClosingBalance: total, Lines: lines,
	}, "auditor-1", "")
	if err != nil {
		f.t.Fatalf("ingest: %v", err)
	}
	return res
}

func (f *vdFx) accept(statementID string) {
	f.t.Helper()
	if err := f.s.ValidateStatement(f.ctx, f.tenant, statementID, "actor", "c", usd); err != nil {
		f.t.Fatal(err)
	}
	if err := f.s.AcceptStatement(f.ctx, f.tenant, statementID, "actor", "c"); err != nil {
		f.t.Fatal(err)
	}
}

func (f *vdFx) normalize(lineID string) *domain.CanonicalTransaction {
	f.t.Helper()
	res, err := f.s.NormalizeTransaction(f.ctx, domain.NormalizeTransactionParams{TenantID: f.tenant, StatementLineID: lineID, Counterparty: "cp", ActorPrincipalID: "ops"})
	if err != nil || res.Transaction == nil {
		f.t.Fatalf("normalize: %v %+v", err, res)
	}
	return res.Transaction
}

// eventData is the data member of every outbox event of the given type for one aggregate, oldest first.
func (f *vdFx) eventData(aggregate, suffix string) []map[string]any {
	f.t.Helper()
	rows, err := f.admin.Query(f.ctx, `SELECT convert_from(payload, 'UTF8') FROM eventing_outbox
		WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type LIKE '%'||$3 ORDER BY created_at`, f.tenant, aggregate, suffix)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			f.t.Fatal(err)
		}
		var wire struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal([]byte(payload), &wire); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, wire.Data)
	}
	return out
}

// valueDateIn says what an event's data carries as key: the date, or "<none>" when the key is absent. An event
// never carries a value date of null or "" in place of absent.
func valueDateIn(t *testing.T, data map[string]any, key string) string {
	t.Helper()
	v, ok := data[key]
	if !ok {
		return "<none>"
	}
	s, isString := v.(string)
	if !isString || s == "" {
		t.Fatalf("%s must be a date or absent, got %#v", key, v)
	}
	return s
}

// The value date the bank gave goes with the line everywhere its facts go; a line without one has none anywhere.
func TestTR05c1_TheValueDateTravelsWithTheLineAndAMissingOneStaysMissing(t *testing.T) {
	f := newVDFx(t, "tenant-tr05c1-travel")
	res := f.ingest("vd-1",
		domain.StatementLineIn{Amount: exact.Must("-400.00"), BankCode: "DR", RawReference: "E2E-1", ValueDate: strp("2026-11-28")},
		domain.StatementLineIn{Amount: exact.Must("150.00"), BankCode: "CR", RawReference: "E2E-2"},
	)
	if got := []string{valueOf(res.Lines[0].ValueDate), valueOf(res.Lines[1].ValueDate)}; got[0] != "2026-11-28" || got[1] != "<none>" {
		t.Fatalf("ingested lines carry %v, want [2026-11-28 <none>]", got)
	}
	// A replayed upload answers with the stored lines, value dates included.
	replay := f.ingest("vd-1",
		domain.StatementLineIn{Amount: exact.Must("-400.00"), BankCode: "DR", RawReference: "E2E-1", ValueDate: strp("2026-11-28")},
		domain.StatementLineIn{Amount: exact.Must("150.00"), BankCode: "CR", RawReference: "E2E-2"},
	)
	if replay.Created || valueOf(replay.Lines[0].ValueDate) != "2026-11-28" || replay.Lines[1].ValueDate != nil {
		t.Fatalf("replay: created=%v value dates %s / %s", replay.Created, valueOf(replay.Lines[0].ValueDate), valueOf(replay.Lines[1].ValueDate))
	}
	ingested := f.eventData(res.Statement.StatementID, "bank-statement.ingested")
	if len(ingested) != 1 {
		t.Fatalf("ingested events: %d", len(ingested))
	}
	lines := ingested[0]["lines"].([]any)
	if a, b := valueDateIn(t, lines[0].(map[string]any), "value_date"), valueDateIn(t, lines[1].(map[string]any), "value_date"); a != "2026-11-28" || b != "<none>" {
		t.Fatalf("ingested event lines carry %s / %s", a, b)
	}

	dated, undated := f.normalize(res.Lines[0].LineID), f.normalize(res.Lines[1].LineID)
	if valueOf(dated.ValueDate) != "2026-11-28" || undated.ValueDate != nil {
		t.Fatalf("canonical value dates %s / %s", valueOf(dated.ValueDate), valueOf(undated.ValueDate))
	}
	// Normalized before acceptance: confirmed by AcceptStatement.
	f.accept(res.Statement.StatementID)

	for _, c := range []struct {
		txn  *domain.CanonicalTransaction
		want string
	}{{dated, "2026-11-28"}, {undated, "<none>"}} {
		got, err := f.s.GetCanonicalTransaction(f.ctx, f.tenant, c.txn.TransactionID)
		if err != nil || valueOf(got.ValueDate) != c.want {
			t.Fatalf("GetCanonicalTransaction: %v %s, want %s", err, valueOf(got.ValueDate), c.want)
		}
		if !got.TransactionDate.Equal(booked) {
			t.Fatalf("the booking date changed: %v", got.TransactionDate)
		}
		lineage, err := f.s.GetRawLineage(f.ctx, f.tenant, c.txn.TransactionID)
		if err != nil || valueOf(lineage.ValueDate) != c.want {
			t.Fatalf("GetRawLineage: %v %s, want %s", err, valueOf(lineage.ValueDate), c.want)
		}
		for _, suffix := range []string{"canonical-transaction.normalized", "canonical-transaction.confirmed"} {
			ev := f.eventData(c.txn.TransactionID, suffix)
			if len(ev) != 1 || valueDateIn(t, ev[0], "value_date") != c.want {
				t.Fatalf("%s for %s: %d event(s), %v", suffix, c.want, len(ev), ev)
			}
		}
	}
	page, err := f.s.ListCanonicalTransactions(f.ctx, domain.ListTransactionsQuery{LegalEntityID: "le-x", Limit: 10})
	if err != nil || len(page.Transactions) != 2 {
		t.Fatalf("list: %v %+v", err, page)
	}
	seen := map[string]string{}
	for _, it := range page.Transactions {
		seen[it.TransactionID] = valueOf(it.ValueDate)
	}
	if seen[dated.TransactionID] != "2026-11-28" || seen[undated.TransactionID] != "<none>" {
		t.Fatalf("list value dates %v", seen)
	}
}

// A re-normalization and an approved mapping exception build a new canonical row from the line: the value date
// comes with it. Confirmation of the superseding row (statement already accepted) carries it too.
func TestTR05c1_ReNormalizationAndAnApprovedExceptionKeepTheLinesValueDate(t *testing.T) {
	f := newVDFx(t, "tenant-tr05c1-renorm")
	res := f.ingest("vd-2",
		domain.StatementLineIn{Amount: exact.Must("-75.00"), BankCode: "DR", ValueDate: strp("2026-12-01")},
		domain.StatementLineIn{Amount: exact.Must("-25.00"), BankCode: "UNMAPPED", ValueDate: strp("2026-11-29")},
	)
	f.accept(res.Statement.StatementID)
	first := f.normalize(res.Lines[0].LineID)
	second, err := f.s.ReNormalizeTransaction(f.ctx, domain.ReNormalizeTransactionParams{TenantID: f.tenant, PriorTransactionID: first.TransactionID,
		Category: "FEES", Counterparty: "cp", ActorPrincipalID: "ops-2"})
	if err != nil || valueOf(second.ValueDate) != "2026-12-01" {
		t.Fatalf("re-normalized: %v %s", err, valueOf(second.ValueDate))
	}
	if ev := f.eventData(second.TransactionID, "canonical-transaction.confirmed"); len(ev) != 1 || valueDateIn(t, ev[0], "value_date") != "2026-12-01" {
		t.Fatalf("superseding confirmation: %v", ev)
	}

	q, err := f.s.NormalizeTransaction(f.ctx, domain.NormalizeTransactionParams{TenantID: f.tenant, StatementLineID: res.Lines[1].LineID, ActorPrincipalID: "ops"})
	if err != nil || q.QuarantinedException == nil {
		t.Fatalf("expected a mapping exception: %v %+v", err, q)
	}
	approved, err := f.s.ApproveMappingException(f.ctx, domain.ApproveMappingExceptionParams{TenantID: f.tenant, ExceptionID: q.QuarantinedException.ExceptionID,
		Category: "FEES", Counterparty: "cp", ApproverPrincipalID: "checker"})
	if err != nil || valueOf(approved.ValueDate) != "2026-11-29" {
		t.Fatalf("approved exception: %v %s", err, valueOf(approved.ValueDate))
	}
	if ev := f.eventData(q.QuarantinedException.ExceptionID, "mapping-exception.approved"); len(ev) != 1 || valueDateIn(t, ev[0], "value_date") != "2026-11-29" {
		t.Fatalf("approved event: %v", ev)
	}
}

// Only a calendar date written YYYY-MM-DD is stored; anything else refuses the whole statement and writes nothing.
func TestTR05c1_AValueDateThatIsNotACalendarDateRefusesTheStatement(t *testing.T) {
	f := newVDFx(t, "tenant-tr05c1-bad")
	for i, bad := range []string{"2026-02-30", "30/11/2026", "2026-11-30T00:00:00Z", " 2026-11-30", "", "2026-1-3", "0099-01-01", "Nov 30 2026"} {
		_, err := f.s.IngestStatement(f.ctx, f.tenant, domain.IngestStatementLinesRequest{
			ConnectionID: f.conn, StatementFormat: domain.FormatBAI2, StatementDate: booked, ContentHash: "bad-" + string(rune('a'+i)),
			OpeningBalance: exact.Must("0"), ClosingBalance: exact.Must("-1.00"),
			Lines: []domain.StatementLineIn{
				{PostedDate: booked, Amount: exact.Must("0.00"), Currency: "USD", BankCode: "DR", ValueDate: strp("2026-11-30")},
				{PostedDate: booked, Amount: exact.Must("-1.00"), Currency: "USD", BankCode: "DR", ValueDate: strp(bad)},
			},
		}, "auditor-1", "")
		if !errors.Is(err, domain.ErrInvalidValueDate) || !strings.Contains(err.Error(), "lines[1]") {
			t.Fatalf("%q: got %v, want ErrInvalidValueDate naming lines[1]", bad, err)
		}
	}
	var n int
	if err := f.admin.QueryRow(f.ctx, `SELECT count(*) FROM bank_statements WHERE tenant_id = $1`, f.tenant).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a refused statement left %d statement(s) behind (%v)", n, err)
	}
}

// asApp runs fn as the application role inside a transaction scoped to the tenant, and rolls it back.
func (f *vdFx) asApp(fn func(tx pgx.Tx) error) error {
	tx, err := f.app.Begin(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	if _, err := tx.Exec(f.ctx, `SELECT set_config('app.tenant_id', $1, true)`, f.tenant); err != nil {
		f.t.Fatal(err)
	}
	return fn(tx)
}

// The database holds the rule on its own: a canonical row's value date is its line's, a settlement's is its
// transaction's, and neither can be edited afterwards. Run as the application role, not a superuser.
func TestTR05c1_TheDatabaseRefusesAValueDateThatIsNotTheLines(t *testing.T) {
	f := newVDFx(t, "tenant-tr05c1-db")
	res := f.ingest("vd-db",
		domain.StatementLineIn{Amount: exact.Must("10.00"), BankCode: "CR", ValueDate: strp("2026-11-27")},
		domain.StatementLineIn{Amount: exact.Must("5.00"), BankCode: "CR"},
	)
	dated, undated := res.Lines[0].LineID, res.Lines[1].LineID
	insert := `INSERT INTO bank_transactions_canonical (transaction_id, tenant_id, statement_line_id, transaction_date, amount, currency, value_date)
		VALUES (gen_random_uuid()::text, $1, $2, $3, 10, 'USD', $4::date)`
	for _, c := range []struct {
		name, line string
		value      *string
	}{
		{"another date", dated, strp("2026-11-30")},
		{"none for a dated line", dated, nil},
		{"one for an undated line", undated, strp("2026-11-30")},
	} {
		err := f.asApp(func(tx pgx.Tx) error {
			_, err := tx.Exec(f.ctx, insert, f.tenant, c.line, booked, c.value)
			return err
		})
		if err == nil || !strings.Contains(err.Error(), "differs from its statement line") {
			t.Fatalf("%s: got %v, want the insert guard's refusal", c.name, err)
		}
	}
	for _, c := range []struct {
		line  string
		value *string
	}{{dated, strp("2026-11-27")}, {undated, nil}} {
		if err := f.asApp(func(tx pgx.Tx) error {
			_, err := tx.Exec(f.ctx, insert, f.tenant, c.line, booked, c.value)
			return err
		}); err != nil {
			t.Fatalf("the line's own value date (%s) must be accepted: %v", valueOf(c.value), err)
		}
	}

	if err := f.asApp(func(tx pgx.Tx) error {
		_, err := tx.Exec(f.ctx, `UPDATE bank_statement_lines SET value_date = '2026-11-01' WHERE line_id = $1`, undated)
		return err
	}); err == nil {
		t.Fatal("a statement line's value date was edited")
	}
	txn := f.normalize(dated)
	if err := f.asApp(func(tx pgx.Tx) error {
		_, err := tx.Exec(f.ctx, `UPDATE bank_transactions_canonical SET status = 'SUPERSEDED', superseded_by = transaction_id, value_date = '2026-11-01'
			WHERE transaction_id = $1`, txn.TransactionID)
		return err
	}); err == nil || !strings.Contains(err.Error(), "only permits a NULL->value supersession write") {
		t.Fatalf("a supersession write that also changes the value date: got %v", err)
	}
	// Control: the same supersession write without the value date passes the trigger (FK and all, rolled back).
	if err := f.asApp(func(tx pgx.Tx) error {
		_, err := tx.Exec(f.ctx, `UPDATE bank_transactions_canonical SET status = 'SUPERSEDED', superseded_by = transaction_id WHERE transaction_id = $1`, txn.TransactionID)
		return err
	}); err != nil {
		t.Fatalf("control supersession write refused: %v", err)
	}
}

// Banking's confirmed credit carries the bank's value date (bank_value_date) apart from value_date, which stays the
// booking date because it is in the settlement key and AR-08's receipt.
func TestTR05c1_AnInboundSettlementCarriesTheBankValueDate(t *testing.T) {
	f := newSettleFx(t, "tenant-tr05c1-settle")
	datedTxn := f.creditDated("90.00", "TRF-1", true, strp("2026-11-29"))
	undatedTxn := f.credit("80.00", "TRF-2", true)

	dated, _, err := f.confirm(datedTxn, domain.ClassTransfer, "")
	if err != nil {
		t.Fatal(err)
	}
	if valueOf(dated.BankValueDate) != "2026-11-29" || dated.ValueDate != "2026-11-30" || dated.BookingDate != "2026-11-30" {
		t.Fatalf("dated settlement: bank_value_date %s value_date %s booking_date %s", valueOf(dated.BankValueDate), dated.ValueDate, dated.BookingDate)
	}
	// The key is unchanged by the value date: the same booking date, amount, account and reference as before TR-05c1.
	if want := domain.SettlementKey(f.tenant, "acct-x", datedTxn, "USD", exact.Must("90.00"), "2026-11-30", "TRF-1"); dated.SettlementKey != want {
		t.Fatalf("settlement key %s, want %s", dated.SettlementKey, want)
	}
	undated, _, err := f.confirm(undatedTxn, domain.ClassTransfer, "")
	if err != nil || undated.BankValueDate != nil {
		t.Fatalf("undated settlement: %v bank_value_date %s", err, valueOf(undated.BankValueDate))
	}
	again, created, err := f.confirm(datedTxn, domain.ClassTransfer, "")
	if err != nil || created || valueOf(again.BankValueDate) != "2026-11-29" {
		t.Fatalf("retry: %v created=%v %s", err, created, valueOf(again.BankValueDate))
	}
	read, err := f.s.GetInboundSettlement(f.ctx, f.tenant, dated.SettlementID)
	if err != nil || valueOf(read.BankValueDate) != "2026-11-29" {
		t.Fatalf("read: %v %s", err, valueOf(read.BankValueDate))
	}
	vf := &vdFx{t: t, admin: f.admin, tenant: f.tenant, ctx: f.ctx}
	for _, c := range []struct {
		id, want string
	}{{dated.SettlementID, "2026-11-29"}, {undated.SettlementID, "<none>"}} {
		ev := vf.eventData(c.id, "inbound-settlement.confirmed")
		if len(ev) != 1 || valueDateIn(t, ev[0], "bank_value_date") != c.want || ev[0]["value_date"] != "2026-11-30" {
			t.Fatalf("confirmed event for %s: %v", c.want, ev)
		}
	}
}

// The settlement guard, as the application role: a bank value date other than the transaction's is refused.
func TestTR05c1_TheDatabaseRefusesASettlementValueDateNotTheTransactions(t *testing.T) {
	f := newSettleFx(t, "tenant-tr05c1-settle-db")
	txn := f.creditDated("60.00", "TRF-9", true, strp("2026-11-28"))
	vf := &vdFx{t: t, admin: f.admin, app: appRolePool(t, f.admin), tenant: f.tenant, ctx: f.ctx}
	insert := `INSERT INTO bank_inbound_settlements (tenant_id, legal_entity_id, bank_account_id, transaction_id, transaction_version, settlement_key,
		classification, status, identified, amount, currency, value_date, booking_date, reason, confirmed_by, bank_value_date)
		VALUES ($1, 'le-x', 'acct-x', $2, 1, 'k-1', 'TRANSFER', 'CONFIRMED', false, 60, 'USD', '2026-11-30', '2026-11-30', 'r', 'u', $3::date)`
	for _, bad := range []*string{strp("2026-11-30"), nil} {
		err := vf.asApp(func(tx pgx.Tx) error {
			_, err := tx.Exec(f.ctx, insert, f.tenant, txn, bad)
			return err
		})
		if err == nil || !strings.Contains(err.Error(), "differs from its transaction") {
			t.Fatalf("bank_value_date %s: got %v", valueOf(bad), err)
		}
	}
	if err := vf.asApp(func(tx pgx.Tx) error {
		_, err := tx.Exec(f.ctx, insert, f.tenant, txn, strp("2026-11-28"))
		return err
	}); err != nil {
		t.Fatalf("control: the transaction's own value date refused: %v", err)
	}
}

func migrationSQL(t *testing.T, name string) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	b, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "deployments", "migrations", name))
	if err != nil {
		t.Fatal(err)
	}
	s := strings.ReplaceAll(string(b), "\r\n", "\n")
	// Run inside the test's own transaction, so it can be rolled back.
	s = strings.Replace(s, "\nBEGIN;\n", "\n", 1)
	return strings.Replace(s, "\nCOMMIT;\n", "\n", 1)
}

// 015 down is refused while any value date is stored (it would destroy bank evidence); with none stored it restores
// 004's immutability rule and drops the columns and guards; up again restores them.
func TestTR05c1_MigrationDownAndUp(t *testing.T) {
	f := newVDFx(t, "tenant-tr05c1-mig")
	down, up := migrationSQL(t, "015_bank_value_dates.down.sql"), migrationSQL(t, "015_bank_value_dates.up.sql")

	columns := func(tx pgx.Tx) int {
		var n int
		if err := tx.QueryRow(f.ctx, `SELECT count(*) FROM information_schema.columns WHERE table_schema = 'public'
			AND ((table_name IN ('bank_statement_lines', 'bank_transactions_canonical') AND column_name = 'value_date')
			  OR (table_name = 'bank_inbound_settlements' AND column_name = 'bank_value_date'))`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	guardsAndRule := func(tx pgx.Tx) (guards int, ruleHasValueDate bool) {
		if err := tx.QueryRow(f.ctx, `SELECT count(*) FROM pg_trigger WHERE tgname IN ('trg_canonical_value_date_from_line', 'trg_inbound_settlement_value_date')`).Scan(&guards); err != nil {
			t.Fatal(err)
		}
		var def string
		if err := tx.QueryRow(f.ctx, `SELECT pg_get_functiondef('reject_canonical_txn_mutation'::regproc)`).Scan(&def); err != nil {
			t.Fatal(err)
		}
		return guards, strings.Contains(def, "value_date")
	}

	// Nothing dated stored yet (an undated line only): down runs, up restores.
	f.ingest("mig-undated", domain.StatementLineIn{Amount: exact.Must("1.00"), BankCode: "CR"})
	tx, err := f.admin.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Rolled back on every path: a failed check must not leave the down migration's table locks held.
	rollback := func(tx pgx.Tx) { _ = tx.Rollback(context.Background()) }
	defer rollback(tx)
	if g, r := guardsAndRule(tx); columns(tx) != 3 || g != 2 || !r {
		t.Fatalf("before down: columns %d guards %d rule covers value_date %v", columns(tx), g, r)
	}
	if _, err := tx.Exec(f.ctx, down); err != nil {
		t.Fatalf("down with no value date stored: %v", err)
	}
	if g, r := guardsAndRule(tx); columns(tx) != 0 || g != 0 || r {
		t.Fatalf("after down: columns %d guards %d rule covers value_date %v", columns(tx), g, r)
	}
	var forced int
	if err := tx.QueryRow(f.ctx, `SELECT count(*) FROM pg_class WHERE relname IN ('bank_statement_lines', 'bank_transactions_canonical', 'bank_inbound_settlements') AND relforcerowsecurity`).Scan(&forced); err != nil || forced != 3 {
		t.Fatalf("FORCE ROW LEVEL SECURITY after down: %d tables (%v)", forced, err)
	}
	if _, err := tx.Exec(f.ctx, up); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if g, r := guardsAndRule(tx); columns(tx) != 3 || g != 2 || !r {
		t.Fatalf("after up: columns %d guards %d rule covers value_date %v", columns(tx), g, r)
	}
	if _, err := tx.Exec(f.ctx, up); err != nil {
		t.Fatalf("up is re-runnable: %v", err)
	}
	rollback(tx)

	// A dated line stored: down is refused and names what it would destroy; nothing changes.
	f.ingest("mig-dated", domain.StatementLineIn{Amount: exact.Must("2.00"), BankCode: "CR", ValueDate: strp("2026-11-30")})
	tx2, err := f.admin.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollback(tx2)
	if _, err := tx2.Exec(f.ctx, down); err == nil || !strings.Contains(err.Error(), "015 down refused: 1 statement line(s)") {
		t.Fatalf("down with a value date stored: got %v", err)
	}
}
