package store_test

// ZS-DATA-001 §18 (migration 000037): money columns hold 12 decimals. A three-decimal KWD amount used to be rounded by
// Postgres on insert into NUMERIC(18,2); now it is stored, posted into the ledger, summed and read back exactly, while
// two-decimal amounts still read back as before ("100.00").

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/general-ledger-svc/internal/domain"
	svcmiddleware "zoiko.io/general-ledger-svc/internal/middleware"
	"zoiko.io/general-ledger-svc/internal/store"
)

func TestPgStore_ThreeDecimalAmountKeptExactlyThroughPosting_RealDB(t *testing.T) {
	pool := openTestPool(t)
	s := store.New(pool, zap.NewNop(), store.WithEventRegion("uk"))
	tenantID := uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	day := domain.NewDate(2026, 7, 15)
	h := &domain.JournalHeader{
		JournalID: uuid.New().String(), TenantID: tenantID, LegalEntityID: uuid.New().String(),
		FiscalPeriod: "2026-07", Status: domain.JournalStatusPending, JournalType: domain.JournalTypeStandard,
		TransactionDate: day, PostingDate: day, CurrencyCode: "KWD",
		CreatedByPrincipalID: "preparer-1", CorrelationID: uuid.New().String(), ApprovalStatus: domain.ApprovalStatusPosted,
	}
	kwd := domain.MustAmount("1234.125")
	lines := []domain.JournalLine{{AccountCode: "1000", DebitAmount: kwd}, {AccountCode: "4000", CreditAmount: kwd}}
	if _, _, err := s.CreateJournal(ctx, h, lines); err != nil {
		t.Fatalf("CreateJournal: %v", err)
	}

	_, stored, err := s.GetJournal(ctx, h.JournalID)
	if err != nil || len(stored) != 2 || stored[0].DebitAmount != kwd || stored[1].CreditAmount != kwd {
		t.Fatalf("journal lines must hold 1234.125 exactly, got %+v %v", stored, err)
	}
	// 1234.125 vs 1234.124 would both have been 123412 cents under SUM*100::bigint.
	d, c, err := s.SumLines(ctx, tenantID, h.JournalID)
	if err != nil || d != kwd || c != kwd {
		t.Fatalf("SumLines %s/%s %v, want 1234.125 each", d, c, err)
	}

	for _, step := range [][2]domain.JournalStatus{
		{domain.JournalStatusPending, domain.JournalStatusValidated},
		{domain.JournalStatusValidated, domain.JournalStatusFinalized},
	} {
		if err := s.TransitionJournal(ctx, tenantID, h.JournalID, step[0], step[1], "preparer-1"); err != nil {
			t.Fatalf("transition to %s: %v", step[1], err)
		}
	}
	entries, _, err := s.QueryLedger(ctx, tenantID, domain.QueryLedgerFilter{LegalEntityID: h.LegalEntityID, JournalID: h.JournalID}, 10)
	if err != nil || len(entries) != 2 {
		t.Fatalf("ledger entries: %d %v", len(entries), err)
	}
	for _, e := range entries {
		got := e.DebitAmount
		if got == "0.00" {
			got = e.CreditAmount
		}
		if got != "1234.125" {
			t.Fatalf("ledger text must be the amount's own, unpadded: %+v", e)
		}
		if a, err := domain.ParseAmount(got); err != nil || a != kwd {
			t.Fatalf("the ledger must hold what the journal held: entry %+v", e)
		}
	}
}

// Two-decimal amounts keep their exact text, which signed snapshots, hashes and the API are computed over.
func TestPgStore_TwoDecimalTextUnchanged_RealDB(t *testing.T) {
	pool := openTestPool(t)
	s := store.New(pool, zap.NewNop(), store.WithEventRegion("uk"))
	tenantID := uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	h := cashJournalOn(t, ctx, s, tenantID, uuid.New().String(), domain.NewDate(2026, 7, 15), domain.MustAmount("80"))
	entries, _, err := s.QueryLedger(ctx, tenantID, domain.QueryLedgerFilter{LegalEntityID: h.LegalEntityID, JournalID: h.JournalID}, 10)
	if err != nil || len(entries) != 2 {
		t.Fatalf("%d %v", len(entries), err)
	}
	if entries[0].DebitAmount != "80.00" || entries[0].CreditAmount != "0.00" {
		t.Fatalf("want 80.00/0.00 as NUMERIC(18,2) stored them, got %q/%q", entries[0].DebitAmount, entries[0].CreditAmount)
	}
}
