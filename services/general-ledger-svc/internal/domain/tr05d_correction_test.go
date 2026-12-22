package domain

import (
	"errors"
	"testing"
)

// PlanCorrection and Residuals (tracker TR-05d1; CTO directive ZS-FIN-CTO-003 Q8/Q9).

func tr05dOrig() (*JournalHeader, []JournalLine) {
	h := &JournalHeader{JournalID: "J1", LegalEntityID: "LE1", CurrencyCode: "GBP", Status: JournalStatusFinalized, PostingDate: NewDate(2026, 3, 10)}
	return h, []JournalLine{
		{JournalLineID: "REC", AccountCode: "1100", DebitAmount: MustAmount("1000"), Dimensions: map[string]string{"cost_center": "CC-1"}, TaxCode: strPtr("T1")},
		{JournalLineID: "CSH", AccountCode: "1000", CreditAmount: MustAmount("1000")},
	}
}

func strPtr(s string) *string { return &s }

func adj() *PostingCorrection { return &PostingCorrection{CorrectionType: CorrectionTypeAdjustment} }
func exact() *PostingCorrection {
	return &PostingCorrection{CorrectionType: CorrectionTypeExactReversal}
}

func plan(orig *JournalHeader, lines []JournalLine, corrected map[string]Amount, c *PostingCorrection, req ...CorrectionLine) ([]JournalLine, []CorrectionAllocation, error) {
	return PlanCorrection(orig, lines, corrected, "LE1", "GBP", NewDate(2026, 3, 15), c, req)
}

func TestPlanCorrection_PartialReturnWithFee(t *testing.T) {
	h, ls := tr05dOrig()
	out, allocs, err := plan(h, ls, nil, adj(),
		CorrectionLine{CorrectsLineID: "CSH", DebitAmount: MustAmount("390")},
		CorrectionLine{CorrectsLineID: "CSH", AccountCode: "6800", DebitAmount: MustAmount("10")},
		CorrectionLine{CorrectsLineID: "REC", CreditAmount: MustAmount("400")})
	if err != nil {
		t.Fatal(err)
	}
	if out[0].AccountCode != "1000" || out[1].AccountCode != "6800" || out[2].AccountCode != "1100" {
		t.Fatalf("accounts: %+v", out)
	}
	// Reversed to its own account the line keeps the original's facts; moved to another account it keeps only the
	// analysis dimensions, never the original account's tax code.
	if out[2].TaxCode == nil || *out[2].TaxCode != "T1" || out[2].Dimensions["cost_center"] != "CC-1" {
		t.Fatalf("own-account line lost its facts: %+v", out[2])
	}
	if out[1].TaxCode != nil {
		t.Fatalf("a remapped line must not carry the original's tax code: %+v", out[1])
	}
	// The receivable line (tax code T1) reversed to another account keeps its dimensions, never its tax code.
	moved, _, err := plan(h, ls, nil, adj(), CorrectionLine{CorrectsLineID: "CSH", DebitAmount: MustAmount("5")},
		CorrectionLine{CorrectsLineID: "REC", AccountCode: "1190", CreditAmount: MustAmount("5")})
	if err != nil || moved[1].AccountCode != "1190" || moved[1].TaxCode != nil || moved[1].Dimensions["cost_center"] != "CC-1" {
		t.Fatalf("remapped receivable line: %v %+v", err, moved)
	}
	if len(allocs) != 3 || allocs[1].OriginalLineID != "CSH" || allocs[1].Amount.String() != "10" || allocs[1].CorrectionLineIndex != 1 || allocs[2].CurrencyCode != "GBP" {
		t.Fatalf("allocations: %+v", allocs)
	}
}

