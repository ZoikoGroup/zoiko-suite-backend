package domain

import (
	"strings"
	"testing"
	"time"
)

func TestAttachEvidenceRequest_Validate(t *testing.T) {
	digest := strings.Repeat("ab", 32)
	ok := AttachEvidenceRequest{EvidenceType: "TRANSFER_INSTRUMENT", DocumentRef: " vault://doc/1 ", DigestSHA256: strings.ToUpper(digest)}
	if err := ok.Validate(); err != nil || ok.DigestSHA256 != digest || ok.DocumentRef != "vault://doc/1" {
		t.Fatalf("valid: %v %+v", err, ok)
	}
	bad := []AttachEvidenceRequest{
		{EvidenceType: "NOPE", DocumentRef: "d", DigestSHA256: digest},
		{EvidenceType: "CONSENT", DocumentRef: "", DigestSHA256: digest},
		{EvidenceType: "CONSENT", DocumentRef: "d", DigestSHA256: "abc"},
		{EvidenceType: "CONSENT", DocumentRef: "d", DigestSHA256: strings.Repeat("g", 64)},
		{EvidenceType: "OTHER", DocumentRef: "d", DigestSHA256: digest},
	}
	for i, r := range bad {
		if err := r.Validate(); err == nil {
			t.Errorf("case %d should be refused: %+v", i, r)
		}
	}
	other := AttachEvidenceRequest{EvidenceType: "OTHER", Description: "board minute", DocumentRef: "d", DigestSHA256: digest}
	if err := other.Validate(); err != nil {
		t.Fatalf("OTHER with a description: %v", err)
	}
}

func TestShareFilingRequests_Validate(t *testing.T) {
	s := SubmitShareFilingRequest{SubmittedOn: "2026-02-01"}
	if err := s.Validate(); err != nil || s.Outcome != FilingSubmitted {
		t.Fatalf("default outcome: %v %q", err, s.Outcome)
	}
	for _, r := range []SubmitShareFilingRequest{
		{Outcome: "ACCEPTED", SubmittedOn: "2026-02-01"},
		{SubmittedOn: "01/02/2026"},
		{Outcome: FilingPending, SubmittedOn: "2026-02-01"},
	} {
		if err := r.Validate(); err == nil {
			t.Errorf("submission should be refused: %+v", r)
		}
	}
	for _, r := range []AcknowledgeShareFilingRequest{
		{Outcome: "SUBMITTED", RegistryRef: "R1", DecidedOn: "2026-02-02"},
		{Outcome: FilingAccepted, DecidedOn: "2026-02-02"},
		{Outcome: FilingAccepted, RegistryRef: "R1", DecidedOn: "soon"},
		{Outcome: FilingRejected, RegistryRef: "R1", DecidedOn: "2026-02-02"},
	} {
		if err := r.Validate(); err == nil {
			t.Errorf("acknowledgement should be refused: %+v", r)
		}
	}
	a := validAck()
	a.RegistryRef = " R1 "
	if err := a.Validate(); err != nil || a.RegistryRef != "R1" {
		t.Fatalf("valid rejection: %v", err)
	}
	// A manual acknowledgement without the review and the attestation record is refused, one field at a time.
	for name, mut := range map[string]func(*AcknowledgeShareFilingRequest){
		"review":     func(r *AcknowledgeShareFilingRequest) { r.ReviewID = "" },
		"submission": func(r *AcknowledgeShareFilingRequest) { r.SubmissionID = "" },
		"scope":      func(r *AcknowledgeShareFilingRequest) { r.Scope = "" },
		"authority":  func(r *AcknowledgeShareFilingRequest) { r.AuthorityReference = "" },
		"received":   func(r *AcknowledgeShareFilingRequest) { r.ReceivedAt = "" },
		"future": func(r *AcknowledgeShareFilingRequest) {
			r.ReceivedAt = time.Now().Add(48 * time.Hour).Format(time.RFC3339)
		},
		"hash":     func(r *AcknowledgeShareFilingRequest) { r.DocumentHash = "abc" },
		"artifact": func(r *AcknowledgeShareFilingRequest) { r.SourceArtifactRef = " " },
	} {
		r := validAck()
		mut(&r)
		if err := r.Validate(); err == nil {
			t.Errorf("acknowledgement without %s should be refused", name)
		}
	}
}

func validAck() AcknowledgeShareFilingRequest {
	return AcknowledgeShareFilingRequest{Outcome: FilingRejected, RegistryRef: "R1", DecidedOn: "2026-02-02", Reason: "form incomplete",
		ReviewID: "srv-1", SubmissionID: "sfl-1", Scope: ShareFilingIssue, AuthorityReference: "AUTH-1",
		ReceivedAt: time.Now().Add(-time.Hour).Format(time.RFC3339), DocumentHash: strings.Repeat("ab", 32), SourceArtifactRef: "vault://documents/versions/v1"}
}

func TestSubmitShareFilingRequest_FormAndDueDateComeOnlyFromRuleData(t *testing.T) {
	// Nothing is defaulted: with no form or due date, none is invented.
	s := SubmitShareFilingRequest{SubmittedOn: "2026-02-01"}
	if err := s.Validate(); err != nil || s.FormCode != "" || s.DueDate != "" {
		t.Fatalf("no rule data: %v %+v", err, s)
	}
	for _, r := range []SubmitShareFilingRequest{
		{SubmittedOn: "2026-02-01", FormCode: "ANY-FORM"},
		{SubmittedOn: "2026-02-01", DueDate: "2026-03-01"},
		{SubmittedOn: "2026-02-01", DueDate: "soon", RulePackRef: "pack-1"},
	} {
		if err := r.Validate(); err == nil {
			t.Errorf("form / due date without their rule pack should be refused: %+v", r)
		}
	}
	ok := SubmitShareFilingRequest{SubmittedOn: "2026-02-01", FormCode: "F1", DueDate: "2026-03-01", RulePackRef: "pack-1"}
	if err := ok.Validate(); err != nil {
		t.Fatalf("with a rule pack: %v", err)
	}
}

func TestShareFilingTypeFor(t *testing.T) {
	for in, want := range map[ShareTxnType]string{ShareTxnIssue: ShareFilingIssue, ShareTxnTransfer: ShareFilingTransfer, ShareTxnCancel: ShareFilingCancellation} {
		if got := ShareFilingTypeFor(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}
