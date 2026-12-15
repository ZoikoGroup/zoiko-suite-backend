//go:build integration

package store_test

// Shadow Ledger against real Postgres (migration 000040): an Equivalence Report compares a legacy trial balance with a
// VALIDATED ZoikoSuite dataset, is idempotent, is evidence (append-only), raises its event and never touches the
// ledger.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"zoiko.io/general-ledger-svc/internal/domain"
	"zoiko.io/general-ledger-svc/internal/shadowledger"
)

func TestShadowLedgerEquivalenceReports_RealDB(t *testing.T) {
	f := newW4Fixture(t)
	ctx := context.Background()
	d := domain.NewDate(2026, 9, 3)
	f.journal(t, "2026-09", "USD", d, dr("1200", 100.10), cr("4000", 100.10))

	tb, _, err := f.s.CompileTrialBalance(f.ctx, f.tenant, f.entity, "2026-09", "", "preparer-1", uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	extract := strings.Repeat("ab", 32)
	equal := shadowledger.Request{TrialBalanceSnapshotID: tb.TrialBalanceSnapshotID, SourceSystem: "LegacyERP", SourceExtractRef: "tb-2026-09.csv",
		SourceExtractHash: extract, Lines: []shadowledger.LegacyLine{
			{LegacyAccount: "AR-01", AccountCode: "1200", NetBalance: "100.10"},
			{LegacyAccount: "REV-01", AccountCode: "4000", NetBalance: "-100.10"},
		}}

	// a dataset not yet validated is refused: its figures are not yet shown to match the ledger
	if _, _, err := f.s.CreateShadowEquivalenceReport(f.ctx, f.tenant, equal, "0", "analyst-1"); !errors.Is(err, domain.ErrShadowTrialBalanceNotValidated) {
		t.Fatalf("unvalidated: %v", err)
	}
	if _, err := f.s.ValidateTrialBalance(f.ctx, f.tenant, tb.TrialBalanceSnapshotID, "controller-1"); err != nil {
		t.Fatal(err)
	}
	ledgerBefore := countRows(t, f, `SELECT count(*) FROM ledger_entries WHERE tenant_id = $1::uuid`)

	rep, created, err := f.s.CreateShadowEquivalenceReport(f.ctx, f.tenant, equal, "0", "analyst-1")
	if err != nil || !created || rep.Verdict != shadowledger.Equivalent || rep.MatchedCount != 2 || len(rep.ReportHash) != 64 {
		t.Fatalf("equivalent: %+v %v %v", rep, created, err)
	}
	again, created, err := f.s.CreateShadowEquivalenceReport(f.ctx, f.tenant, equal, "0", "analyst-1")
	if err != nil || created || again.ReportID != rep.ReportID || len(again.Rows) != 2 {
		t.Fatalf("a retry returns the report already made: %+v %v %v", again, created, err)
	}

	differs := equal
	differs.SourceExtractHash = strings.Repeat("cd", 32)
	differs.Lines = []shadowledger.LegacyLine{
		{LegacyAccount: "AR-01", AccountCode: "1200", NetBalance: "100.00"},
		{LegacyAccount: "REV-01", AccountCode: "4000", NetBalance: "-100.00"},
	}
	ne, _, err := f.s.CreateShadowEquivalenceReport(f.ctx, f.tenant, differs, "0", "analyst-1")
	if err != nil || ne.Verdict != shadowledger.NotEquivalent || ne.DifferentCount != 2 {
		t.Fatalf("not equivalent: %+v %v", ne, err)
	}
	got, err := f.s.GetShadowEquivalenceReport(f.ctx, f.tenant, ne.ReportID)
	if err != nil || got.ReportHash != ne.ReportHash || len(got.Rows) != 2 || got.Rows[0].Difference != "-0.10" {
		t.Fatalf("read back: %+v %v", got, err)
	}
	if _, err := f.s.GetShadowEquivalenceReport(f.ctx, f.tenant, "not-a-uuid"); !errors.Is(err, domain.ErrShadowReportNotFound) {
		t.Fatalf("not found: %v", err)
	}

	// the success rate counts the latest report of the period once
	list, err := f.s.ListShadowEquivalenceReports(f.ctx, f.tenant, f.entity, "", 0)
	if err != nil || len(list) != 2 || list[0].ReportID != ne.ReportID {
		t.Fatalf("list: %+v %v", list, err)
	}
	if sum := shadowledger.Summarize(list); sum.Scopes != 1 || sum.EquivalentCount != 0 || sum.SuccessRate != "0.0000" {
		t.Fatalf("summary: %+v", sum)
	}

	// evidence: append-only, and the ledger was never written
	if _, err := f.pool.Exec(ctx, `UPDATE shadow_equivalence_reports SET verdict = 'EQUIVALENT' WHERE report_id = $1`, ne.ReportID); err == nil {
		t.Fatal("a report cannot be edited")
	}
	if after := countRows(t, f, `SELECT count(*) FROM ledger_entries WHERE tenant_id = $1::uuid`); after != ledgerBefore {
		t.Fatalf("shadow evaluation wrote to the ledger: %d -> %d", ledgerBefore, after)
	}
	if seen := assertEventsMatchSchemas(t, f.pool, "com.zoikosuite.accounting.kernel.shadow-equivalence."); seen["com.zoikosuite.accounting.kernel.shadow-equivalence.reported"] != 2 {
		t.Fatalf("one event per new report: %v", seen)
	}
}

func countRows(t *testing.T, f *w4Fixture, sql string) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), sql, f.tenant).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