func TestPlanCorrection_Refusals(t *testing.T) {
	h, ls := tr05dOrig()
	both := func(a string) []CorrectionLine {
		return []CorrectionLine{{CorrectsLineID: "CSH", DebitAmount: MustAmount(a)}, {CorrectsLineID: "REC", CreditAmount: MustAmount(a)}}
	}
	pending := *h
	pending.Status = JournalStatusPending
	reversed := *h
	reversed.Status = JournalStatusReversed
	for _, c := range []struct {
		name      string
		orig      *JournalHeader
		corrected map[string]Amount
		c         *PostingCorrection
		entity    string
		ccy       string
		date      Date
		req       []CorrectionLine
		want      error
	}{
		{"no original", nil, nil, adj(), "LE1", "GBP", NewDate(2026, 3, 15), both("1"), ErrCorrectionOriginalNotFound},
		{"pending original", &pending, nil, adj(), "LE1", "GBP", NewDate(2026, 3, 15), both("1"), ErrCorrectionOriginalNotPosted},
		{"reversed original", &reversed, nil, adj(), "LE1", "GBP", NewDate(2026, 3, 15), both("1"), ErrCorrectionOriginalNotPosted},
		{"other entity", h, nil, adj(), "LE2", "GBP", NewDate(2026, 3, 15), both("1"), ErrCorrectionScopeMismatch},
		{"other currency", h, nil, adj(), "LE1", "USD", NewDate(2026, 3, 15), both("1"), ErrCorrectionScopeMismatch},
		{"dated before", h, nil, adj(), "LE1", "GBP", NewDate(2026, 3, 9), both("1"), ErrCorrectionDateBeforeOrig},
		{"same day is fine but same side is not", h, nil, adj(), "LE1", "GBP", NewDate(2026, 3, 10),
			[]CorrectionLine{{CorrectsLineID: "CSH", CreditAmount: MustAmount("1")}, {CorrectsLineID: "REC", DebitAmount: MustAmount("1")}}, ErrCorrectionLineSide},
		{"a debit line reversed by a debit", h, nil, adj(), "LE1", "GBP", NewDate(2026, 3, 15),
			[]CorrectionLine{{CorrectsLineID: "CSH", DebitAmount: MustAmount("1")}, {CorrectsLineID: "REC", DebitAmount: MustAmount("1")}}, ErrCorrectionLineSide},
		{"a credit line reversed by a credit", h, nil, adj(), "LE1", "GBP", NewDate(2026, 3, 15),
			[]CorrectionLine{{CorrectsLineID: "REC", CreditAmount: MustAmount("1")}, {CorrectsLineID: "CSH", CreditAmount: MustAmount("1")}}, ErrCorrectionLineSide},
		{"both sides on a line", h, nil, adj(), "LE1", "GBP", NewDate(2026, 3, 15),
			[]CorrectionLine{{CorrectsLineID: "CSH", DebitAmount: MustAmount("1"), CreditAmount: MustAmount("1")}}, ErrCorrectionLineSide},
		{"neither side", h, nil, adj(), "LE1", "GBP", NewDate(2026, 3, 15), []CorrectionLine{{CorrectsLineID: "CSH"}}, ErrCorrectionLineSide},
		{"negative", h, nil, adj(), "LE1", "GBP", NewDate(2026, 3, 15),
			[]CorrectionLine{{CorrectsLineID: "CSH", DebitAmount: Amount("-1")}, {CorrectsLineID: "REC", CreditAmount: Amount("-1")}}, ErrCorrectionLineSide},
		{"unknown line", h, nil, adj(), "LE1", "GBP", NewDate(2026, 3, 15),
			[]CorrectionLine{{CorrectsLineID: "X", DebitAmount: MustAmount("1")}, {CorrectsLineID: "REC", CreditAmount: MustAmount("1")}}, ErrCorrectionLineUnknown},
		{"over the line", h, nil, adj(), "LE1", "GBP", NewDate(2026, 3, 15), both("1000.01"), ErrCorrectionExceedsResidual},
		{"over what remains", h, map[string]Amount{"CSH": MustAmount("600"), "REC": MustAmount("600")}, adj(), "LE1", "GBP", NewDate(2026, 3, 15), both("400.01"), ErrCorrectionExceedsResidual},
		{"over across two lines of one request", h, map[string]Amount{"CSH": MustAmount("600")}, adj(), "LE1", "GBP", NewDate(2026, 3, 15),
			[]CorrectionLine{{CorrectsLineID: "CSH", DebitAmount: MustAmount("300")}, {CorrectsLineID: "CSH", DebitAmount: MustAmount("100.01")}, {CorrectsLineID: "REC", CreditAmount: MustAmount("400.01")}}, ErrCorrectionExceedsResidual},
		{"nothing reversed", h, nil, adj(), "LE1", "GBP", NewDate(2026, 3, 15),
			[]CorrectionLine{{AccountCode: "1000", DebitAmount: MustAmount("1")}, {AccountCode: "1100", CreditAmount: MustAmount("1")}}, ErrCorrectionNothingReversed},
		{"unallocated line in an exact reversal", h, nil, exact(), "LE1", "GBP", NewDate(2026, 3, 15),
			[]CorrectionLine{{CorrectsLineID: "CSH", DebitAmount: MustAmount("1000")}, {AccountCode: "9999", DebitAmount: MustAmount("1")}, {CorrectsLineID: "REC", CreditAmount: MustAmount("1001")}}, ErrCorrectionUnallocatedLine},
		{"unallocated line with no account", h, nil, adj(), "LE1", "GBP", NewDate(2026, 3, 15),
			[]CorrectionLine{{CorrectsLineID: "CSH", DebitAmount: MustAmount("1")}, {CreditAmount: MustAmount("1")}}, ErrCorrectionUnallocatedLine},
		{"unbalanced", h, nil, adj(), "LE1", "GBP", NewDate(2026, 3, 15),
			[]CorrectionLine{{CorrectsLineID: "CSH", DebitAmount: MustAmount("2")}, {CorrectsLineID: "REC", CreditAmount: MustAmount("1")}}, ErrCorrectionUnbalanced},
		{"full reversal as adjustment", h, nil, adj(), "LE1", "GBP", NewDate(2026, 3, 15), both("1000"), ErrCorrectionIsExact},
		{"partial as exact", h, nil, exact(), "LE1", "GBP", NewDate(2026, 3, 15), both("999.99"), ErrCorrectionNotExact},
		{"exact after a prior correction", h, map[string]Amount{"CSH": MustAmount("1"), "REC": MustAmount("1")}, exact(), "LE1", "GBP", NewDate(2026, 3, 15), both("999"), ErrCorrectionNotExact},
		{"exact to another account", h, nil, exact(), "LE1", "GBP", NewDate(2026, 3, 15),
			[]CorrectionLine{{CorrectsLineID: "CSH", AccountCode: "6800", DebitAmount: MustAmount("1000")}, {CorrectsLineID: "REC", CreditAmount: MustAmount("1000")}}, ErrCorrectionNotExact},
		{"exact with an extra line", h, nil, exact(), "LE1", "GBP", NewDate(2026, 3, 15),
			[]CorrectionLine{{CorrectsLineID: "CSH", DebitAmount: MustAmount("1000")}, {CorrectsLineID: "REC", CreditAmount: MustAmount("1000")}, {AccountCode: "6800", DebitAmount: MustAmount("1")}, {AccountCode: "6801", CreditAmount: MustAmount("1")}}, ErrCorrectionUnallocatedLine},
	} {
		_, _, err := PlanCorrection(c.orig, ls, c.corrected, c.entity, c.ccy, c.date, c.c, c.req)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: want %v, got %v", c.name, c.want, err)
		}
	}
}

