package domain

import (
	"strings"
	"testing"
)

func TestCalculationHashIsOrderIndependentAndCoversEverySlip(t *testing.T) {
	a := []SlipDigestInput{{EmployeeID: "e2", Gross: 100, Net: 80, Tax: 20, Currency: "GBP"}, {EmployeeID: "e1", Gross: 50, Net: 50, Currency: "GBP"}}
	b := []SlipDigestInput{a[1], a[0]}
	h1 := CalculationHash("run", 1, "GBP", 150, 130, 20, 0, 2, a)
	if h1 != CalculationHash("run", 1, "GBP", 150, 130, 20, 0, 2, b) {
		t.Fatal("slip order must not change the hash")
	}
	if len(h1) != 64 || strings.Trim(h1, "0123456789abcdef") != "" {
		t.Fatalf("hash must be 64 lowercase hex: %q", h1)
	}
	changed := []SlipDigestInput{a[0], {EmployeeID: "e1", Gross: 50, Net: 49.99, Tax: 0.01, Currency: "GBP"}}
	for name, h := range map[string]string{
		"a slip changed":   CalculationHash("run", 1, "GBP", 150, 130, 20, 0, 2, changed),
		"a new version":    CalculationHash("run", 2, "GBP", 150, 130, 20, 0, 2, a),
		"another currency": CalculationHash("run", 1, "EUR", 150, 130, 20, 0, 2, a),
		"another run":      CalculationHash("run-2", 1, "GBP", 150, 130, 20, 0, 2, a),
	} {
		if h == h1 {
			t.Errorf("%s must change the hash", name)
		}
	}
}

func TestSummarizeCountsDistinctSignersOnTheCurrentSnapshotOnly(t *testing.T) {
	a := &RunApprovals{CalculationVersion: 2, CalculationHash: "h2", Required: 2, Receipts: []RunApprovalReceipt{
		{CalculationVersion: 1, CalculationHash: "h1", Decision: ApprovalDecisionApprove, ApproverID: "x"},
		{CalculationVersion: 1, CalculationHash: "h1", Decision: ApprovalDecisionReject, ApproverID: "y"},
		{CalculationVersion: 2, CalculationHash: "h2", Decision: ApprovalDecisionApprove, ApproverID: "c"},
	}}
	a.Summarize()
	if a.Collected != 1 || a.Rejected || a.Complete {
		t.Fatalf("old snapshot receipts must count for nothing: %+v", a)
	}
	a.Receipts = append(a.Receipts, RunApprovalReceipt{CalculationVersion: 2, CalculationHash: "h2", Decision: ApprovalDecisionApprove, ApproverID: "d"})
	a.Summarize()
	if a.Collected != 2 || !a.Complete {
		t.Fatalf("two distinct signers complete it: %+v", a)
	}
	a.Receipts = append(a.Receipts, RunApprovalReceipt{CalculationVersion: 2, CalculationHash: "h2", Decision: ApprovalDecisionReject, ApproverID: "e"})
	a.Summarize()
	if !a.Rejected || a.Complete {
		t.Fatalf("a rejection on the current snapshot blocks it: %+v", a)
	}
}

func TestRunApprovalRequestValidation(t *testing.T) {
	ok := RunApprovalRequest{Decision: "approve", ExpectedCalculationHash: strings.Repeat("a", 64), Reason: " checked "}
	if err := ok.Validate(); err != nil || ok.Decision != ApprovalDecisionApprove || ok.Reason != "checked" {
		t.Fatalf("valid request refused or not normalized: %v %+v", err, ok)
	}
	for name, r := range map[string]RunApprovalRequest{
		"no decision":    {ExpectedCalculationHash: strings.Repeat("a", 64), Reason: "x"},
		"bad decision":   {Decision: "MAYBE", ExpectedCalculationHash: strings.Repeat("a", 64), Reason: "x"},
		"short hash":     {Decision: "APPROVE", ExpectedCalculationHash: "abc", Reason: "x"},
		"uppercase hash": {Decision: "APPROVE", ExpectedCalculationHash: strings.Repeat("A", 64), Reason: "x"},
		"no reason":      {Decision: "APPROVE", ExpectedCalculationHash: strings.Repeat("a", 64), Reason: "  "},
	} {
		if err := r.Validate(); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}
