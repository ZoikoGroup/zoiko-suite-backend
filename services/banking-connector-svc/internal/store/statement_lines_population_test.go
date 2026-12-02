package store_test

// BR-11b: the bank-statement-lines control population, the BANK side that
// bank-reconciliation-svc freezes (Banking spec: BNK-03 owns "Statement/source
// evidence"; BNK-05 consumes it). One record per BNK-03 statement line, every
// statement status included and marked (the contract: never pre-filter), with
// an optional date window over the statement date.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"zoiko.io/banking-connector-svc/internal/domain"
	"zoiko.io/banking-connector-svc/internal/store"
)

// ingestOn ingests a statement dated day with the given line amounts and,
// when accept is true, validates and accepts it.
func ingestOn(t *testing.T, ctx context.Context, s *store.PgStore, tenant, connID, hash, day, opening, closing string, accept bool, lines ...string) *domain.IngestStatementResult {
	t.Helper()
	var ls []string
	for _, a := range lines {
		ls = append(ls, `{"posted_date":"`+day+`T09:00:00Z","amount":`+a+`,"currency":"BHD","description":"d","raw_reference":"ref-`+hash+a+`","bank_code":"TRF"}`)
	}
	body := `{"connection_id":"` + connID + `","statement_format":"BAI2","statement_date":"` + day + `T00:00:00Z","content_hash":"` + hash +
		`","opening_balance":` + opening + `,"closing_balance":` + closing + `,"lines":[` + strings.Join(ls, ",") + `]}`
	var req domain.IngestStatementLinesRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	res, err := s.IngestStatement(ctx, tenant, req, "ingestor-1", "corr-"+hash)
	if err != nil {
		t.Fatalf("ingest %s: %v", hash, err)
	}
	if accept {
		if err := s.ValidateStatement(ctx, tenant, res.Statement.StatementID, "v-1", "c", bhd); err != nil {
			t.Fatalf("validate %s: %v", hash, err)
		}
		if err := s.AcceptStatement(ctx, tenant, res.Statement.StatementID, "a-1", "c"); err != nil {
			t.Fatalf("accept %s: %v", hash, err)
		}
	}
	return res
}

func linesQuery(tenant, from, to string) domain.ControlPopulationQuery {
	return domain.ControlPopulationQuery{Population: domain.PopulationBankStatementLines, TenantID: tenant,
		LegalEntityID: "le-x", BankAccountID: "acct-x", DateFrom: from, DateTo: to, Limit: 100}
}

