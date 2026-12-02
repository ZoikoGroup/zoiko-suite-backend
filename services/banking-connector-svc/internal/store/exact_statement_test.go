package store_test

// XC-04: statement balances and amounts must be exact (ZS-DATA-001 D06) and the
// BNK-03 guard "opening + activity = closing" must be an exact identity with no
// tolerance (BNK-03: "balance inconsistency ... quarantines"; ZS-CONTROL-001 §5:
// "A tolerance never converts missing ... records into valid records").
//
// Requests are built from raw JSON, the way the API receives them, and results
// are read back as SQL text, so these tests don't depend on the Go amount types
// and stay valid across the float64 -> exact decimal change.

import (
	"context"
	"encoding/json"
	"errors"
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

// ingestJSON ingests a statement given as the JSON body of
// POST /v1/banking/statements/ingest, amounts written verbatim.
func ingestJSON(t *testing.T, ctx context.Context, s *store.PgStore, tenant, connID, hash, opening, closing string, lines ...string) (*domain.IngestStatementResult, error) {
	t.Helper()
	var ls []string
	for i, a := range lines {
		ls = append(ls, `{"posted_date":"2026-11-30T00:00:00Z","amount":`+a+`,"currency":"BHD","description":"line `+string(rune('a'+i))+`","bank_code":"TRF"}`)
	}
	body := `{"connection_id":"` + connID + `","statement_format":"BAI2","statement_date":"2026-11-30T00:00:00Z",` +
		`"content_hash":"` + hash + `","opening_balance":` + opening + `,"closing_balance":` + closing +
		`,"lines":[` + strings.Join(ls, ",") + `]}`
	var req domain.IngestStatementLinesRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		return nil, err
	}
	return s.IngestStatement(ctx, tenant, req, "ingestor-1", "corr-"+hash)
}

// newExact opens the test database ONCE per test: openAdminPool drops and
// re-creates the whole schema on every call, so a second call would hand back
// an empty database (which is how the rollback check first passed vacuously).
func newExact(t *testing.T, tenant string) (context.Context, *store.PgStore, string, func(string, ...any) string, *pgxpool.Pool) {
	t.Helper()
	admin := openAdminPool(t)
	s := store.NewPgStore(appRolePool(t, admin), store.WithEventRegion("uk"))
	ctx := middleware.WithTenant(context.Background(), tenant)
	connID := seedConnectionIn(t, ctx, s, tenant, "BHD") // BR-01b: the account currency of its lines
	text := func(q string, args ...any) string {
		t.Helper()
		var out string
		if err := admin.QueryRow(ctx, q, args...).Scan(&out); err != nil {
			t.Fatalf("query %q: %v", q, err)
		}
		return out
	}
	return ctx, s, connID, text, admin
}

// False acceptance: a real 4-fils discrepancy on a 3-decimal currency must
// quarantine. The 0.005 epsilon let it through.
func TestXC04_RealSubCentDiscrepancyIsQuarantined(t *testing.T) {
	for name, c := range map[string][3]string{
		"BHD off by 0.004":        {"100.000", "0.004", "100.000"},
		"4-dp feed off by 0.0049": {"5000.0000", "-1200.0049", "3800.0000"},
	} {
		t.Run(name, func(t *testing.T) {
			tenant := "tenant-xc04-fa-" + strings.ReplaceAll(name[:3], " ", "")
			ctx, s, connID, text, _ := newExact(t, tenant)
			res, err := ingestJSON(t, ctx, s, tenant, connID, "h-fa-"+name, c[0], c[2], c[1])
			if err != nil {
				t.Fatalf("ingest: %v", err)
			}
			err = s.ValidateStatement(ctx, tenant, res.Statement.StatementID, "validator-1", "corr", identityOnly)
			if !errors.Is(err, domain.ErrStatementBalanceMismatch) {
				t.Fatalf("a statement off by %s must be quarantined, got err=%v", c[1], err)
			}
			if st := text(`SELECT status FROM bank_statements WHERE statement_id = $1`, res.Statement.StatementID); st != domain.StatementQuarantine {
				t.Fatalf("status %s, want QUARANTINED", st)
			}
		})
	}
}

