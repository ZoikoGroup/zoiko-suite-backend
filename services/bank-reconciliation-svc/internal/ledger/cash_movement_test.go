package ledger_test

// Unit tests for the signed, per-account cash movement that replaced
// NetAmount. NetAmount summed one side of a balanced journal, so it was
// always positive and carried no direction at all — which is why comparing
// its magnitude to a statement line's magnitude let a payment out reconcile
// against a receipt in.
//
// BR-01: the movement is exact (CashMovement), not rounded cents
// (CashMovementCents / ToCents, removed). Every guarantee below held before
// and still holds; the last two tests are what cents couldn't do.

import (
	"encoding/json"
	"math/big"
	"testing"

	"zoiko.io/bank-reconciliation-svc/internal/exact"
	"zoiko.io/bank-reconciliation-svc/internal/ledger"
)

func journal(lines ...ledger.JournalLine) ledger.Journal {
	return ledger.Journal{JournalID: "j1", Status: "FINALIZED", Lines: lines}
}

func dec(s string) exact.Decimal { return exact.Must(s) }

func rat(s string) *big.Rat { return dec(s).Rat() }

func TestCashMovement_DebitToCashIsMoneyIn(t *testing.T) {
	j := journal(
		ledger.JournalLine{AccountCode: "1000", DebitAmount: dec("500")},
		ledger.JournalLine{AccountCode: "4000", CreditAmount: dec("500")},
	)
	got, touched := j.CashMovement("1000")
	if !touched {
		t.Fatal("journal posts to 1000 but was reported as not touching it")
	}
	if got.Cmp(rat("500")) != 0 {
		t.Fatalf("got %s, want +500 — a debit to the bank account is money IN", got.FloatString(2))
	}
}

func TestCashMovement_CreditToCashIsMoneyOut(t *testing.T) {
	j := journal(
		ledger.JournalLine{AccountCode: "1000", CreditAmount: dec("500")},
		ledger.JournalLine{AccountCode: "5000", DebitAmount: dec("500")},
	)
	got, _ := j.CashMovement("1000")
	if got.Cmp(rat("-500")) != 0 {
		t.Fatalf("got %s, want -500 — a credit to the bank account is money OUT", got.FloatString(2))
	}
}

// The two directions must not produce the same number. This is the whole
// defect in one assertion: under the old magnitude comparison they did.
func TestCashMovement_DirectionsAreDistinguishable(t *testing.T) {
	in, _ := journal(ledger.JournalLine{AccountCode: "1000", DebitAmount: dec("500")}).CashMovement("1000")
	out, _ := journal(ledger.JournalLine{AccountCode: "1000", CreditAmount: dec("500")}).CashMovement("1000")
	if in.Cmp(out) == 0 {
		t.Fatalf("money in and money out both reported as %s — direction is not being distinguished", in.FloatString(2))
	}
}

// Not touching an account is not the same as netting to zero on it: one means
// the journal has nothing to do with this bank account, the other that its
// movements cancel. A caller must be able to tell them apart.
func TestCashMovement_UntouchedAccountIsNotZeroMovement(t *testing.T) {
	j := journal(
		ledger.JournalLine{AccountCode: "5000", DebitAmount: dec("500")},
		ledger.JournalLine{AccountCode: "4000", CreditAmount: dec("500")},
	)
	if got, touched := j.CashMovement("1000"); touched {
		t.Fatalf("journal does not post to 1000 but reported touched with %s", got.FloatString(2))
	}

	netsToZero := journal(
		ledger.JournalLine{AccountCode: "1000", DebitAmount: dec("500")},
		ledger.JournalLine{AccountCode: "1000", CreditAmount: dec("500")},
	)
	got, touched := netsToZero.CashMovement("1000")
	if !touched || got.Sign() != 0 {
		t.Fatalf("got (%s, %v), want (0, true) for a journal whose movements on 1000 cancel", got.FloatString(2), touched)
	}
}

// 60.10 + 40.20 == 100.30 is false in binary floating point, and this
// comparison decides whether money is declared reconciled.
func TestCashMovement_SumsExactly(t *testing.T) {
	j := journal(
		ledger.JournalLine{AccountCode: "1000", DebitAmount: dec("60.10")},
		ledger.JournalLine{AccountCode: "1000", DebitAmount: dec("40.20")},
	)
	got, _ := j.CashMovement("1000")
	if got.Cmp(rat("100.30")) != 0 {
		t.Fatalf("got %s, want 100.30 — the sum must be exact", got.FloatString(2))
	}
}

// What cents could not do: keep a 3-decimal currency's last digit, and tell
// one cent apart near 1e14.
func TestCashMovement_KeepsEveryDigit(t *testing.T) {
	for _, amount := range []string{"1.234", "98765432109876.53"} {
		got, _ := journal(ledger.JournalLine{AccountCode: "1000", DebitAmount: dec(amount)}).CashMovement("1000")
		if got.Cmp(rat(amount)) != 0 {
			t.Errorf("got %s, want exactly %s", got.FloatString(12), amount)
		}
	}
}

// general-ledger-svc writes amounts as bare JSON numbers with every decimal
// place. Decoding must keep them exact (it went through float64 before).
func TestJournalJSON_DecodesAmountsExactly(t *testing.T) {
	var j ledger.Journal
	body := `{"journal_id":"j1","status":"FINALIZED","lines":[{"account_code":"1000","debit_amount":98765432109876.53,"credit_amount":0}]}`
	if err := json.Unmarshal([]byte(body), &j); err != nil {
		t.Fatal(err)
	}
	if j.Lines[0].DebitAmount.String() != "98765432109876.53" {
		t.Fatalf("decoded %s; the last digit was lost", j.Lines[0].DebitAmount)
	}
}