func TestStatementLinesPopulation(t *testing.T) {
	const tenant = "tenant-br11b-pop"
	ctx, s, connID, _, _ := newExact(t, tenant)

	day30 := ingestOn(t, ctx, s, tenant, connID, "h30", "2026-11-30", "10000", "13775", true, "5000", "-1200", "-25")
	ingestOn(t, ctx, s, tenant, connID, "h29", "2026-11-29", "10000", "10000.5", true, "0.5")
	pending := ingestOn(t, ctx, s, tenant, connID, "h30-pending", "2026-11-30", "0", "7", false, "7")

	page, err := s.ControlPopulation(ctx, linesQuery(tenant, "2026-11-30", "2026-11-30"))
	if err != nil {
		t.Fatal(err)
	}
	if page.DeclaredTotals.RowCount != 4 || len(page.Records) != 4 {
		t.Fatalf("30 Nov: %d declared, %d records; want the 3 accepted lines + 1 pending line (every status, never pre-filtered)",
			page.DeclaredTotals.RowCount, len(page.Records))
	}
	if page.DeclaredTotals.Totals["BHD"] != "3782.0000" {
		t.Fatalf("declared BHD total %q, want 3782.0000 exactly", page.DeclaredTotals.Totals["BHD"])
	}
	byStatement := map[string][]domain.ControlRecord{}
	for _, r := range page.Records {
		byStatement[r.Attributes["statement_id"]] = append(byStatement[r.Attributes["statement_id"]], r)
		if r.Date != "2026-11-30" || r.Attributes["bank_account_id"] != "acct-x" {
			t.Fatalf("record outside the request: %+v", r)
		}
		for _, k := range []string{"statement_status", "line_seq", "posted_date", "canonical_transaction_id"} {
			if _, ok := r.Attributes[k]; !ok {
				t.Fatalf("record %s has no %s attribute: %+v", r.RecordID, k, r.Attributes)
			}
		}
	}
	accepted := byStatement[day30.Statement.StatementID]
	if len(accepted) != 3 || accepted[0].Attributes["statement_status"] != domain.StatementAccepted {
		t.Fatalf("accepted statement lines: %+v", accepted)
	}
	if got := byStatement[pending.Statement.StatementID]; len(got) != 1 || got[0].Attributes["statement_status"] != domain.StatementReceived {
		t.Fatalf("a RECEIVED statement's line must be returned and marked: %+v", got)
	}
	for _, r := range accepted {
		if r.RecordID == "" || !strings.HasPrefix(r.Reference, "ref-") {
			t.Fatalf("record id is the BNK-03 line id and reference the bank's own: %+v", r)
		}
	}

	// The window is inclusive and applies to the statement date.
	both, err := s.ControlPopulation(ctx, linesQuery(tenant, "2026-11-29", "2026-11-30"))
	if err != nil {
		t.Fatal(err)
	}
	if both.DeclaredTotals.RowCount != 5 {
		t.Fatalf("29-30 Nov: %d rows, want 5", both.DeclaredTotals.RowCount)
	}

	// A status change of a statement in scope moves the watermark.
	before := page.Watermark
	if err := s.ValidateStatement(ctx, tenant, pending.Statement.StatementID, "v-1", "c", bhd); err != nil {
		t.Fatal(err)
	}
	after, err := s.ControlPopulation(ctx, linesQuery(tenant, "2026-11-30", "2026-11-30"))
	if err != nil {
		t.Fatal(err)
	}
	if after.Watermark == before {
		t.Fatal("a statement status change must change the watermark")
	}

	// Other populations are unaffected by an empty window.
	if _, err := s.ControlPopulation(ctx, domain.ControlPopulationQuery{Population: domain.PopulationBankStatements,
		TenantID: tenant, LegalEntityID: "le-x", Limit: 10}); err != nil {
		t.Fatalf("bank-statements without a window: %v", err)
	}
}

// An accepted statement with no lines (a no-activity day) has an empty
// population, not an error; and no statement at all is also empty here (the
// consumer decides what a missing statement means).
func TestStatementLinesPopulation_EmptyDay(t *testing.T) {
	const tenant = "tenant-br11b-empty"
	ctx, s, _, _, _ := newExact(t, tenant)
	page, err := s.ControlPopulation(ctx, linesQuery(tenant, "2026-12-01", "2026-12-01"))
	if err != nil || page.DeclaredTotals.RowCount != 0 || len(page.Records) != 0 || page.Watermark == "" {
		t.Fatalf("empty day: %+v, %v", page, err)
	}
}

// BR-02b: a bank-statements record carries the statement's OPENING balance as
// well as its closing balance (amount), exactly as stored, so a consumer can
// re-check opening + lines = closing on what it froze. Every status carries
// it; nothing is rounded.
func TestStatementsPopulation_CarriesOpeningBalanceExactly(t *testing.T) {
	const tenant = "tenant-br02b-opening"
	ctx, s, connID, _, _ := newExact(t, tenant)
	acc := ingestOn(t, ctx, s, tenant, connID, "o1", "2026-08-15", "10000", "14975", true, "5000", "-25")
	pend := ingestOn(t, ctx, s, tenant, connID, "o2", "2026-08-16", "14975.00001", "14975.12346", false, "0.12345")

	page, err := s.ControlPopulation(ctx, domain.ControlPopulationQuery{Population: domain.PopulationBankStatements, TenantID: tenant,
		LegalEntityID: "le-x", BankAccountID: "acct-x", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]domain.ControlRecord{}
	for _, r := range page.Records {
		got[r.RecordID] = r
	}
	a := got[acc.Statement.StatementID]
	if a.Attributes["opening_balance"] != "10000.0000" || a.Amount != "14975.0000" || a.Attributes["status"] != domain.StatementAccepted {
		t.Fatalf("accepted statement: %+v", a)
	}
	p := got[pend.Statement.StatementID]
	if p.Attributes["opening_balance"] != "14975.00001" || p.Amount != "14975.12346" || p.Attributes["status"] != domain.StatementReceived {
		t.Fatalf("a 5-decimal opening balance must come back exactly, on every status: %+v", p)
	}
}
