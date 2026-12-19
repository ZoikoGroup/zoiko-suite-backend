package domain

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestCheckIndependentAttestation_DecidedOnSubjectsNotRoles(t *testing.T) {
	sub := ShareFiling{FilingID: "sfl-1", RecordedBy: "user-alice", OnBehalfOf: "user-carol", PreparedBy: "user-dave"}
	fc := FilingContext{Submission: sub, SubjectPreparedBy: "user-erin", CallbackWorkloads: []string{"wl-registry"}}
	cases := []struct {
		name     string
		attestor Identity
		ok       bool
	}{
		{"the submitter", Identity{Subject: "user-alice"}, false},
		{"the submitter in another case", Identity{Subject: "  USER-Alice "}, false},
		{"someone acting for the submitter", Identity{Subject: "user-bob", ActingFor: "user-alice"}, false},
		{"the submitter acting for someone else", Identity{Subject: "user-alice", ActingFor: "user-bob"}, false},
		{"the person the submitter acted for", Identity{Subject: "user-carol"}, false},
		{"the preparer", Identity{Subject: "user-dave"}, false},
		{"the preparer of the register change", Identity{Subject: "user-erin"}, false},
		{"a registry callback identity", Identity{Subject: "wl-registry"}, false},
		{"an independent person", Identity{Subject: "user-bob"}, true},
		{"an independent person acting for another independent person", Identity{Subject: "user-bob", ActingFor: "user-frank"}, true},
	}
	for _, c := range cases {
		err := CheckIndependentAttestation(c.attestor, fc.Involved())
		if c.ok != (err == nil) {
			t.Errorf("%s: err=%v", c.name, err)
		}
		if err != nil && !errors.Is(err, ErrAttestationNotIndependent) {
			t.Errorf("%s: wrong error %v", c.name, err)
		}
	}
	// The refusal names the stage, never the person.
	err := CheckIndependentAttestation(Identity{Subject: "user-alice"}, fc.Involved())
	if err == nil || strings.Contains(err.Error(), "alice") || !strings.Contains(err.Error(), "submitter") {
		t.Fatalf("message: %v", err)
	}
}

func TestDescribeFilings_StagesStayApart(t *testing.T) {
	fs := []ShareFiling{
		{FilingID: "a", Kind: FilingKindSubmission, Outcome: FilingPending},
		{FilingID: "b", Kind: FilingKindSubmission, Outcome: FilingSubmitted, RulePackRef: "pack-1"},
		{FilingID: "c", Kind: FilingKindSubmission, Outcome: FilingSubmitted},
		{FilingID: "d", Kind: FilingKindSubmission, Outcome: FilingPending},
		{FilingID: "a-r", Kind: FilingKindResolution, Outcome: FilingNotReceived, AnswersFilingID: "a"},
		{FilingID: "b-k", Kind: FilingKindAcknowledgement, Outcome: FilingAccepted, AnswersFilingID: "b"},
		{FilingID: "d-k", Kind: FilingKindAcknowledgement, Outcome: FilingRejected, AnswersFilingID: "d"},
	}
	DescribeFilings(fs)
	want := map[string][2]string{
		"a": {StageSubmissionNotRecvd, FilingNotReceived}, "b": {StageAcceptance, FilingAccepted},
		"c": {StageSubmissionAttempt, ExternalStatusAwaiting}, "d": {StageRejection, FilingRejected},
		"a-r": {StageResolution, FilingNotReceived}, "b-k": {StageAcknowledgementDone, FilingAccepted},
	}
	for _, f := range fs {
		if w, ok := want[f.FilingID]; ok && (f.Stage != w[0] || f.ExternalStatus != w[1]) {
			t.Errorf("%s: %s / %s", f.FilingID, f.Stage, f.ExternalStatus)
		}
	}
	// An unanswered timeout is PENDING_UNKNOWN, not a failure and not a success.
	one := []ShareFiling{{FilingID: "x", Kind: FilingKindSubmission, Outcome: FilingPending}}
	DescribeFilings(one)
	if one[0].ExternalStatus != ExternalStatusPendingUnknown || one[0].Stage != StageSubmissionUnknown {
		t.Fatalf("pending: %+v", one[0])
	}
	// No rule pack means the form and due date were not checked; a rule pack that was supplied is still unverified.
	if fs[0].RuleCheck != "NOT_CHECKED" || fs[1].RuleCheck != "UNVERIFIED" {
		t.Fatalf("rule check: %q %q", fs[0].RuleCheck, fs[1].RuleCheck)
	}
}

