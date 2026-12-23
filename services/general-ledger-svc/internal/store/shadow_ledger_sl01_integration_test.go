//go:build integration

package store_test

// Tracker SL-01: independent verification of the Shadow Ledger (migration 000040) against real Postgres. Each test
// pins one property the 2026-11-30 build left unproven or got wrong:
//   - the report is evidence that can be re-derived: the legacy extract it compared is kept (000043), lines_hash and
//     report_hash recompute from what is stored, and the kept extract is append-only;
//   - a replay of the same figures under another source label is refused, not answered with the other report;
//   - the success rate covers every report in scope, not the page listed;
//   - two identical requests racing make one report;
//   - another tenant reads nothing.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/general-ledger-svc/internal/domain"
	"zoiko.io/general-ledger-svc/internal/shadowledger"
)

// validatedTB compiles and validates the fixture entity's trial balance for period, after one balanced journal of amt.
func validatedTB(t *testing.T, f *w4Fixture, period string, d domain.Date, amt float64) string {
	t.Helper()
	f.journal(t, period, "USD", d, dr("1200", amt), cr("4000", amt))
	tb, _, err := f.s.CompileTrialBalance(f.ctx, f.tenant, f.entity, period, "", "preparer-1", uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ValidateTrialBalance(f.ctx, f.tenant, tb.TrialBalanceSnapshotID, "controller-1"); err != nil {
		t.Fatal(err)
	}
	return tb.TrialBalanceSnapshotID
}

func shadowReq(tb, hashByte, ref string, lines ...shadowledger.LegacyLine) shadowledger.Request {
	return shadowledger.Request{TrialBalanceSnapshotID: tb, SourceSystem: "LegacyERP", SourceExtractRef: ref,
		SourceExtractHash: strings.Repeat(hashByte, 64/len(hashByte)), Lines: lines}
}

func TestSL01_TheReportCanBeReDerivedFromWhatIsStored(t *testing.T) {
	f := newW4Fixture(t)
	tb := validatedTB(t, f, "2026-09", domain.NewDate(2026, 9, 3), 150)

	// two legacy accounts into one ZoikoSuite account, padded identifiers, amounts spelled three ways
	req := shadowReq(tb, "a1", "tb-2026-09.csv",
		shadowledger.LegacyLine{LegacyAccount: " 1000-CASH ", AccountCode: "1200", NetBalance: "150.100"},
		shadowledger.LegacyLine{LegacyAccount: "1010-PETTY", AccountCode: " 1200", NetBalance: "-0.1"},
		shadowledger.LegacyLine{LegacyAccount: "4000-SALES", AccountCode: "4000", NetBalance: "-150"},
	)
	if err := shadowledger.Validate(req.Lines); err != nil {
		t.Fatal(err)
	}
	rep, created, err := f.s.CreateShadowEquivalenceReport(f.ctx, f.tenant, req, "0", "analyst-1")
	if err != nil || !created || rep.Verdict != shadowledger.Equivalent {
		t.Fatalf("create: %+v %v %v", rep, created, err)
	}

	got, err := f.s.GetShadowEquivalenceReport(f.ctx, f.tenant, rep.ReportID)
	if err != nil {
		t.Fatal(err)
	}
	want := []shadowledger.LegacyLine{{LegacyAccount: "1000-CASH", AccountCode: "1200", NetBalance: "150.10"},
		{LegacyAccount: "1010-PETTY", AccountCode: "1200", NetBalance: "-0.10"},
		{LegacyAccount: "4000-SALES", AccountCode: "4000", NetBalance: "-150.00"}}
	if len(got.LegacyLines) != len(want) {
		t.Fatalf("the compared extract is kept, one row per legacy account: %+v", got.LegacyLines)
	}
	for i := range want {
		if got.LegacyLines[i] != want[i] {
			t.Fatalf("legacy line %d: %+v, want %+v", i, got.LegacyLines[i], want[i])
		}
	}
	if h := shadowledger.LinesHash(got.LegacyLines); h != got.LinesHash {
		t.Fatalf("lines_hash does not recompute from the stored extract: %s vs %s", h, got.LinesHash)
	}
	if h := shadowledger.ReportHash(got.TrialBalanceSnapshotID, got.SourceExtractHash, got.LinesHash, got.Tolerance, got.Result); h != got.ReportHash {
		t.Fatalf("report_hash does not recompute from the stored report: %s vs %s", h, got.ReportHash)
	}
	// the recomputed comparison of the stored extract against the stored dataset is the stored result
	snap, err := f.s.GetTrialBalance(f.ctx, f.tenant, tb)
	if err != nil {
		t.Fatal(err)
	}
	zoiko := []shadowledger.ZoikoLine{}
	for _, l := range snap.Lines {
		zoiko = append(zoiko, shadowledger.ZoikoLine{AccountCode: l.AccountCode, NetBalance: l.NetBalance})
	}
	tol, _ := shadowledger.ParseAmount(got.Tolerance)
	again := shadowledger.Compare(got.LegacyLines, zoiko, tol)
	if shadowledger.ReportHash(got.TrialBalanceSnapshotID, got.SourceExtractHash, got.LinesHash, got.Tolerance, again) != got.ReportHash {
		t.Fatalf("re-performing the comparison from stored inputs gives another report: %+v", again)
	}

	// a replay returns the kept extract too
	replay, created, err := f.s.CreateShadowEquivalenceReport(f.ctx, f.tenant, req, "0.00", "analyst-2")
	if err != nil || created || replay.ReportID != rep.ReportID || len(replay.LegacyLines) != 3 {
		t.Fatalf("replay: %+v %v %v", replay, created, err)
	}

	// the kept extract is evidence: never edited or removed
	if _, err := f.pool.Exec(context.Background(), `UPDATE shadow_equivalence_legacy_lines SET net_balance = 0 WHERE report_id = $1`, rep.ReportID); err == nil {
		t.Fatal("a recorded legacy line was edited")
	}
	if _, err := f.pool.Exec(context.Background(), `DELETE FROM shadow_equivalence_legacy_lines WHERE report_id = $1`, rep.ReportID); err == nil {
		t.Fatal("a recorded legacy line was deleted")
	}

	// another tenant reads nothing
	if _, err := f.s.GetShadowEquivalenceReport(f.ctx, uuid.NewString(), rep.ReportID); !errors.Is(err, domain.ErrShadowReportNotFound) {
		t.Fatalf("another tenant read the report: %v", err)
	}
}

func TestSL01_TheSameFiguresUnderAnotherSourceLabelAreRefused(t *testing.T) {
	f := newW4Fixture(t)
	tb := validatedTB(t, f, "2026-09", domain.NewDate(2026, 9, 3), 80)
	lines := []shadowledger.LegacyLine{{LegacyAccount: "AR", AccountCode: "1200", NetBalance: "80.00"}, {LegacyAccount: "REV", AccountCode: "4000", NetBalance: "-80.00"}}
	first := shadowReq(tb, "b2", "march.csv", lines...)
	if _, created, err := f.s.CreateShadowEquivalenceReport(f.ctx, f.tenant, first, "0", "analyst-1"); err != nil || !created {
		t.Fatalf("first: %v %v", created, err)
	}
	for name, mutate := range map[string]func(*shadowledger.Request){
		"another ref":    func(q *shadowledger.Request) { q.SourceExtractRef = "april.csv" },
		"another system": func(q *shadowledger.Request) { q.SourceSystem = "OtherERP" },
	} {
		q := first
		mutate(&q)
		if _, _, err := f.s.CreateShadowEquivalenceReport(f.ctx, f.tenant, q, "0", "analyst-1"); !errors.Is(err, domain.ErrShadowReportConflict) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if n := countRows(t, f, `SELECT count(*) FROM shadow_equivalence_reports WHERE tenant_id = $1::uuid`); n != 1 {
		t.Fatalf("a refused replay made a report: %d", n)
	}
}

func TestSL01_TheSuccessRateCoversTheWholeScopeNotThePage(t *testing.T) {
	f := newW4Fixture(t)
	sep := validatedTB(t, f, "2026-09", domain.NewDate(2026, 9, 3), 100)
	oct := validatedTB(t, f, "2026-10", domain.NewDate(2026, 10, 3), 40)
	line := func(amt string) []shadowledger.LegacyLine {
		return []shadowledger.LegacyLine{{LegacyAccount: "AR", AccountCode: "1200", NetBalance: amt}, {LegacyAccount: "REV", AccountCode: "4000", NetBalance: "-" + amt}}
	}
	mk := func(req shadowledger.Request) {
		t.Helper()
		if _, _, err := f.s.CreateShadowEquivalenceReport(f.ctx, f.tenant, req, "0", "analyst-1"); err != nil {
			t.Fatal(err)
		}
	}
	mk(shadowReq(sep, "c1", "sep-v1.csv", line("90.00")...))  // September, NOT_EQUIVALENT, then superseded by
	mk(shadowReq(sep, "c2", "sep-v2.csv", line("100.00")...)) // September, EQUIVALENT (latest)
	mk(shadowReq(oct, "c3", "oct.csv", line("41.00")...))     // October, NOT_EQUIVALENT (newest)

	page, sum, err := f.s.ListShadowEquivalenceReports(f.ctx, f.tenant, f.entity, "", 1)
	if err != nil || len(page) != 1 {
		t.Fatalf("page: %+v %v", page, err)
	}
	if sum.Scopes != 2 || sum.EquivalentCount != 1 || sum.SuccessRate != "0.5000" {
		t.Fatalf("a one-report page must not shrink the success rate to that report: %+v", sum)
	}
	if _, sum, _ := f.s.ListShadowEquivalenceReports(f.ctx, f.tenant, f.entity, "2026-09", 1); sum.Scopes != 1 || sum.SuccessRate != "1.0000" {
		t.Fatalf("September counts its latest report once: %+v", sum)
	}
	all, sum, err := f.s.ListShadowEquivalenceReports(f.ctx, f.tenant, f.entity, "", 0)
	if err != nil || len(all) != 3 || sum != shadowledger.Summarize(all) {
		t.Fatalf("over a full page the SQL agrees with the stated rule: %+v vs %+v", sum, shadowledger.Summarize(all))
	}
}

// Two identical requests racing: the second waits on the dataset's lock and then finds the first's report. The race
// is made deterministic by holding that lock until both are seen waiting on it.
func TestSL01_TwoIdenticalRequestsRacingMakeOneReport(t *testing.T) {
	f := newW4Fixture(t)
	tb := validatedTB(t, f, "2026-09", domain.NewDate(2026, 9, 3), 60)
	req := shadowReq(tb, "d4", "race.csv",
		shadowledger.LegacyLine{LegacyAccount: "AR", AccountCode: "1200", NetBalance: "60.00"},
		shadowledger.LegacyLine{LegacyAccount: "REV", AccountCode: "4000", NetBalance: "-60.00"})

	ctx := context.Background()
	hold, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback(ctx)
	if _, err := hold.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "shadow:"+f.tenant+":"+tb); err != nil {
		t.Fatal(err)
	}

	type out struct {
		rep     *shadowledger.Report
		created bool
		err     error
	}
	results := make([]out, 2)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r, c, err := f.s.CreateShadowEquivalenceReport(f.ctx, f.tenant, req, "0", "analyst-1")
			results[i] = out{r, c, err}
		}(i)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		var waiting int
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("both requests never waited on the dataset's lock (%d waiting)", waiting)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := hold.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()

	made := 0
	for i, r := range results {
		if r.err != nil {
			t.Fatalf("request %d: %v", i, r.err)
		}
		if r.created {
			made++
		}
	}
	if made != 1 || results[0].rep.ReportID != results[1].rep.ReportID {
		t.Fatalf("one report, both answered with it: made %d, ids %s %s", made, results[0].rep.ReportID, results[1].rep.ReportID)
	}
	if n := countRows(t, f, `SELECT count(*) FROM shadow_equivalence_reports WHERE tenant_id = $1::uuid`); n != 1 {
		t.Fatalf("%d reports", n)
	}
	if n := countRows(t, f, `SELECT count(*) FROM shadow_equivalence_legacy_lines WHERE tenant_id = $1::uuid`); n != 2 {
		t.Fatalf("%d recorded legacy lines", n)
	}
}
