package domain

import (
	"errors"
	"strings"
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

func capTableOf(classes ...ClassCapTable) CapTable {
	return CapTable{LegalEntityID: "le-1", AsOf: "2026-06-30", Classes: classes}
}

func ordClass(issued int64, holders ...HolderPosition) ClassCapTable {
	return ClassCapTable{ShareClassID: "c1", ClassCode: "ORD", AuthorizedQuantity: 1000, IssuedQuantity: issued, Holders: holders}
}

func TestSnapshotDrift_ReportsOnlyChangesToOwnershipPositions(t *testing.T) {
	cert := capTableOf(ordClass(300, HolderPosition{HolderID: "alice", Quantity: 300}))
	if d := SnapshotDrift(cert, cert); len(d) != 0 {
		t.Fatalf("an unchanged register has no drift: %v", d)
	}
	// authorised capital moves, and a new class with nothing issued appears: no one's holding changed
	cur := capTableOf(func() ClassCapTable {
		c := ordClass(300, HolderPosition{HolderID: "alice", Quantity: 300})
		c.AuthorizedQuantity = 5000
		return c
	}(),
		ClassCapTable{ShareClassID: "c2", ClassCode: "PREF", IssuedQuantity: 0})
	if d := SnapshotDrift(cert, cur); len(d) != 0 {
		t.Fatalf("a new empty class or a changed authorised quantity is not drift: %v", d)
	}
	// a back-dated issue to a new holder
	cur = capTableOf(ordClass(400, HolderPosition{HolderID: "alice", Quantity: 300}, HolderPosition{HolderID: "bob", Quantity: 100}))
	d := SnapshotDrift(cert, cur)
	if len(d) != 2 || !strings.Contains(d[0], "400 now") || !strings.Contains(d[1], "bob held 0 when certified, 100 now") {
		t.Fatalf("a back-dated issue: %v", d)
	}
	// a holder who sold out, and a holder whose position moved
	cur = capTableOf(ordClass(300, HolderPosition{HolderID: "carol", Quantity: 300}))
	d = SnapshotDrift(cert, cur)
	if len(d) != 2 || !strings.Contains(d[0], "alice held 300 when certified, 0 now") || !strings.Contains(d[1], "carol held 0 when certified, 300 now") {
		t.Fatalf("holders changed: %v", d)
	}
	// a class that now has shares as of the date but is not in the certification
	cur = capTableOf(ordClass(300, HolderPosition{HolderID: "alice", Quantity: 300}), ClassCapTable{ShareClassID: "c2", ClassCode: "PREF", IssuedQuantity: 50})
	if d := SnapshotDrift(cert, cur); len(d) != 1 || !strings.Contains(d[0], "PREF") {
		t.Fatalf("a class with shares that the certification does not show: %v", d)
	}
}

func TestReconcileLedger_NoNegativePositionsAndNoUnexplainedCapitalDelta(t *testing.T) {
	ledger := []ShareTransaction{
		tx("1", ShareTxnIssue, 100, "", "a", "2026-01-01", 1),
		tx("2", ShareTxnTransfer, 30, "a", "b", "2026-01-02", 2),
		tx("3", ShareTxnCancel, 20, "a", "", "2026-01-03", 3),
	}
	rec, err := ReconcileLedger(ledger, 100)
	if err != nil || rec.Issued != 80 || rec.HeldTotal != 80 || rec.Cancelled != 20 || rec.Delta != 0 {
		t.Fatalf("reconciliation: %+v %v", rec, err)
	}
	// Cancelling more than a holder has, transferring more than they have, or transferring before they were issued
	// anything would leave a negative position: refused.
	for name, bad := range map[string][]ShareTransaction{
		"cancel more than held":              append(append([]ShareTransaction(nil), ledger...), tx("4", ShareTxnCancel, 51, "a", "", "2026-01-04", 4)),
		"transfer more than held":            append(append([]ShareTransaction(nil), ledger...), tx("4", ShareTxnTransfer, 51, "a", "c", "2026-01-04", 4)),
		"transfer before the issue":          {tx("1", ShareTxnTransfer, 5, "a", "b", "2025-12-31", 1), tx("2", ShareTxnIssue, 10, "", "a", "2026-01-01", 2)},
		"issue past the authorised quantity": append(append([]ShareTransaction(nil), ledger...), tx("4", ShareTxnIssue, 21, "", "c", "2026-01-04", 4)),
	} {
		if _, err := ReconcileLedger(bad, 100); !errors.Is(err, ErrShareRegisterInvariant) {
			t.Errorf("%s: %v", name, err)
		}
		if err := CheckLedgerWith(bad[:len(bad)-1], &bad[len(bad)-1], "", 100); name != "transfer before the issue" && !errors.Is(err, ErrShareRegisterInvariant) {
			t.Errorf("%s via CheckLedgerWith: %v", name, err)
		}
	}
}

func TestPositionsAsOf_ReconstructsTheRegisterAtEachDate(t *testing.T) {
	ledger := []ShareTransaction{
		tx("1", ShareTxnIssue, 100, "", "a", "2026-01-01", 1),
		tx("2", ShareTxnTransfer, 40, "a", "b", "2026-02-01", 2),
		tx("3", ShareTxnCancel, 10, "b", "", "2026-03-01", 3),
	}
	cases := map[string]struct {
		issued int64
		a, b   int64
	}{
		"2025-12-31": {0, 0, 0}, "2026-01-01": {100, 100, 0}, "2026-01-31": {100, 100, 0},
		"2026-02-01": {100, 60, 40}, "2026-03-01": {90, 60, 30}, "2027-01-01": {90, 60, 30},
	}
	for asOf, want := range cases {
		issued, pos, err := PositionsAsOf(ledger, asOf, 100)
		if err != nil || issued != want.issued || pos["a"] != want.a || pos["b"] != want.b {
			t.Errorf("%s: issued %d positions %v err %v", asOf, issued, pos, err)
		}
		var sum int64
		for _, q := range pos {
			sum += q
		}
		if sum != issued {
			t.Errorf("%s: positions %d do not add up to issued capital %d", asOf, sum, issued)
		}
	}
	// A reversal removes the original from every date it covered, and is refused if later transactions depended on it.
	if err := CheckLedgerWith(ledger, nil, "1", 100); !errors.Is(err, ErrShareRegisterInvariant) {
		t.Fatalf("reversing the issue everything else depends on: %v", err)
	}
}