// False quarantine: an exactly balanced statement with a balance near 4.6e13.
// In float64 its difference comes out as -0.0078125, over the 0.005 epsilon.
func TestXC04_ExactLargeStatementValidates(t *testing.T) {
	const tenant = "tenant-xc04-fq"
	ctx, s, connID, _, _ := newExact(t, tenant)
	res, err := ingestJSON(t, ctx, s, tenant, connID, "h-fq", "45742280101909.66", "45742286385161.63",
		"8361965.2", "2613993.21", "-5921884.84", "-6034449.32", "7263627.72")
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if err := s.ValidateStatement(ctx, tenant, res.Statement.StatementID, "validator-1", "corr", identityOnly); err != nil {
		t.Fatalf("an exactly balanced statement must validate, got %v", err)
	}
}

// Raw evidence must be stored exactly as the bank sent it. Ingestion cast line
// amounts through float8 (15 significant digits); NUMERIC(18,4) rounded a 5th
// decimal; balances beyond float64 precision were rounded in Go.
func TestXC04_IngestionStoresBankFiguresExactly(t *testing.T) {
	const tenant = "tenant-xc04-raw"
	ctx, s, connID, text, _ := newExact(t, tenant)
	res, err := ingestJSON(t, ctx, s, tenant, connID, "h-raw", "12345678901234.5678", "12345678901234.56781",
		"98765432109876.53", "-98765432109876.53", "0.00001")
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	id := res.Statement.StatementID
	for i, want := range []string{"98765432109876.53", "-98765432109876.53", "0.00001"} {
		if got := text(`SELECT (amount = $2::numeric)::text FROM bank_statement_lines WHERE statement_id = $1 AND line_seq = $3`, id, want, i+1); got != "true" {
			t.Errorf("line %d: stored %s, want exactly %s", i+1,
				text(`SELECT amount::text FROM bank_statement_lines WHERE statement_id = $1 AND line_seq = $2`, id, i+1), want)
		}
	}
	if got := text(`SELECT (opening_balance = 12345678901234.5678 AND closing_balance = 12345678901234.56781)::text FROM bank_statements WHERE statement_id = $1`, id); got != "true" {
		t.Errorf("balances stored as %s / %s", text(`SELECT opening_balance::text FROM bank_statements WHERE statement_id = $1`, id),
			text(`SELECT closing_balance::text FROM bank_statements WHERE statement_id = $1`, id))
	}
	// And the exact identity holds, so the statement validates.
	if err := s.ValidateStatement(ctx, tenant, id, "validator-1", "corr", identityOnly); err != nil {
		t.Fatalf("exact statement must validate: %v", err)
	}
}

// Guard: amounts with up to four decimals read back byte-identically (the list
// and population endpoints and the watermark digest hash amount::text).
func TestXC04_FourDecimalTextIsUnchanged(t *testing.T) {
	const tenant = "tenant-xc04-text"
	ctx, s, connID, text, _ := newExact(t, tenant)
	res, err := ingestJSON(t, ctx, s, tenant, connID, "h-text", "0", "81.734", "100.5", "-20", "1.234")
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	for i, want := range []string{"100.5000", "-20.0000", "1.2340"} {
		if got := text(`SELECT amount::text FROM bank_statement_lines WHERE statement_id = $1 AND line_seq = $2`, res.Statement.StatementID, i+1); got != want {
			t.Errorf("line %d reads back %q, want %q", i+1, got, want)
		}
	}
	if got := text(`SELECT closing_balance::text FROM bank_statements WHERE statement_id = $1`, res.Statement.StatementID); got != "81.7340" {
		t.Errorf("closing balance reads back %q, want 81.7340", got)
	}
}

// More precision than the money columns hold is refused, never rounded.
func TestXC04_OverPrecisionIsRefused(t *testing.T) {
	const tenant = "tenant-xc04-over"
	ctx, s, connID, _, _ := newExact(t, tenant)
	for _, bad := range []string{"1.0000000000001", "100000000000000000000000000"} {
		if _, err := ingestJSON(t, ctx, s, tenant, connID, "h-over-"+bad[:3], "0", bad, bad); err == nil {
			t.Errorf("amount %s must be refused", bad)
		}
	}
}

