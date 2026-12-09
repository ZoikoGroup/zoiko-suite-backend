package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"zoiko.io/purchase-order-svc/internal/domain"
	svcmiddleware "zoiko.io/purchase-order-svc/internal/middleware"
	"zoiko.io/purchase-order-svc/internal/store"
)

// Runs only with TEST_DATABASE_URL (see openTestPool).

func sp(s string) *string { return &s }

func TestPgStore_ContractLink_FilterRollupAndImmutability(t *testing.T) {
	s, owner := openStore(t)
	tenant, entity := uuid.NewString(), uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenant)

	issued := func(label string, contract *string, lines ...domain.LineInput) *domain.OrderDetail {
		d, _, err := s.CreateIssued(ctx, store.IssuedInput{
			CreateDraftInput: store.CreateDraftInput{
				TenantID: tenant, LegalEntityID: entity, CurrencyCode: "USD", ContractID: contract,
				CorrelationID: "corr-" + label, PreparedBy: "maker", Lines: lines,
			},
			ApprovalBasis: domain.ApprovalBasisProcurementCase, ApprovalRef: "case-" + label, ApprovedBy: "approver",
		})
		if err != nil {
			t.Fatalf("issue %s: %v", label, err)
		}
		return d
	}
	two := []domain.LineInput{{ItemRef: "A", Quantity: 10, UnitPrice: 5, UOM: "EA"}, {ItemRef: "B", Quantity: 4, UnitPrice: 5, UOM: "EA"}}

	c1, c2, c3 := "ctr-one", "ctr-two", "ctr-three"
	o1 := issued("o1", &c1, two...)
	issued("o2", &c2, two...)
	issued("o3", nil, two...) // no contract

	// A draft under c1 is pending; a header-only issued order under c3 has no lines.
	draft, _, err := s.CreateDraft(ctx, store.CreateDraftInput{
		TenantID: tenant, LegalEntityID: entity, CurrencyCode: "USD", ContractID: &c1,
		CorrelationID: "corr-d", PreparedBy: "maker", Lines: two,
	})
	if err != nil {
		t.Fatal(err)
	}
	issued("o4", &c3, nil...)

	// Another tenant's order under the same contract id must never count.
	otherTenant := uuid.NewString()
	if _, _, err := s.CreateIssued(svcmiddleware.WithTenant(context.Background(), otherTenant), store.IssuedInput{
		CreateDraftInput: store.CreateDraftInput{
			TenantID: otherTenant, LegalEntityID: uuid.NewString(), CurrencyCode: "USD", ContractID: &c1,
			CorrelationID: "corr-x", PreparedBy: "m", Lines: two,
		},
		ApprovalBasis: domain.ApprovalBasisProcurementCase, ApprovalRef: "case-x", ApprovedBy: "a",
	}); err != nil {
		t.Fatal(err)
	}

	// Receive line 1 of o1 in full, line 2 partly; invoice nothing.
	for i, qty := range []float64{10, 1} {
		if _, err := s.RecordProgress(ctx, tenant, o1.PurchaseOrderID, o1.Lines[i].LineID, "ap04",
			domain.ProgressRequest{Kind: domain.ProgressReceived, Quantity: qty, SourceRef: "rcpt-" + uuid.NewString(), DeltaSign: 1}, ""); err != nil {
			t.Fatalf("receipt: %v", err)
		}
	}

	// Filter.
	got, err := s.ListOrders(ctx, domain.ListOrdersFilter{TenantID: tenant, ContractIDs: []string{c1}})
	if err != nil || len(got) != 2 {
		t.Fatalf("contract filter: %d orders err=%v, want 2 (the issued order and the draft)", len(got), err)
	}
	if got[0].ContractID == nil || *got[0].ContractID != c1 {
		t.Fatalf("contract_id did not round-trip: %+v", got[0].ContractID)
	}
	if all, _ := s.ListOrders(ctx, domain.ListOrdersFilter{TenantID: tenant}); len(all) != 5 {
		t.Fatalf("no filter: %d orders, want 5", len(all))
	}

	// Rollup.
	r, err := s.ContractRollups(ctx, tenant, []string{c1, c2, c3, "ctr-absent"})
	if err != nil {
		t.Fatal(err)
	}
	if r["ctr-absent"].ContractID != "" {
		t.Errorf("a contract with no order must be absent from the store result: %+v", r["ctr-absent"])
	}
	one := r[c1]
	if one.Issued != 1 || one.Pending != 1 || one.Lines != 2 || one.LinesFullyReceived != 1 || one.LinesPartReceived != 2 || one.LinesPartInvoiced != 0 {
		t.Errorf("ctr-one rollup wrong: %+v", one)
	}
	if one.ReceiptStatus != domain.FulfilmentPartial || one.InvoiceStatus != domain.FulfilmentNotStarted {
		t.Errorf("ctr-one: receipt=%s invoice=%s, want PARTIAL / NOT_STARTED", one.ReceiptStatus, one.InvoiceStatus)
	}
	if two := r[c2]; two.ReceiptStatus != domain.FulfilmentNotStarted || two.Issued != 1 {
		t.Errorf("ctr-two rollup wrong: %+v", two)
	}
	if three := r[c3]; three.ReceiptStatus != domain.ContractFulfilNotTracked || three.IssuedWithoutLines != 1 {
		t.Errorf("ctr-three (issued, no lines) should be NOT_TRACKED: %+v", three)
	}

	// The link is fixed once the order leaves DRAFT, and free while it is a draft.
	_, err = owner.Exec(context.Background(), `UPDATE purchase_orders SET contract_id=$1 WHERE purchase_order_id=$2`, "ctr-swapped", o1.PurchaseOrderID)
	if err == nil || !strings.Contains(err.Error(), "cannot change") {
		t.Errorf("changing the contract of an ISSUED order must be refused by the database, got %v", err)
	}
	if _, err := owner.Exec(context.Background(), `UPDATE purchase_orders SET contract_id=$1 WHERE purchase_order_id=$2`, "ctr-fixed", draft.PurchaseOrderID); err != nil {
		t.Errorf("a DRAFT's contract may still be corrected: %v", err)
	}
}
