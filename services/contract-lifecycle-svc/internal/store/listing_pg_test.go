package store_test

import (
	"testing"
	"time"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// Runs only with TEST_DATABASE_URL (see openTestPool). Covers the SQL the pure
// contractWhere tests cannot: the metadata columns round-trip, the list filters
// and total, tenant isolation and the summary aggregate.
func TestPgStore_MetadataFiltersAndSummary(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	audit := store.Audit{ActorID: "drafter-1"}

	notice := 45
	gb := newContract("le-gb", "drafter-1")
	gb.Jurisdiction, gb.TemplateID, gb.AutoRenew, gb.RenewalNoticeDays = "GB", "tpl-1", true, &notice
	soon := "2027-01-15"
	gb.EffectiveTo = &soon
	us := newContract("le-us", "drafter-1")
	us.Jurisdiction, us.Title = "US-DE", "Other Agreement"
	for _, c := range []*domain.Contract{gb, us} {
		if err := s.CreateContract(ctx, c, audit); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	// Another tenant's contract must never appear.
	other := newContract("le-gb", "x")
	other.Jurisdiction = "GB"
	if err := s.CreateContract(tenantCtx("tenant-b"), other, store.Audit{ActorID: "x"}); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetContract(ctx, gb.ContractID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Jurisdiction != "GB" || got.TemplateID != "tpl-1" || !got.AutoRenew || got.RenewalNoticeDays == nil || *got.RenewalNoticeDays != 45 {
		t.Fatalf("metadata did not round-trip: %+v", got)
	}

	page, total, err := s.ListContracts(ctx, domain.ContractFilter{Jurisdiction: "GB"})
	if err != nil || total != 1 || len(page) != 1 || page[0].ContractID != gb.ContractID {
		t.Fatalf("jurisdiction filter: total=%d len=%d err=%v", total, len(page), err)
	}
	page, total, _ = s.ListContracts(ctx, domain.ContractFilter{Limit: 1})
	if total != 2 || len(page) != 1 {
		t.Fatalf("pagination: total=%d len=%d, want 2 and 1", total, len(page))
	}
	_, total, _ = s.ListContracts(ctx, domain.ContractFilter{Query: "other"})
	if total != 1 {
		t.Fatalf("title search: total=%d, want 1", total)
	}
	now := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	_, total, _ = s.ListContracts(ctx, domain.ContractFilter{RenewalWithinDays: 90, Now: now})
	if total != 1 {
		t.Fatalf("renewal window: total=%d, want 1", total)
	}

	sum, err := s.SummarizeContracts(ctx, "", 90, now)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Total != 2 || sum.ByStatus[domain.ContractStatusDraft] != 2 || sum.RenewalsDue != 1 {
		t.Fatalf("summary wrong: %+v", sum)
	}
	if _, err := s.RecordExecution(ctx, gb.ContractID, &domain.RecordExecutionRequest{}, audit); err == nil {
		t.Fatal("record-execution on a DRAFT must still be refused")
	}
}