// The rest of XC-04's edge-case table.
func TestXC04_EdgeCases(t *testing.T) {
	const tenant = "tenant-xc04-edges"
	ctx, s, connID, text, admin := newExact(t, tenant)
	validate := func(t *testing.T, id string) error {
		t.Helper()
		return s.ValidateStatement(ctx, tenant, id, "validator-1", "corr", identityOnly)
	}

	t.Run("empty statement: opening must equal closing exactly", func(t *testing.T) {
		ok, err := ingestJSON(t, ctx, s, tenant, connID, "h-empty-ok", "100.000", "100.000")
		if err != nil {
			t.Fatal(err)
		}
		if err := validate(t, ok.Statement.StatementID); err != nil {
			t.Fatalf("an empty statement with equal balances must validate: %v", err)
		}
		bad, err := ingestJSON(t, ctx, s, tenant, connID, "h-empty-bad", "100.000", "100.001")
		if err != nil {
			t.Fatal(err)
		}
		if err := validate(t, bad.Statement.StatementID); !errors.Is(err, domain.ErrStatementBalanceMismatch) {
			t.Fatalf("an empty statement 0.001 apart must quarantine: %v", err)
		}
	})

	t.Run("overdrawn account: negative balances", func(t *testing.T) {
		res, err := ingestJSON(t, ctx, s, tenant, connID, "h-neg", "-500.25", "-600.255", "-100.005")
		if err != nil {
			t.Fatal(err)
		}
		if err := validate(t, res.Statement.StatementID); err != nil {
			t.Fatalf("exact negative balances must validate: %v", err)
		}
	})

	t.Run("many tiny lines accumulate exactly", func(t *testing.T) {
		lines := make([]string, 2000)
		for i := range lines {
			lines[i] = "0.1"
		}
		res, err := ingestJSON(t, ctx, s, tenant, connID, "h-tiny", "0", "200", lines...)
		if err != nil {
			t.Fatal(err)
		}
		if err := validate(t, res.Statement.StatementID); err != nil {
			t.Fatalf("2000 x 0.1 = 200 exactly: %v", err)
		}
	})

	t.Run("malformed numbers are refused", func(t *testing.T) {
		for _, bad := range []string{`"1/3"`, `"NaN"`, `1e100000`, `"abc"`, `true`} {
			if _, err := ingestJSON(t, ctx, s, tenant, connID, "h-bad", "0", "0", bad); err == nil {
				t.Errorf("amount %s must be refused", bad)
			}
		}
	})

	t.Run("idempotent replay returns the original figures byte-identically", func(t *testing.T) {
		first, err := ingestJSON(t, ctx, s, tenant, connID, "h-replay", "0", "0.00001", "0.00001")
		if err != nil {
			t.Fatal(err)
		}
		again, err := ingestJSON(t, ctx, s, tenant, connID, "h-replay", "0", "0.00001", "0.00001")
		if err != nil {
			t.Fatal(err)
		}
		if again.Created || again.Statement.StatementID != first.Statement.StatementID {
			t.Fatalf("replay must return the original import")
		}
		if again.Lines[0].Amount.String() != "0.00001" || again.Statement.ClosingBalance.String() != "0.00001" {
			t.Fatalf("replay returned %s / %s", again.Lines[0].Amount, again.Statement.ClosingBalance)
		}
	})

	t.Run("the accepted event carries every digit", func(t *testing.T) {
		res, err := ingestJSON(t, ctx, s, tenant, connID, "h-event", "45742280101909.66", "45742286385161.63",
			"8361965.2", "2613993.21", "-5921884.84", "-6034449.32", "7263627.72")
		if err != nil {
			t.Fatal(err)
		}
		id := res.Statement.StatementID
		if err := validate(t, id); err != nil {
			t.Fatal(err)
		}
		if err := s.AcceptStatement(ctx, tenant, id, "acceptor-1", "corr"); err != nil {
			t.Fatal(err)
		}
		payload := text(`SELECT convert_from(payload, 'UTF8') FROM eventing_outbox
			WHERE event_type LIKE '%bank-statement.accepted' AND convert_from(payload, 'UTF8') LIKE '%' || $1 || '%'`, id)
		if !strings.Contains(payload, "45742286385161.63") || !strings.Contains(payload, "45742280101909.66") {
			t.Fatalf("accepted event lost digits: %s", payload)
		}
	})

	t.Run("evidence assertion compares exactly", func(t *testing.T) {
		res, err := ingestJSON(t, ctx, s, tenant, connID, "h-assert", "0", "123.45", "123.45")
		if err != nil {
			t.Fatal(err)
		}
		lineID := res.Lines[0].LineID
		off := exactPtr("123.451")
		if _, err := s.NormalizeTransaction(ctx, domain.NormalizeTransactionParams{TenantID: tenant, StatementLineID: lineID,
			Amount: off, ActorPrincipalID: "ops-1"}); !errors.Is(err, domain.ErrTransactionEvidenceMismatch) {
			t.Fatalf("123.451 asserted against 123.45 must mismatch: %v", err)
		}
		same := exactPtr("123.4500") // same value, different text
		if _, err := s.NormalizeTransaction(ctx, domain.NormalizeTransactionParams{TenantID: tenant, StatementLineID: lineID,
			Amount: same, ActorPrincipalID: "ops-1"}); errors.Is(err, domain.ErrTransactionEvidenceMismatch) {
			t.Fatalf("123.4500 equals 123.45: %v", err)
		}
	})

	t.Run("rollback refuses while it would round evidence", func(t *testing.T) {
		conn, err := admin.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		down, err := os.ReadFile("../../deployments/migrations/013_exact_statement_money.down.sql")
		if err != nil {
			t.Fatal(err)
		}
		_, err = conn.Exec(ctx, string(down))
		_, _ = conn.Exec(ctx, "ROLLBACK")
		if err == nil || !strings.Contains(err.Error(), "refusing to narrow") {
			t.Fatalf("down migration must refuse, got %v", err)
		}
	})
}