func TestPlanCorrection_ExactAndAdjustmentAccepted(t *testing.T) {
	h, ls := tr05dOrig()
	if _, _, err := plan(h, ls, nil, exact(), CorrectionLine{CorrectsLineID: "CSH", DebitAmount: MustAmount("1000")}, CorrectionLine{CorrectsLineID: "REC", CreditAmount: MustAmount("1000")}); err != nil {
		t.Fatalf("exact: %v", err)
	}
	// A full reversal after a prior partial correction (of what remains) is an ADJUSTMENT, not exact.
	done := map[string]Amount{"CSH": MustAmount("400"), "REC": MustAmount("400")}
	if _, _, err := plan(h, ls, done, adj(), CorrectionLine{CorrectsLineID: "CSH", DebitAmount: MustAmount("600")}, CorrectionLine{CorrectsLineID: "REC", CreditAmount: MustAmount("600")}); err != nil {
		t.Fatalf("the rest: %v", err)
	}
	// A zero prior correction is no prior correction.
	if _, _, err := plan(h, ls, map[string]Amount{"CSH": ""}, exact(), CorrectionLine{CorrectsLineID: "CSH", DebitAmount: MustAmount("1000")}, CorrectionLine{CorrectsLineID: "REC", CreditAmount: MustAmount("1000")}); err != nil {
		t.Fatalf("exact with zero prior: %v", err)
	}
	// An ADJUSTMENT may carry lines that reverse nothing, as long as it reverses something and balances.
	if _, allocs, err := plan(h, ls, nil, adj(), CorrectionLine{CorrectsLineID: "CSH", DebitAmount: MustAmount("10")}, CorrectionLine{AccountCode: "6800", CreditAmount: MustAmount("10")}); err != nil || len(allocs) != 1 {
		t.Fatalf("adjustment with an unallocated line: %v %+v", err, allocs)
	}
	// The original with no posting date accepts any correction date.
	h.PostingDate = Date{}
	if _, _, err := PlanCorrection(h, ls, nil, "LE1", "GBP", NewDate(2020, 1, 1), adj(), []CorrectionLine{{CorrectsLineID: "CSH", DebitAmount: MustAmount("1")}, {CorrectsLineID: "REC", CreditAmount: MustAmount("1")}}); err != nil {
		t.Fatalf("no original date: %v", err)
	}
}

func TestResiduals(t *testing.T) {
	_, ls := tr05dOrig()
	r := Residuals(ls, map[string]Amount{"CSH": MustAmount("400.5")})
	if len(r) != 2 || r[0].Side != "DEBIT" || r[0].Residual.String() != "1000" || !r[0].Corrected.IsZero() ||
		r[1].Side != "CREDIT" || r[1].Corrected.String() != "400.5" || r[1].Residual.String() != "599.5" {
		t.Fatalf("%+v", r)
	}
}

func TestValidCorrectionRequest(t *testing.T) {
	ok := &PostingCorrection{CorrectsJournalID: "J", CorrectionType: CorrectionTypeAdjustment, CorrectionReason: "r", EvidenceRef: "e"}
	if !ValidCorrectionRequest(ok) {
		t.Fatal("valid")
	}
	for _, bad := range []*PostingCorrection{nil,
		{CorrectsJournalID: " ", CorrectionType: CorrectionTypeAdjustment, CorrectionReason: "r", EvidenceRef: "e"},
		{CorrectsJournalID: "J", CorrectionType: "REVERSAL", CorrectionReason: "r", EvidenceRef: "e"},
		{CorrectsJournalID: "J", CorrectionType: CorrectionTypeAdjustment, CorrectionReason: "  ", EvidenceRef: "e"},
		{CorrectsJournalID: "J", CorrectionType: CorrectionTypeAdjustment, CorrectionReason: "r", EvidenceRef: ""},
	} {
		if ValidCorrectionRequest(bad) {
			t.Errorf("accepted %+v", bad)
		}
	}
}
