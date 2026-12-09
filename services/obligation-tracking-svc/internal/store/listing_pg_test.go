package store_test

import (
	"testing"
	"time"

	"zoiko.io/obligation-tracking-svc/internal/domain"
	"zoiko.io/obligation-tracking-svc/internal/store"
)

// Runs only with TEST_DATABASE_URL (see openTestPool). Covers the SQL the pure
// obligationWhere tests cannot: filters, total, tenant isolation, summary, rollup.
func TestPgStore_FiltersSummaryAndRollup(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	now := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)

	mk := func(src, due string, risk domain.RiskLevel) *domain.Obligation {
		o := newObligation("le-1", "maker-1")
		o.SourceID, o.DueDate, o.RiskLevel = src, due, risk
		if err := s.CreateObligation(ctx, o); err != nil {
			t.Fatalf("create: %v", err)
		}
		return o
	}
	mk("ctr-A", "2026-11-01", domain.RiskLevelHigh)   // overdue
	mk("ctr-A", "2026-12-20", domain.RiskLevelLow)    // due soon
	mk("ctr-B", "2027-06-01", domain.RiskLevelMedium) // later
	other := newObligation("le-1", "x")
	other.SourceID = "ctr-A"
	if err := s.CreateObligation(tenantCtx("tenant-b"), other); err != nil {
		t.Fatal(err)
	}

	page, total, err := s.ListObligations(ctx, domain.ObligationFilter{SourceID: "ctr-A"})
	if err != nil || total != 2 || len(page) != 2 {
		t.Fatalf("source filter: total=%d len=%d err=%v", total, len(page), err)
	}
	if page[0].DueDate != "2026-11-01" {
		t.Errorf("want soonest due first, got %s", page[0].DueDate)
	}
	_, total, _ = s.ListObligations(ctx, domain.ObligationFilter{Overdue: true, Now: now})
	if total != 1 {
		t.Errorf("overdue: total=%d, want 1", total)
	}
	_, total, _ = s.ListObligations(ctx, domain.ObligationFilter{DueBefore: "2026-12-31"})
	if total != 2 {
		t.Errorf("due_before: total=%d, want 2", total)
	}
	_, total, _ = s.ListObligations(ctx, domain.ObligationFilter{Limit: 1})
	if total != 3 {
		t.Errorf("total must ignore the page size: %d", total)
	}

	sum, err := s.SummarizeObligations(ctx, "", "", 30, now)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Total != 3 || sum.Open != 3 || sum.Overdue != 1 || sum.DueSoon != 1 {
		t.Fatalf("summary wrong: %+v", sum)
	}

	roll, err := s.RollupBySource(ctx, "", "CONTRACT", nil, now)
	if err != nil || len(roll) != 2 {
		t.Fatalf("rollup: %v %+v", err, roll)
	}
	if roll[0].SourceID != "ctr-A" || roll[0].Overdue != 1 || roll[0].HighestOpenRisk == nil || *roll[0].HighestOpenRisk != domain.RiskLevelHigh {
		t.Errorf("ctr-A rollup wrong: %+v", roll[0])
	}
	if roll[0].NextDueDate == nil || *roll[0].NextDueDate != "2026-11-01" {
		t.Errorf("next due wrong: %+v", roll[0].NextDueDate)
	}
}
