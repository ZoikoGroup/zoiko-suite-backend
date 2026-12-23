package domain

import (
	"errors"
	"testing"
	"time"
)

func tr05eTransfer() *TreasuryTransfer {
	// 02:00 on the 19th in IST is 20:30 on the 18th in UTC: the settlement's day is the 18th.
	settled := time.Date(2026, 12, 19, 2, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	return &TreasuryTransfer{TransferID: "tr-1", Amount: "100", CurrencyCode: "USD", Status: TransferCompleted, SettledAt: &settled, SettlementPaymentID: "pay-1"}
}

func TestReturnStates(t *testing.T) {
	for _, tc := range []struct {
		status                         string
		counts, evidence, verify, disp bool
	}{
		{ReturnReported, false, true, true, true},
		{ReturnVerified, true, false, false, true},
		{ReturnCorrectionPending, true, false, false, false},
		{ReturnReconciled, true, false, false, false},
		{ReturnDisputed, false, false, false, false},
	} {
		if ReturnCountsAgainstTransfer(tc.status) != tc.counts || CanRecordReturnEvidence(tc.status) != tc.evidence ||
			CanVerifyReturn(tc.status) != tc.verify || CanDisputeReturn(tc.status) != tc.disp {
			t.Errorf("%s: counts %v evidence %v verify %v dispute %v", tc.status, ReturnCountsAgainstTransfer(tc.status),
				CanRecordReturnEvidence(tc.status), CanVerifyReturn(tc.status), CanDisputeReturn(tc.status))
		}
	}
}

func TestSummarizeTransferReturns_OriginalAndNetAreSeparate(t *testing.T) {
	tr := tr05eTransfer()
	got, err := SummarizeTransferReturns(tr, []TransferReturn{
		{Status: ReturnVerified, ReturnedAmount: "30.25"},
		{Status: ReturnCorrectionPending, ReturnedAmount: "10"},
		{Status: ReturnReconciled, ReturnedAmount: "5"},
		{Status: ReturnReported},
		{Status: ReturnReported, ReturnedAmount: "99"}, // evidence recorded, not verified: not deducted
		{Status: ReturnDisputed, ReturnedAmount: "50"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.OriginalStatus != TransferCompleted || got.OriginalAmount != "100" || got.VerifiedReturnedAmount != "45.25" ||
		got.NetEconomicAmount != "54.75" || got.UnverifiedReturns != 2 || len(got.Returns) != 6 || got.SettlementPaymentID != "pay-1" {
		t.Fatalf("%+v", got)
	}
	none, _ := SummarizeTransferReturns(tr, nil)
	if none.Returns == nil || len(none.Returns) != 0 || none.NetEconomicAmount != "100" || none.VerifiedReturnedAmount != "0" {
		t.Fatalf("no returns: %+v", none)
	}
}

func TestValidateReturnEvidence(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	ok := RecordReturnEvidenceParams{ReturnedAmount: "40.50", CurrencyCode: " usd ", ValueDate: "2026-12-18", EvidenceRef: " stmt-7 ", Reason: " closed "}
	got, err := ValidateReturnEvidence(ok, tr05eTransfer(), now)
	if err != nil || got.CurrencyCode != "USD" || got.ReturnedAmount != "40.5" || got.EvidenceRef != "stmt-7" || got.Reason != "closed" {
		t.Fatalf("valid: %+v %v", got, err)
	}
	// Today is allowed; the settlement's UTC day is the earliest.
	ok.ValueDate = "2026-12-21"
	if _, err := ValidateReturnEvidence(ok, tr05eTransfer(), now); err != nil {
		t.Fatalf("today: %v", err)
	}
	for name, tc := range map[string]struct {
		edit func(p *RecordReturnEvidenceParams)
		want error
	}{
		"before the settlement day": {func(p *RecordReturnEvidenceParams) { p.ValueDate = "2026-12-17" }, ErrInvalidReturnEvidence},
		"tomorrow":                  {func(p *RecordReturnEvidenceParams) { p.ValueDate = "2026-12-22" }, ErrInvalidReturnEvidence},
		"bad date":                  {func(p *RecordReturnEvidenceParams) { p.ValueDate = "2026-02-30" }, ErrInvalidReturnEvidence},
		"another currency":          {func(p *RecordReturnEvidenceParams) { p.CurrencyCode = "EUR" }, ErrReturnCurrencyMismatch},
		"zero":                      {func(p *RecordReturnEvidenceParams) { p.ReturnedAmount = "0" }, ErrInvalidReturnEvidence},
		"negative":                  {func(p *RecordReturnEvidenceParams) { p.ReturnedAmount = "-1" }, ErrInvalidReturnEvidence},
		"not a number":              {func(p *RecordReturnEvidenceParams) { p.ReturnedAmount = "1/3" }, ErrInvalidReturnEvidence},
		"no reference":              {func(p *RecordReturnEvidenceParams) { p.EvidenceRef = " " }, ErrInvalidReturnEvidence},
		"no reason":                 {func(p *RecordReturnEvidenceParams) { p.Reason = "" }, ErrInvalidReturnEvidence},
		"long reference":            {func(p *RecordReturnEvidenceParams) { p.EvidenceRef = repeatX(256) }, ErrInvalidReturnEvidence},
		"long reason":               {func(p *RecordReturnEvidenceParams) { p.Reason = repeatX(1001) }, ErrInvalidReturnEvidence},
	} {
		p := ok
		tc.edit(&p)
		if _, err := ValidateReturnEvidence(p, tr05eTransfer(), now); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}

func repeatX(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = 'x'
	}
	return string(b)
}
