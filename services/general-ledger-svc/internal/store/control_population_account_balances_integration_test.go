//go:build integration

package store_test

// BR-02b: the account-balances control population. One record per requested
// account and currency: the sum of EVERY posted ledger entry dated on or
// before as_of (the account's balance at that cut-off), signed by
// normal_balance. bank-reconciliation-svc compares it with a bank statement's
// closing balance.

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"zoiko.io/general-ledger-svc/internal/domain"
)

func (f *w4Fixture) ab(t *testing.T, codes []string, nb, asOf string, limit int, after string) *domain.ControlPopulationPage {
	t.Helper()
	p, err := f.s.QueryAccountBalancesPopulation(f.ctx, f.tenant, domain.AccountBalancesQuery{
		LegalEntityID: f.entity, AccountCodes: codes, NormalBalance: nb, AsOf: asOf, Limit: limit, AfterRecordID: after,
	})
	if err != nil {
		t.Fatalf("QueryAccountBalancesPopulation: %v", err)
	}
	return p
}

// The cash account's balance at the cut-off is every posting up to and
// including that day, across fiscal periods, never one dated after it.
func TestAccountBalances_CumulativeToCutoff_InclusiveBoundary_ExactSigned(t *testing.T) {
	f := newW4Fixture(t)
	f.journal(t, "2026-07", "EUR", domain.NewDate(2026, 7, 31), dr("1000", 10000), cr("3000", 10000)) // earlier period
	f.journal(t, "2026-08", "EUR", domain.NewDate(2026, 8, 14), dr("6000", 1200), cr("1000", 1200))   // cheque #881
	f.journal(t, "2026-08", "EUR", domain.NewDate(2026, 8, 15), dr("1000", 5000), cr("4000", 5000))   // the cut-off day itself
	f.journal(t, "2026-08", "EUR", domain.NewDate(2026, 8, 15), dr("1000", 0.10), cr("4000", 0.10))
	f.journal(t, "2026-08", "EUR", domain.NewDate(2026, 8, 15), dr("1000", 0.20), cr("4000", 0.20))
	f.journal(t, "2026-08", "EUR", domain.NewDate(2026, 8, 16), dr("1000", 999), cr("4000", 999)) // after the cut-off
	f.journal(t, "2026-08", "EUR", domain.NewDate(2026, 8, 15), dr("1100", 77), cr("4000", 77))   // another account

	p := f.ab(t, []string{"1000"}, "DEBIT", "2026-08-15", 100, "")
	if len(p.Records) != 1 || p.DeclaredTotals.RowCount != 1 {
		t.Fatalf("one account, one currency: %+v", p.Records)
	}
	r := p.Records[0]
	if r.RecordID != "1000:EUR" || r.Reference != "1000" || r.Currency != "EUR" || r.Date != "2026-08-15" {
		t.Fatalf("record identity wrong: %+v", r)
	}
	// 10000 - 1200 + 5000 + 0.10 + 0.20 = 13800.30, exactly (0.1 + 0.2 is not 0.30000000000000004 here).
	if r.Amount != "13800.30" || p.DeclaredTotals.Totals["EUR"] != "13800.30" {
		t.Fatalf("balance %q / declared %v, want 13800.30 exactly", r.Amount, p.DeclaredTotals.Totals)
	}
	if r.Attributes["account_code"] != "1000" || r.Attributes["as_of"] != "2026-08-15" || r.Attributes["entry_count"] != "5" ||
		r.Attributes["max_entry_seq"] == "" {
		t.Fatalf("attributes: %+v", r.Attributes)
	}
	if !strings.HasPrefix(p.Watermark, "gl13:n=1;entry_seq=") {
		t.Fatalf("watermark %q", p.Watermark)
	}

	// CREDIT normal balance flips the sign; the day before excludes the 15th.
	c := f.ab(t, []string{"1000"}, "CREDIT", "2026-08-14", 100, "")
	if c.Records[0].Amount != "-8800.00" {
		t.Fatalf("credit-signed balance at 14 Aug: %q, want -8800.00", c.Records[0].Amount)
	}
}

// No posting at all (a new cash account) is an empty population, not an
// error and not a fabricated zero row: the consumer decides it means zero.
func TestAccountBalances_NoPostings_EmptyPopulation(t *testing.T) {
	f := newW4Fixture(t)
	f.journal(t, "2026-08", "EUR", domain.NewDate(2026, 8, 20), dr("1000", 5), cr("4000", 5)) // only after the cut-off
	p := f.ab(t, []string{"1000"}, "DEBIT", "2026-08-15", 100, "")
	if len(p.Records) != 0 || p.DeclaredTotals.RowCount != 0 || len(p.DeclaredTotals.Totals) != 0 {
		t.Fatalf("want an empty population: %+v", p)
	}
	if !strings.HasPrefix(p.Watermark, "gl13:n=0;entry_seq=0;md5=") {
		t.Fatalf("watermark %q", p.Watermark)
	}
}