func exactPtr(s string) *exact.Decimal { d := exact.Must(s); return &d }

// An empty statement's ingest result has "lines": [] on the first ingest and on
// a replay, never null (the event contract requires an array).
func TestXC04_EmptyStatementLinesIsAnArray(t *testing.T) {
	const tenant = "tenant-xc04-emptyarr"
	ctx, s, connID, _, _ := newExact(t, tenant)
	for i := 0; i < 2; i++ {
		res, err := ingestJSON(t, ctx, s, tenant, connID, "h-emptyarr", "5", "5")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(res)
		if !strings.Contains(string(b), `"lines":[]`) {
			t.Fatalf("ingest %d: %s", i+1, b)
		}
	}
}

// The XC-04 review report (deployments/reports/xc04_statement_balance_identity.sql)
// is run by people against production, so the SQL itself is tested: it must
// list a live statement whose stored figures fail the identity (here one the
// legacy header-only route accepted with opening <> closing, XC-05), skip a
// balanced one and a quarantined one, and change nothing.
func TestXC04_ReviewReportFindsUnbalancedLiveStatements(t *testing.T) {
	const tenant = "tenant-xc04-report"
	ctx, s, connID, text, admin := newExact(t, tenant)

	legacy := &domain.BankStatement{ConnectionID: connID, StatementFormat: domain.FormatBAI2,
		StatementDate:  time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC),
		OpeningBalance: exact.Must("100.000"), ClosingBalance: exact.Must("99.996")}
	if err := s.RecordStatement(ctx, legacy, "le-x", "legacy-1", "corr"); err != nil {
		t.Fatal(err)
	}
	balanced, err := ingestJSON(t, ctx, s, tenant, connID, "h-rep-ok", "10", "12.5", "2.5")
	if err != nil {
		t.Fatal(err)
	}
	broken, err := ingestJSON(t, ctx, s, tenant, connID, "h-rep-q", "10", "11", "2.5")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ValidateStatement(ctx, tenant, broken.Statement.StatementID, "v-1", "c", identityOnly); !errors.Is(err, domain.ErrStatementBalanceMismatch) {
		t.Fatalf("setup: %v", err)
	}
	before := text(`SELECT md5(string_agg(statement_id || status || opening_balance::text || closing_balance::text, ',' ORDER BY statement_id)) FROM bank_statements`)

	sql, err := os.ReadFile("../../deployments/reports/xc04_statement_balance_identity.sql")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := admin.Query(ctx, string(sql))
	if err != nil {
		t.Fatalf("report SQL: %v", err)
	}
	found := map[string]string{}
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			t.Fatal(err)
		}
		if vals[0] == tenant {
			found[vals[1].(string)] = vals[8].(string) // statement_id -> difference
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if found[legacy.StatementID] != "0.0040" {
		t.Fatalf("the legacy unbalanced statement must be listed with difference 0.0040, got %v", found)
	}
	if _, ok := found[balanced.Statement.StatementID]; ok {
		t.Fatal("a balanced statement must not be listed")
	}
	if _, ok := found[broken.Statement.StatementID]; ok {
		t.Fatal("a quarantined statement is already handled and must not be listed")
	}
	if after := text(`SELECT md5(string_agg(statement_id || status || opening_balance::text || closing_balance::text, ',' ORDER BY statement_id)) FROM bank_statements`); after != before {
		t.Fatal("the report must not change anything")
	}
}
