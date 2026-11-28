package kernel

import (
	"math/big"
	"testing"

	"zoiko.io/general-ledger-svc/internal/domain"
)

// The kernel's storage bound is the column scale the rest of the service uses (migration 000037).
func TestLedgerScaleMatchesDomain(t *testing.T) {
	if LedgerScale != domain.AmountScale || LedgerIntegerDigits != domain.AmountIntegerDigits {
		t.Fatalf("kernel %d/%d, domain %d/%d", LedgerScale, LedgerIntegerDigits, domain.AmountScale, domain.AmountIntegerDigits)
	}
}

func TestParseLedgerAmount(t *testing.T) {
	for _, s := range []string{"0", "100", "100.00", "1.005", "0.000000000001", "99999999999999999999999999.999999999999"} {
		if _, ok := parseLedgerAmount(s, false); !ok {
			t.Errorf("%q refused", s)
		}
	}
	for _, s := range []string{"", "-1", "1e3", "1e100000000", "1/3", "0.0000000000001", "100000000000000000000000000", "1,000.00", " ", "."} {
		if _, ok := parseLedgerAmount(s, false); ok {
			t.Errorf("%q accepted", s)
		}
	}
	if r, ok := parseLedgerAmount("-12.5", true); !ok || r.Cmp(big.NewRat(-25, 2)) != 0 {
		t.Fatalf("signed: %v %v", r, ok)
	}
}

// Two decimals or fewer render exactly as before, so stored totals, hashes and signatures over existing records do
// not move; more decimals render in full, never rounded.
func TestMoneyKeepsTwoDecimalRenderingAndNeverRounds(t *testing.T) {
	for in, want := range map[string]string{"100": "100.00", "100.5": "100.50", "0": "0.00", "-3.25": "-3.25", "1.005": "1.005", "0.123456789012": "0.123456789012", "2.5000": "2.50"} {
		r, _ := new(big.Rat).SetString(in)
		if got := money(r); got != want {
			t.Errorf("money(%s) = %s, want %s", in, got, want)
		}
	}
	if got := money(big.NewRat(1, 3)); got != "0.333333333333" {
		t.Errorf("a non-terminating value renders at the ledger scale: %s", got)
	}
}

func TestFitsUnits(t *testing.T) {
	r, _ := new(big.Rat).SetString("1.005")
	if fitsUnits(r, 2) || !fitsUnits(r, 3) {
		t.Fatal("1.005 fits KWD (3), not USD (2)")
	}
	if w, _ := new(big.Rat).SetString("100.00"); !fitsUnits(w, 0) {
		t.Fatal("a whole amount fits JPY")
	}
}

// A migration's figures are the book's opening balances: a KWD book takes three decimals, a USD book refuses them, and
// nothing is rounded on the way in.
func TestMigrationAmountsFitTheBookCurrency(t *testing.T) {
	req := StageRequest{
		SourceTotals:  MigrationTotals{Debit: "10.005", Credit: "10.005"},
		ControlTotals: map[string]ControlTotal{"AR": {Total: "10.005", Ref: "ar-report"}},
		Lines:         []MigrationLineInput{migLine("a", "1100", "10.005", ""), migLine("b", "3000", "", "10.005")},
	}
	if err := migAmountsFitCurrency(req, "KWD", 3); err != nil {
		t.Fatalf("KWD: %v", err)
	}
	err := migAmountsFitCurrency(req, "USD", 2)
	e, ok := AsException(err)
	if !ok || e.Code != "MIGRATION_INVALID" {
		t.Fatalf("USD: %v", err)
	}
	if issues, _ := e.Facts["issues"].([]MigrationIssue); len(issues) != 5 {
		t.Fatalf("every over-precise figure is named: %v", e.Facts["issues"])
	}
	if err := migAmountsFitCurrency(req, "JPY", 0); err == nil {
		t.Fatal("JPY refuses decimals")
	}
}

func TestNormAmountKeepsExistingHashes(t *testing.T) {
	if normAmount("100") != "100.00" || normAmount("100.5") != "100.50" || normAmount("1.005") != "1.005" {
		t.Fatalf("%s %s %s", normAmount("100"), normAmount("100.5"), normAmount("1.005"))
	}
}
