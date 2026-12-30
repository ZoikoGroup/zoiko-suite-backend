//go:build integration

package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/financial-close-svc/internal/domain"
	svcmiddleware "zoiko.io/financial-close-svc/internal/middleware"
)

// Tracker PC-02b (CTO directive ZS-FIN-CTO-002 C1(a), financial-close B43): the close reads an entity's removed
// subledger controls to find the removals it relies on, whose removers cannot certify it. As the application role,
// under RLS: only this tenant's and this entity's removed SUBLEDGER_CONTROL rows, latest removal first; active rows
// and removed bank-account exclusions are not removals of a control.
func TestPC02b_ListRemovedSubledgerControls(t *testing.T) {
	_, s, ctx, tenantID := newHardeningStore(t)
	entity, other := uuid.NewString(), uuid.NewString()
	add := func(entity, kind, subledger, book, bank, reason string) *domain.CloseRequirement {
		t.Helper()
		cr := newRequirement(tenantID, entity, kind, subledger, book, bank, reason)
		if created, err := s.CreateCloseRequirement(ctx, cr); err != nil || !created {
			t.Fatalf("add %s %s: created=%v err=%v", kind, subledger, created, err)
		}
		return cr
	}
	remove := func(cr *domain.CloseRequirement, by string, at time.Time) {
		t.Helper()
		if _, err := s.RemoveCloseRequirement(ctx, cr.RequirementID, by, "no longer held", at); err != nil {
			t.Fatalf("remove %s: %v", cr.RequirementID, err)
		}
	}
	base := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	stock := add(entity, domain.CloseRequirementSubledgerControl, "STOCK_COUNT", "", "", "")
	assetsTax := add(entity, domain.CloseRequirementSubledgerControl, "ASSETS", "TAX", "", "")
	add(entity, domain.CloseRequirementSubledgerControl, "ASSETS", "STATUTORY", "", "") // active
	exclusion := add(entity, domain.CloseRequirementBankAccountExclusion, "", "", "acct-petty", "petty cash under £200")
	elsewhere := add(other, domain.CloseRequirementSubledgerControl, "STOCK_COUNT", "", "", "")
	remove(stock, "controller-1", base)
	remove(assetsTax, "controller-2", base.Add(48*time.Hour))
	remove(exclusion, "controller-3", base.Add(72*time.Hour))
	remove(elsewhere, "controller-4", base.Add(96*time.Hour))

	got, err := s.ListRemovedSubledgerControls(ctx, entity)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].RequirementID != assetsTax.RequirementID || got[1].RequirementID != stock.RequirementID {
		t.Fatalf("removed controls: %+v; want ASSETS@TAX then STOCK_COUNT", got)
	}
	if got[0].RemovedByPrincipalID != "controller-2" || got[0].RemovedAt == nil || got[0].Kind != domain.CloseRequirementSubledgerControl ||
		got[1].RemovedByPrincipalID != "controller-1" || got[1].RemovalReason != "no longer held" {
		t.Fatalf("removal fields not read: %+v", got)
	}

	otherTenant := svcmiddleware.WithTenant(context.Background(), uuid.NewString())
	if got, err := s.ListRemovedSubledgerControls(otherTenant, entity); err != nil || len(got) != 0 {
		t.Fatalf("another tenant sees %d removals (err %v)", len(got), err)
	}
	if _, err := s.ListRemovedSubledgerControls(context.Background(), entity); err == nil {
		t.Fatal("no tenant in context must be refused")
	}
}
