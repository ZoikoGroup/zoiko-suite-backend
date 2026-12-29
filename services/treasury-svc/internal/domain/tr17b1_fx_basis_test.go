package domain

import (
	"strings"
	"testing"
)

// TR-17b1: the coverage names every source class BNK-10 lists, counted ones with their ACC-10 basis, the rest with a
// reason, in a fixed order.
func TestFXCoverage(t *testing.T) {
	cov := FXCoverage()
	want := []struct{ class, status, basis string }{
		{"BANK_BALANCE", FXCoverageCounted, "CONTROL_TYPE_BANK"},
		{"RECEIVABLE", FXCoverageCounted, "CONTROL_TYPE_AR"},
		{"PAYABLE", FXCoverageCounted, "CONTROL_TYPE_AP"},
		{"OBLIGATION", FXCoverageNotIntegrated, ""},
		{"INTERCOMPANY", FXCoverageNotIntegrated, ""},
		{"LOAN", FXCoverageNotIntegrated, ""},
		{"FORECAST", FXCoverageNotIntegrated, ""},
	}
	if len(cov) != len(want) {
		t.Fatalf("coverage %+v", cov)
	}
	for i, w := range want {
		c := cov[i]
		if c.SourceClass != w.class || c.Status != w.status || c.ClassificationBasis != w.basis {
			t.Errorf("entry %d: %+v, want %+v", i, c, w)
		}
		counted := c.Status == FXCoverageCounted
		if counted != (c.Classification == FXClassificationMonetary) || counted == (c.Reason != "") {
			t.Errorf("entry %d %s: a counted class has a classification and no reason, an uncounted one a reason: %+v", i, c.SourceClass, c)
		}
	}
	// Each call is a fresh list: a caller changing one cannot change the next snapshot's.
	cov[0].Status = "TAMPERED"
	if FXCoverage()[0].Status != FXCoverageCounted {
		t.Fatal("FXCoverage returned shared state")
	}
}

// Only the counted flow classes pass; bank balances are not flows.
func TestFXCountedFlowCategory(t *testing.T) {
	for cat, want := range map[string]bool{"RECEIVABLE": true, "PAYABLE": true, "BANK_BALANCE": false, "OBLIGATION": false,
		"INTERCOMPANY": false, "LOAN": false, "FORECAST": false, "": false, "receivable": false} {
		if FXCountedFlowCategory(cat) != want {
			t.Errorf("%q: want %v", cat, want)
		}
	}
}

func TestValidCurrencyCode(t *testing.T) {
	for code, want := range map[string]bool{"USD": true, "EUR": true, "XAU": true, "usd": false, "Usd": false, "US": false, "USDX": false,
		"": false, "U1D": false, " USD": false, "USD\n": false, "ÜSD": false} {
		if ValidCurrencyCode(code) != want {
			t.Errorf("%q: want %v", code, want)
		}
	}
}

// Every basis has its sentence; a translated one says it is not a forward valuation; an unknown one has none.
func TestFXRateBasisNote(t *testing.T) {
	for _, b := range []string{FXRateBasisREF03Spot, FXRateBasisTreasuryRecorded} {
		if !strings.Contains(FXRateBasisNote(b), "not a forward valuation") {
			t.Errorf("%s: %q", b, FXRateBasisNote(b))
		}
	}
	if !strings.Contains(FXRateBasisNote(FXRateBasisREF03Spot), "SPOT") || !strings.Contains(FXRateBasisNote(FXRateBasisTreasuryRecorded), "no rate type") {
		t.Error("the note names the rate's kind")
	}
	if FXRateBasisNote(FXRateBasisIdentity) == "" || !strings.Contains(FXRateBasisNote(FXRateBasisHypothetical), "hypothetical") || FXRateBasisNote("FORWARD") != "" {
		t.Error("identity, hypothetical and unknown notes")
	}
}
