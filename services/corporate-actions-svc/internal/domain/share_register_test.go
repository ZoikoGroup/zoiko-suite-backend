package domain

import (
	"errors"
	"testing"
	"time"
)

func tx(id string, typ ShareTxnType, qty int64, from, to, date string, n int) ShareTransaction {
	return ShareTransaction{TxnID: id, TxnType: typ, Quantity: qty, FromHolderID: from, ToHolderID: to, EffectiveDate: date,
		Status: ShareTxnEffective, CreatedAt: time.Unix(int64(n), 0)}
}

func TestReplayLedger_OrdersByDateAndRejectsNegativeAtAnyPoint(t *testing.T) {
	// Listed out of order: the transfer is dated after the issue, so it is valid once replayed by date.
	ok := []ShareTransaction{
		tx("2", ShareTxnTransfer, 40, "a", "b", "2026-02-01", 2),
		tx("1", ShareTxnIssue, 100, "", "a", "2026-01-01", 1),
	}
	issued, pos, err := ReplayLedger(ok, 100)
	if err != nil || issued != 100 || pos["a"] != 60 || pos["b"] != 40 {
		t.Fatalf("issued=%d pos=%v err=%v", issued, pos, err)
	}
	// Valid in total but negative in the middle: the transfer is dated before the issue.
	bad := []ShareTransaction{
		tx("1", ShareTxnIssue, 100, "", "a", "2026-03-01", 1),
		tx("2", ShareTxnTransfer, 40, "a", "b", "2026-02-01", 2),
	}
	if _, _, err := ReplayLedger(bad, 100); !errors.Is(err, ErrShareRegisterInvariant) {
		t.Fatalf("err = %v, want invariant", err)
	}
}

func TestReplayLedger_AuthorisedCapAndCancellation(t *testing.T) {
	if _, _, err := ReplayLedger([]ShareTransaction{tx("1", ShareTxnIssue, 101, "", "a", "2026-01-01", 1)}, 100); !errors.Is(err, ErrShareRegisterInvariant) {
		t.Fatalf("over-authorised: %v", err)
	}
	// Cancelling frees headroom: issue 100, cancel 60, issue 60 stays within 100.
	ledger := []ShareTransaction{
		tx("1", ShareTxnIssue, 100, "", "a", "2026-01-01", 1),
		tx("2", ShareTxnCancel, 60, "a", "", "2026-02-01", 2),
		tx("3", ShareTxnIssue, 60, "", "b", "2026-03-01", 3),
	}
	issued, pos, err := ReplayLedger(ledger, 100)
	if err != nil || issued != 100 || pos["a"] != 40 || pos["b"] != 60 {
		t.Fatalf("issued=%d pos=%v err=%v", issued, pos, err)
	}
	// A holder reduced to zero is not listed.
	_, pos, _ = ReplayLedger([]ShareTransaction{tx("1", ShareTxnIssue, 5, "", "a", "2026-01-01", 1), tx("2", ShareTxnCancel, 5, "a", "", "2026-01-02", 2)}, 100)
	if _, present := pos["a"]; present {
		t.Fatalf("zero position listed: %v", pos)
	}
}

func TestCheckLedgerWith_RemovingATransactionIsChecked(t *testing.T) {
	counted := []ShareTransaction{
		tx("1", ShareTxnIssue, 100, "", "a", "2026-01-01", 1),
		tx("2", ShareTxnTransfer, 70, "a", "b", "2026-02-01", 2),
		tx("3", ShareTxnTransfer, 20, "b", "c", "2026-03-01", 3),
	}
	if err := CheckLedgerWith(counted, nil, "2", 100); !errors.Is(err, ErrShareRegisterInvariant) {
		t.Fatalf("removing a transfer that funds a later one: %v", err)
	}
	if err := CheckLedgerWith(counted, nil, "3", 100); err != nil {
		t.Fatalf("removing the last transfer: %v", err)
	}
}

func TestBuildClassCapTable_PercentagesAndReconciliation(t *testing.T) {
	c := ShareClass{ShareClassID: "c", ClassCode: "ORD", AuthorizedQuantity: 1000}
	counted := []ShareTransaction{
		tx("1", ShareTxnIssue, 300, "", "a", "2026-01-01", 1),
		tx("2", ShareTxnIssue, 100, "", "b", "2026-01-02", 2),
	}
	ct, err := BuildClassCapTable(c, counted, "2026-12-31")
	if err != nil || !ct.Reconciled || ct.IssuedQuantity != 400 {
		t.Fatalf("%+v err=%v", ct, err)
	}
	if ct.Holders[0].HolderID != "a" || ct.Holders[0].Percent != 75 || ct.Holders[1].Percent != 25 {
		t.Fatalf("holders: %+v", ct.Holders)
	}
	// Superseded and reversal rows never count.
	rev := tx("3", ShareTxnIssue, 50, "", "c", "2026-01-03", 3)
	rev.ReversesTxnID = "1"
	if rev.Counts() {
		t.Fatal("a reversal row was counted")
	}
	sup := tx("4", ShareTxnIssue, 50, "", "c", "2026-01-03", 4)
	sup.Status = ShareTxnSuperseded
	if sup.Counts() {
		t.Fatal("a superseded row was counted")
	}
}
