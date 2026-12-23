package domain

import "testing"

func TestRetirementException_NeedsSignedRiskAcceptanceExpiryAndControls(t *testing.T) {
	ok := func() RetireIPReviewPolicyRequest {
		return RetireIPReviewPolicyRequest{Reason: "r", ExceptionRef: "EXC-1", RiskAcceptanceRef: "RA-9", RiskAcceptedBy: "cro",
			ExceptionExpiresOn: "2027-03-31", CompensatingControls: []string{" weekly manual review "}}
	}
	r := ok()
	ra, err := r.ValidateException("2026-12-23", "alice")
	if err != nil || ra == nil || ra.SignatureVerification != "NOT_CHECKED" || ra.WaivesLaw || len(ra.CompensatingControls) != 1 || ra.CompensatingControls[0] != "weekly manual review" {
		t.Fatalf("valid: %+v %v", ra, err)
	}
	for name, mutate := range map[string]func(*RetireIPReviewPolicyRequest){
		"no risk acceptance ref": func(r *RetireIPReviewPolicyRequest) { r.RiskAcceptanceRef = "" },
		"no acceptor":            func(r *RetireIPReviewPolicyRequest) { r.RiskAcceptedBy = "" },
		"retirer accepts own":    func(r *RetireIPReviewPolicyRequest) { r.RiskAcceptedBy = " ALICE " },
		"no controls":            func(r *RetireIPReviewPolicyRequest) { r.CompensatingControls = []string{" ", ""} },
		"no expiry":              func(r *RetireIPReviewPolicyRequest) { r.ExceptionExpiresOn = "" },
		"bad expiry":             func(r *RetireIPReviewPolicyRequest) { r.ExceptionExpiresOn = "31/03/2027" },
		"expiry today":           func(r *RetireIPReviewPolicyRequest) { r.ExceptionExpiresOn = "2026-12-23" },
		"expiry past":            func(r *RetireIPReviewPolicyRequest) { r.ExceptionExpiresOn = "2026-01-01" },
		"waives law":             func(r *RetireIPReviewPolicyRequest) { r.WaivesLaw = true },
	} {
		r := ok()
		mutate(&r)
		_, err := r.ValidateException("2026-12-23", "alice")
		if re, isRe := err.(*IPReviewError); !isRe || re.Code != CodeRetirementExceptionBad || re.Status != 422 {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Exception fields without an exception_ref are refused; no exception at all is simply none.
	r = RetireIPReviewPolicyRequest{Reason: "r", SuccessorPolicyID: "s", RiskAcceptanceRef: "RA"}
	if _, err := r.ValidateException("2026-12-23", "alice"); err == nil {
		t.Error("risk acceptance without exception_ref must be refused")
	}
	r = RetireIPReviewPolicyRequest{Reason: "r", SuccessorPolicyID: "s"}
	if ra, err := r.ValidateException("2026-12-23", "alice"); ra != nil || err != nil {
		t.Errorf("no exception: %+v %v", ra, err)
	}
	if !IsRetirementBlock(CodeRetirementSuccessorLate) || !IsRetirementBlock(CodeRetirementExceptionBad) || IsRetirementBlock(CodeRetirementNotIndep) {
		t.Error("IsRetirementBlock")
	}
}

func TestHistoricalEvidenceRequest(t *testing.T) {
	good := IntakeHistoricalEvidenceRequest{SourceReference: " archive ", Description: " scan ", ExecutedOnStated: "2019-03-01", DocumentRef: "ref", DocumentSHA256: "SHA256:" + string(repeat('A', 64))}
	if err := good.Validate("2026-12-23"); err != nil || good.SourceReference != "archive" || good.DocumentSHA256 != string(repeat('a', 64)) {
		t.Fatalf("%v %+v", err, good)
	}
	for name, r := range map[string]IntakeHistoricalEvidenceRequest{
		"claims execution": {SourceReference: "s", Description: "d", ClaimsValidExecution: true},
		"no source":        {Description: "d"},
		"no description":   {SourceReference: "s"},
		"hash no ref":      {SourceReference: "s", Description: "d", DocumentSHA256: string(repeat('a', 64))},
		"future":           {SourceReference: "s", Description: "d", ExecutedOnStated: "2027-01-01"},
		"bad date":         {SourceReference: "s", Description: "d", ExecutedOnStated: "yesterday"},
	} {
		if err := r.Validate("2026-12-23"); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	d := ReviewHistoricalEvidenceRequest{Decision: " release_unverified ", Note: "n"}
	if err := d.Validate(); err != nil || d.Decision != HistoricalDecisionRelease {
		t.Fatalf("%v", err)
	}
	for _, bad := range []ReviewHistoricalEvidenceRequest{{Decision: "ACCEPT", Note: "n"}, {Decision: "REJECT"}} {
		if bad.Validate() == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

func repeat(b byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}