// A cash account carrying two currencies yields two records, never a netted
// one; several accounts page in record order with a stable watermark.
func TestAccountBalances_CurrenciesSplit_Paging_StableWatermark(t *testing.T) {
	f := newW4Fixture(t)
	d := domain.NewDate(2026, 8, 1)
	f.journal(t, "2026-08", "EUR", d, dr("1000", 10), cr("4000", 10))
	f.journal(t, "2026-08", "USD", d, dr("1000", 3), cr("4000", 3))
	f.journal(t, "2026-08", "EUR", d, dr("1010", 4.5), cr("4000", 4.5))

	all := f.ab(t, []string{"1000", "1010"}, "DEBIT", "2026-08-31", 100, "")
	m := byID(all)
	if len(m) != 3 || m["1000:EUR"].Amount != "10.00" || m["1000:USD"].Amount != "3.00" || m["1010:EUR"].Amount != "4.50" {
		t.Fatalf("records: %+v", all.Records)
	}
	if all.DeclaredTotals.Totals["EUR"] != "14.50" || all.DeclaredTotals.Totals["USD"] != "3.00" {
		t.Fatalf("totals: %v", all.DeclaredTotals.Totals)
	}
	seen := map[string]bool{}
	after := ""
	for i := 0; i < 5; i++ {
		p := f.ab(t, []string{"1000", "1010"}, "DEBIT", "2026-08-31", 1, after)
		if p.Watermark != all.Watermark || p.DeclaredTotals.RowCount != 3 {
			t.Fatalf("page %d: watermark/declared totals must not change between pages", i)
		}
		for _, r := range p.Records {
			if seen[r.RecordID] {
				t.Fatalf("record %s returned twice", r.RecordID)
			}
			seen[r.RecordID] = true
		}
		if p.NextRecordID == "" {
			break
		}
		after = p.NextRecordID
	}
	if len(seen) != 3 {
		t.Fatalf("paging returned %d records, want 3", len(seen))
	}
}

// A back-dated posting moves the watermark, even when it nets to zero (an
// original and its reversal): the population changed, so a frozen copy is
// stale. A posting dated after the cut-off changes nothing.
func TestAccountBalances_BackdatedPostingMovesWatermark_LaterPostingDoesNot(t *testing.T) {
	f := newW4Fixture(t)
	f.journal(t, "2026-08", "EUR", domain.NewDate(2026, 8, 10), dr("1000", 100), cr("4000", 100))
	before := f.ab(t, []string{"1000"}, "DEBIT", "2026-08-15", 100, "")

	f.journal(t, "2026-08", "EUR", domain.NewDate(2026, 8, 16), dr("1000", 7), cr("4000", 7))
	if later := f.ab(t, []string{"1000"}, "DEBIT", "2026-08-15", 100, ""); later.Watermark != before.Watermark {
		t.Fatal("a posting after the cut-off must not move the watermark")
	}

	orig := f.journal(t, "2026-08", "EUR", domain.NewDate(2026, 8, 12), dr("1000", 50), cr("4000", 50))
	f.reverse(t, orig, "2026-08", "EUR", domain.NewDate(2026, 8, 12), dr("1000", 50), cr("4000", 50))
	after := f.ab(t, []string{"1000"}, "DEBIT", "2026-08-15", 100, "")
	if after.Records[0].Amount != "100.00" {
		t.Fatalf("original + reversal net to zero: balance %q, want 100.00", after.Records[0].Amount)
	}
	if after.Records[0].Attributes["entry_count"] != "3" {
		t.Fatalf("both the original and its reversal are entries: %+v", after.Records[0].Attributes)
	}
	if after.Watermark == before.Watermark {
		t.Fatal("a back-dated pair that nets to zero still changes the population and must move the watermark")
	}
}

// Other entities and other tenants are never included.
func TestAccountBalances_EntityAndTenantIsolation(t *testing.T) {
	f := newW4Fixture(t)
	d := domain.NewDate(2026, 8, 1)
	f.journal(t, "2026-08", "EUR", d, dr("1000", 10), cr("4000", 10))
	f.journalAs(t, f.tenant, uuid.New().String(), "2026-08", "EUR", d, dr("1000", 500), cr("4000", 500))
	other := uuid.New().String()
	f.journalAs(t, other, f.entity, "2026-08", "EUR", d, dr("1000", 900), cr("4000", 900))

	p := f.ab(t, []string{"1000"}, "DEBIT", "2026-08-31", 100, "")
	if len(p.Records) != 1 || p.Records[0].Amount != "10.00" {
		t.Fatalf("another entity's or tenant's postings leaked: %+v", p.Records)
	}
	// The population is a read: it inserts nothing.
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM trial_balance_snapshots WHERE tenant_id = $1`, f.tenant).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("reading account-balances must not insert anything")
	}
}
