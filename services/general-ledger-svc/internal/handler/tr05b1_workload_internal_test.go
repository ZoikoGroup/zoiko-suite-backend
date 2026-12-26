package handler

import (
	"encoding/json"
	"testing"

	"zoiko.io/general-ledger-svc/internal/domain"
	"zoiko.io/general-ledger-svc/internal/workload"
)

// Tracker TR-05b1 (SPEC_DEVIATIONS B36): the workload rules checked directly, beside the HTTP tests, where an earlier
// check in the request path (corrects_line_id without a correction, a correction's replay rule) would otherwise hide
// them.

func tr05b1Lines(credit, debit string) []domain.PostingEventLineInput {
	src, tgt := "TREASURY_TRANSFER_SOURCE", "TREASURY_TRANSFER_TARGET"
	return []domain.PostingEventLineInput{
		{MappingKey: &src, CreditAmount: domain.MustAmount(credit)},
		{MappingKey: &tgt, DebitAmount: domain.MustAmount(debit)},
	}
}

func TestTR05b1_TheTransferShape(t *testing.T) {
	shape := workloadEvents["treasury-svc"]
	if got, ok := shape.amount(tr05b1Lines("10.10", "10.1")); !ok || got.Rat().Cmp(domain.MustAmount("10.1").Rat()) != 0 {
		t.Fatalf("the transfer's lines: %v %v", got, ok)
	}
	corrects := tr05b1Lines("10", "10")
	id := "line-1"
	corrects[1].CorrectsLineID = &id
	third := append(tr05b1Lines("10", "10"), tr05b1Lines("1", "1")[0])
	for name, lines := range map[string][]domain.PostingEventLineInput{
		"a line correcting another": corrects,
		"a third line":              third,
		"zero on both sides":        tr05b1Lines("0", "0"),
		"no lines":                  nil,
	} {
		if _, ok := shape.amount(lines); ok {
			t.Fatalf("%s was accepted", name)
		}
	}
}

func TestTR05b1_OnlyTheSameTransferIsReplayed(t *testing.T) {
	caller := workload.Caller{Workload: "treasury-svc"}
	req := domain.PostAccountingEventRequest{LegalEntityID: "e1", TransactionCurrency: "USD", Lines: tr05b1Lines("5", "5")}
	exec := func(prior domain.PostAccountingEventRequest) *domain.PostingExecution {
		b, _ := json.Marshal(prior)
		return &domain.PostingExecution{LegalEntityID: "e1", Kind: domain.PostingExecutionKindEvent, RequestPayload: b}
	}
	if !workloadMayReplay(caller, exec(req), req) {
		t.Fatal("the same transfer is the answer")
	}
	correction := req
	correction.Correction = &domain.PostingCorrection{CorrectsJournalID: "j-0", CorrectionReason: "r", EvidenceRef: "e"}
	if workloadMayReplay(caller, exec(correction), req) {
		t.Fatal("a correction with the transfer's lines was replayed")
	}
	if workloadMayReplay(workload.Caller{Workload: "other-svc"}, exec(req), req) {
		t.Fatal("a workload with no transfer shape was replayed")
	}
}

func TestTR05b1_OnlyAConfiguredWorkloadHasReturnSources(t *testing.T) {
	if !workloadReturnSource(workload.Caller{Workload: "treasury-svc"}, "treasury-return:r-1") {
		t.Fatal("treasury's return source")
	}
	if workloadReturnSource(workload.Caller{Workload: "treasury-svc"}, settledTransferID) {
		t.Fatal("a transfer id is not a return source")
	}
	if workloadReturnSource(workload.Caller{Workload: "other-svc"}, "treasury-return:r-1") ||
		workloadReturnSource(workload.Caller{Workload: "other-svc"}, settledTransferID) {
		t.Fatal("a workload with no correction namespace has no return sources")
	}
}

const settledTransferID = "6f1c2d3e-4b5a-4c7d-8e9f-0a1b2c3d4e5f"
