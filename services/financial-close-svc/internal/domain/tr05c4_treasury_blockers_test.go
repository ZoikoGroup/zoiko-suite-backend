package domain

import (
	"fmt"
	"strings"
	"testing"
)

func TestTreasuryCloseBlockerIssues(t *testing.T) {
	if got := TreasuryCloseBlockerIssues(nil); got != nil {
		t.Fatalf("nothing blocks: %v", got)
	}
	if got := TreasuryCloseBlockerIssues([]TreasuryCloseBlocker{}); got != nil {
		t.Fatalf("an empty list blocks nothing: %v", got)
	}
	one := TreasuryCloseBlockerIssues([]TreasuryCloseBlocker{{Kind: TreasuryBlockerJournalHeld, TransferID: "tr-1",
		AffectsFrom: "2024-03-29", Amount: "100.0000", CurrencyCode: "USD", Reason: "the credit leg is not evidenced"}})
	want := "treasury_transfer_blocked: 1 cross-entity treasury transfer blocking the close: transfer tr-1 JOURNAL_HELD from 2024-03-29, 100.0000 USD: the credit leg is not evidenced"
	if len(one) != 1 || one[0] != want {
		t.Fatalf("got %q", one)
	}
	var many []TreasuryCloseBlocker
	for i := 1; i <= 12; i++ {
		many = append(many, TreasuryCloseBlocker{Kind: TreasuryBlockerLegDatesDiffer, TransferID: fmt.Sprintf("tr-%d", i)})
	}
	got := TreasuryCloseBlockerIssues(many)
	if len(got) != 1 || !strings.HasPrefix(got[0], "treasury_transfer_blocked: 12 cross-entity treasury transfers blocking the close: ") ||
		!strings.Contains(got[0], "transfer tr-10 ") || strings.Contains(got[0], "transfer tr-11 ") || !strings.HasSuffix(got[0], "; and 2 more") {
		t.Fatalf("got %q", got)
	}
	ten := TreasuryCloseBlockerIssues(many[:10])
	if strings.Contains(ten[0], "more") || !strings.Contains(ten[0], "transfer tr-10 ") {
		t.Fatalf("ten named, none left over: %q", ten)
	}
}

func TestTreasuryTransferIsAGate(t *testing.T) {
	if !ValidGate(GateTreasuryTransfer) || ValidGate("TREASURY") || ValidGate("treasury_transfer") {
		t.Fatal("gate validation")
	}
}
