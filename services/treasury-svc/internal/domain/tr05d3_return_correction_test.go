package domain

// Tracker TR-05d3 (ZS-FIN-CTO-003 Q8-Q11): the breakdown rules, what blocks a correction, the correction planned from
// the original journal, and how a failed step is classified.

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestTR05d3_BreakdownIsGrossEqualsNetPlusFee(t *testing.T) {
	ok := func(net, fee, bearer string) ReturnBreakdown {
		return ReturnBreakdown{NetCreditedAmount: Decimal(net), FeeWithheldAmount: Decimal(fee), FeeBearer: bearer, EvidenceRef: " advice-9 "}
	}
	b, err := ValidateReturnBreakdown(ok("390.00", "10.0", " payer "), "400")
	if err != nil || b.NetCreditedAmount != "390" || b.FeeWithheldAmount != "10" || b.FeeBearer != FeeBearerPayer || b.EvidenceRef != "advice-9" {
		t.Fatalf("directive example: %+v %v", b, err)
	}
	if b, err := ValidateReturnBreakdown(ok("400", "0", ""), "400"); err != nil || b.FeeWithheldAmount != "0" || b.FeeBearer != "" {
		t.Fatalf("zero fee stated: %+v %v", b, err)
	}
	if _, err := ValidateReturnBreakdown(ok("0.0001", "399.9999", "RECEIVER"), "400"); err != nil {
		t.Fatalf("smallest net, receiver bearer: %v", err)
	}
	for name, tc := range map[string]struct {
		b     ReturnBreakdown
		gross Decimal
		want  error
	}{
		"net + fee short of gross":       {ok("390", "9.99", "PAYER"), "400", ErrReturnBreakdownMismatch},
		"net + fee over gross":           {ok("390", "10.01", "PAYER"), "400", ErrReturnBreakdownMismatch},
		"only the net known (Q9)":        {ok("390", "", ""), "400", ErrInvalidReturnBreakdown},
		"net is the whole gross, fee 10": {ok("400", "10", "PAYER"), "400", ErrReturnBreakdownMismatch},
		"nothing credited":               {ok("0", "400", "PAYER"), "400", ErrInvalidReturnBreakdown},
		"negative net":                   {ok("-1", "401", "PAYER"), "400", ErrInvalidReturnBreakdown},
		"negative fee":                   {ok("401", "-1", "PAYER"), "400", ErrInvalidReturnBreakdown},
		"a fee without a bearer":         {ok("390", "10", ""), "400", ErrInvalidReturnBreakdown},
		"an unknown bearer":              {ok("390", "10", "BANK"), "400", ErrInvalidReturnBreakdown},
		"a zero fee with a bearer":       {ok("400", "0", "PAYER"), "400", ErrInvalidReturnBreakdown},
		"no reference":                   {ReturnBreakdown{NetCreditedAmount: "400", FeeWithheldAmount: "0", EvidenceRef: "  "}, "400", ErrInvalidReturnBreakdown},
		"a reference too long":           {ReturnBreakdown{NetCreditedAmount: "400", FeeWithheldAmount: "0", EvidenceRef: strings.Repeat("r", 256)}, "400", ErrInvalidReturnBreakdown},
		"more than four decimals":        {ok("399.00001", "0.99999", "PAYER"), "400", ErrInvalidReturnBreakdown},
		"no gross recorded":              {ok("400", "0", ""), "", ErrInvalidReturnBreakdown},
	} {
		if _, err := ValidateReturnBreakdown(tc.b, tc.gross); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	if _, err := ValidateReturnBreakdown(ReturnBreakdown{NetCreditedAmount: "400", FeeWithheldAmount: "0", EvidenceRef: strings.Repeat("r", 255)}, "400"); err != nil {
		t.Fatalf("255-character reference: %v", err)
	}
}

func verifiedReturn(gross, net, fee, bearer string) *TransferReturn {
	v := "checker-2"
	return &TransferReturn{ReturnID: "ret-1", TransferID: "tr-1", TenantID: "t1", LegalEntityID: "ent-a", Status: ReturnVerified,
		ReturnedAmount: Decimal(gross), CurrencyCode: "USD", ValueDate: "2026-12-20", EvidenceRef: "stmt-7", Reason: "account closed",
		NetCreditedAmount: Decimal(net), FeeWithheldAmount: Decimal(fee), FeeBearer: bearer, BreakdownEvidenceRef: "stmt-7",
		BreakdownVersion: 1, BreakdownRecordedBy: "ops-1", BreakdownVerifiedBy: &v}
}

func crossEntityTransfer() *TreasuryTransfer {
	return &TreasuryTransfer{TransferID: "tr-1", TenantID: "t1", Amount: "1000", CurrencyCode: "USD", IsCrossEntity: true,
		SourceJournalID: "j-orig", IntercompanyEntryID: "ic-1"}
}

func TestTR05d3_WhatBlocksACorrection(t *testing.T) {
	tr := crossEntityTransfer()
	if reason, _ := ReturnCorrectionBlocker(tr, verifiedReturn("400", "390", "10", FeeBearerPayer)); reason != "" {
		t.Fatalf("payer-borne fee: %s", reason)
	}
	if reason, _ := ReturnCorrectionBlocker(tr, verifiedReturn("400", "400", "0", "")); reason != "" {
		t.Fatalf("no fee: %s", reason)
	}
	noBreakdown := verifiedReturn("400", "", "", "")
	noBreakdown.BreakdownVerifiedBy = nil
	unverified := verifiedReturn("400", "390", "10", FeeBearerPayer)
	unverified.BreakdownVerifiedBy = nil
	sameEntity := *tr
	sameEntity.IsCrossEntity, sameEntity.SourceJournalID, sameEntity.IntercompanyEntryID = false, "", ""
	noJournal, noPair := *tr, *tr
	noJournal.SourceJournalID, noPair.IntercompanyEntryID = "", ""
	for name, tc := range map[string]struct {
		t    *TreasuryTransfer
		r    *TransferReturn
		want string
	}{
		"no breakdown":                     {tr, noBreakdown, PendingBreakdownMissing},
		"breakdown not verified":           {tr, unverified, PendingBreakdownMissing},
		"receiver-borne fee":               {tr, verifiedReturn("400", "390", "10", FeeBearerReceiver), PendingFeeBearerUnsupported},
		"same entity with a fee":           {&sameEntity, verifiedReturn("400", "390", "10", FeeBearerPayer), PendingFeeWithoutJournal},
		"same entity, no fee":              {&sameEntity, verifiedReturn("400", "400", "0", ""), ""},
		"cross entity without its journal": {&noJournal, verifiedReturn("400", "400", "0", ""), PendingNoOriginalJournal},
		"cross entity without its pair":    {&noPair, verifiedReturn("400", "400", "0", ""), PendingNoOriginalJournal},
	} {
		if reason, detail := ReturnCorrectionBlocker(tc.t, tc.r); reason != tc.want || (reason != "" && detail == "") {
			t.Errorf("%s: %q %q, want %q", name, reason, detail, tc.want)
		}
	}
}

func origJournal() *LedgerJournal {
	return &LedgerJournal{JournalID: "j-orig", TenantID: "t1", LegalEntityID: "ent-a", Status: "FINALIZED", CurrencyCode: "USD",
		Lines: []LedgerJournalLine{
			{JournalLineID: "l-recv", DebitAmount: "1000.0000", CreditAmount: "0"},
			{JournalLineID: "l-cash", DebitAmount: "0", CreditAmount: "1000"},
		}}
}

var period = PostingPeriod{Key: "2026-12", Date: "2026-12-20", PostingAllowed: true}

func TestTR05d3_TheDirectiveExampleIsPlannedFromTheOriginalLines(t *testing.T) {
	p, err := PlanReturnCorrection(crossEntityTransfer(), verifiedReturn("400", "390", "10", FeeBearerPayer), origJournal(), period)
	if err != nil {
		t.Fatal(err)
	}
	got := fmt.Sprint(p.Lines)
	want := fmt.Sprint([]ReturnCorrectionLine{
		{CorrectsLineID: "l-cash", DebitAmount: "390"},
		{CorrectsLineID: "l-cash", MappingKey: ReturnFeeMappingKey, DebitAmount: "10"},
		{CorrectsLineID: "l-recv", CreditAmount: "400"},
	})
	if got != want {
		t.Fatalf("lines %s, want %s", got, want)
	}
	if p.CorrectionType != CorrectionTypeAdjustment || p.SourceEventID != "treasury-return:ret-1" || p.CorrectsJournalID != "j-orig" ||
		p.LegalEntityID != "ent-a" || p.CurrencyCode != "USD" || p.Period != period || p.EvidenceRef != "stmt-7" ||
		!strings.Contains(p.Reason, "account closed") || !strings.Contains(p.Reason, "ret-1") {
		t.Fatalf("posting %+v", p)
	}
	// No fee line without a fee; a partial return is still an adjustment.
	p, _ = PlanReturnCorrection(crossEntityTransfer(), verifiedReturn("400", "400", "0", ""), origJournal(), period)
	if len(p.Lines) != 2 || p.CorrectionType != CorrectionTypeAdjustment {
		t.Fatalf("partial, no fee: %+v", p)
	}
	// The whole amount back with no fee reverses every line in full: EXACT_REVERSAL (Q8).
	p, _ = PlanReturnCorrection(crossEntityTransfer(), verifiedReturn("1000", "1000", "0", ""), origJournal(), period)
	if len(p.Lines) != 2 || p.CorrectionType != CorrectionTypeExactReversal {
		t.Fatalf("full return: %+v", p)
	}
	// The whole amount with a fee moves part of it to another account: ADJUSTMENT.
	p, _ = PlanReturnCorrection(crossEntityTransfer(), verifiedReturn("1000", "990", "10", FeeBearerPayer), origJournal(), period)
	if len(p.Lines) != 3 || p.CorrectionType != CorrectionTypeAdjustment {
		t.Fatalf("full return with a fee: %+v", p)
	}
}

func TestTR05d3_AnOriginalThatIsNotTheTransfersPairIsRefused(t *testing.T) {
	r := verifiedReturn("400", "390", "10", FeeBearerPayer)
	for name, change := range map[string]func(j *LedgerJournal){
		"another journal":  func(j *LedgerJournal) { j.JournalID = "j-other" },
		"another tenant":   func(j *LedgerJournal) { j.TenantID = "t2" },
		"another entity":   func(j *LedgerJournal) { j.LegalEntityID = "ent-b" },
		"not posted":       func(j *LedgerJournal) { j.Status = "DRAFT" },
		"another currency": func(j *LedgerJournal) { j.CurrencyCode = "EUR" },
		"a third line": func(j *LedgerJournal) {
			j.Lines = append(j.Lines, LedgerJournalLine{JournalLineID: "l-3", DebitAmount: "0", CreditAmount: "0"})
		},
		"one line": func(j *LedgerJournal) { j.Lines = j.Lines[:1] },
		"two cash lines": func(j *LedgerJournal) {
			j.Lines[0] = LedgerJournalLine{JournalLineID: "l-x", CreditAmount: "1000", DebitAmount: "0"}
		},
		"another amount":             func(j *LedgerJournal) { j.Lines[1].CreditAmount = "999" },
		"a line on both sides":       func(j *LedgerJournal) { j.Lines[1].DebitAmount = "1" },
		"a line without an id":       func(j *LedgerJournal) { j.Lines[1].JournalLineID = "" },
		"an unreadable amount":       func(j *LedgerJournal) { j.Lines[1].CreditAmount = "x" },
		"the debit line unreadable":  func(j *LedgerJournal) { j.Lines[0].DebitAmount = "x" },
		"no receivable debit at all": func(j *LedgerJournal) { j.Lines[0].DebitAmount = "" },
	} {
		j := origJournal()
		change(j)
		if _, err := PlanReturnCorrection(crossEntityTransfer(), r, j, period); !errors.Is(err, ErrOriginalJournalUnrecognised) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := PlanReturnCorrection(crossEntityTransfer(), r, nil, period); !errors.Is(err, ErrOriginalJournalUnrecognised) {
		t.Errorf("no journal: %v", err)
	}
	// Lines in either order are recognised.
	j := origJournal()
	j.Lines[0], j.Lines[1] = j.Lines[1], j.Lines[0]
	if _, err := PlanReturnCorrection(crossEntityTransfer(), r, j, period); err != nil {
		t.Fatalf("lines reordered: %v", err)
	}
}

func TestTR05d3_EvidenceRefNamesBothDocuments(t *testing.T) {
	r := verifiedReturn("400", "390", "10", FeeBearerPayer)
	if got := ReturnCorrectionEvidenceRef(r); got != "stmt-7" {
		t.Fatalf("same document: %q", got)
	}
	r.BreakdownEvidenceRef = "advice-9"
	if got := ReturnCorrectionEvidenceRef(r); got != "stmt-7|advice-9" {
		t.Fatalf("two documents: %q", got)
	}
	r.BreakdownEvidenceRef = ""
	if got := ReturnCorrectionEvidenceRef(r); got != "stmt-7" {
		t.Fatalf("no breakdown: %q", got)
	}
	// The intercompany correction takes evidence of at most 512 characters; both references at their limit fit.
	r.EvidenceRef, r.BreakdownEvidenceRef = strings.Repeat("a", 255), strings.Repeat("b", 255)
	if n := len(ReturnCorrectionEvidenceRef(r)); n > 512 {
		t.Fatalf("evidence of %d characters", n)
	}
}

func TestTR05d3_AFailedStepNamesItsCause(t *testing.T) {
	for err, want := range map[error]string{
		fmt.Errorf("%w: x", ErrAccountingPeriodNotOpen):       PendingPeriodClosed,
		ErrAccountingPeriodUnavailable:                        PendingPeriodUnavailable,
		fmt.Errorf("%w: fee", ErrLedgerMappingMissing):        PendingMappingMissing,
		fmt.Errorf("%w: j", ErrOriginalJournalUnrecognised):   PendingOriginalUnrecognised,
		fmt.Errorf("%w: j", ErrLedgerJournalNotFound):         PendingOriginalUnrecognised,
		fmt.Errorf("%w: 422", ErrLedgerRefused):               PendingGLRefused,
		ErrGLServiceUnavailable:                               PendingGLUnavailable,
		fmt.Errorf("%w: 409", ErrIntercompanyRefused):         PendingICRefused,
		ErrIntercompanyServiceUnavailable:                     PendingICUnavailable,
		errors.New("anything else is not taken as a refusal"): PendingGLUnavailable,
	} {
		if got := PendingReasonFor(err); got != want {
			t.Errorf("%v: %s, want %s", err, got, want)
		}
	}
}

func TestTR05d3_WhoMayDoWhat(t *testing.T) {
	for _, s := range []string{ReturnVerified, ReturnCorrectionPending} {
		if !CanCorrectReturn(s) {
			t.Errorf("%s not correctable", s)
		}
	}
	for _, s := range []string{ReturnReported, ReturnReconciled, ReturnDisputed} {
		if CanCorrectReturn(s) {
			t.Errorf("%s correctable", s)
		}
	}
	r := verifiedReturn("400", "390", "10", FeeBearerPayer)
	if CanRecordReturnBreakdown(r) || CanVerifyReturnBreakdown(r) {
		t.Fatal("a verified breakdown changes")
	}
	r.BreakdownVerifiedBy = nil
	if !CanRecordReturnBreakdown(r) || !CanVerifyReturnBreakdown(r) {
		t.Fatal("an unverified breakdown is fixed")
	}
	r.NetCreditedAmount = ""
	if !CanRecordReturnBreakdown(r) || CanVerifyReturnBreakdown(r) {
		t.Fatal("no breakdown: recordable, not verifiable")
	}
	r.Status = ReturnReported
	if CanRecordReturnBreakdown(r) {
		t.Fatal("a reported return records its breakdown with its evidence")
	}
}