func TestShareFilingReview_MatchesOnlyWhatWasVerified(t *testing.T) {
	at := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	rv := ShareFilingReview{SubmissionID: "sfl-1", Scope: ShareFilingIssue, AuthorityReference: "AUTH-1", ReceivedAt: at,
		DocumentHash: strings.Repeat("ab", 32), SourceArtifactRef: "vault://d/1"}
	ack := AcknowledgeShareFilingRequest{SubmissionID: "sfl-1", Scope: ShareFilingIssue, AuthorityReference: "AUTH-1",
		ReceivedAt: at.Format(time.RFC3339), DocumentHash: strings.Repeat("ab", 32), SourceArtifactRef: "vault://d/1"}
	if !rv.Matches(ack) {
		t.Fatal("identical statements must match")
	}
	for name, mut := range map[string]func(*AcknowledgeShareFilingRequest){
		"submission": func(a *AcknowledgeShareFilingRequest) { a.SubmissionID = "sfl-2" },
		"scope":      func(a *AcknowledgeShareFilingRequest) { a.Scope = ShareFilingTransfer },
		"authority":  func(a *AcknowledgeShareFilingRequest) { a.AuthorityReference = "AUTH-2" },
		"received":   func(a *AcknowledgeShareFilingRequest) { a.ReceivedAt = at.Add(time.Minute).Format(time.RFC3339) },
		"hash":       func(a *AcknowledgeShareFilingRequest) { a.DocumentHash = strings.Repeat("cd", 32) },
		"artifact":   func(a *AcknowledgeShareFilingRequest) { a.SourceArtifactRef = "vault://d/2" },
	} {
		a := ack
		mut(&a)
		if rv.Matches(a) {
			t.Errorf("a different %s must not match the review", name)
		}
	}
}

func TestRegistryCallback_Validate(t *testing.T) {
	ok := RegistryCallback{CallbackID: "cb-1", FilingID: "sfl-1", SubjectID: "t1", TransportStatus: TransportReceived, OccurredAt: "2026-02-01T10:00:00Z"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*RegistryCallback){
		"callback id": func(c *RegistryCallback) { c.CallbackID = "" },
		"filing":      func(c *RegistryCallback) { c.FilingID = "" },
		"subject":     func(c *RegistryCallback) { c.SubjectID = "" },
		// There is no transport status that means "accepted": a callback cannot say so in a way that is acted on.
		"accepted as a transport status": func(c *RegistryCallback) { c.TransportStatus = "ACCEPTED" },
		"time":                           func(c *RegistryCallback) { c.OccurredAt = "yesterday" },
	} {
		c := ok
		mut(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("callback with a bad %s accepted", name)
		}
	}
}

func TestResolveShareFilingRequest_Validate(t *testing.T) {
	ok := ResolveShareFilingRequest{Outcome: FilingNotReceived, Reason: "registry confirmed it holds nothing", ResolvedOn: "2026-02-02"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, r := range []ResolveShareFilingRequest{
		{Outcome: FilingAccepted, Reason: "r", ResolvedOn: "2026-02-02"},
		{Outcome: FilingNotReceived, ResolvedOn: "2026-02-02"},
		{Outcome: FilingNotReceived, Reason: "r", ResolvedOn: "soon"},
	} {
		if err := r.Validate(); err == nil {
			t.Errorf("should be refused: %+v", r)
		}
	}
}
