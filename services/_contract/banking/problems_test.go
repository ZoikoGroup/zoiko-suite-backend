package banking

import (
	"strings"
	"testing"
)

// The eleven types ZS-SVC-E-001 §4 lists, in its order.
var specProblemTypes = []string{
	"BANK_ACCOUNT_UNVERIFIED", "CONNECTION_REVOKED", "STATEMENT_DUPLICATE", "NORMALIZATION_AMBIGUOUS",
	"RECONCILIATION_UNRESOLVED", "PAYMENT_SUBJECT_CHANGED", "PAYMENT_OUTCOME_UNKNOWN", "CALLBACK_REPLAYED",
	"FINAL_STATE_CONFLICT", "CASH_SOURCE_STALE", "TREASURY_AUTH_INVALIDATED",
}

func TestProblemTypesAreTheSpecificationsList(t *testing.T) {
	got := ProblemTypes()
	if len(got) != len(specProblemTypes) {
		t.Fatalf("got %d types, want %d", len(got), len(specProblemTypes))
	}
	for i, want := range specProblemTypes {
		if string(got[i]) != want {
			t.Errorf("type %d = %s, want %s", i, got[i], want)
		}
		if !got[i].Known() || got[i].Title() == "" || !strings.HasSuffix(got[i].Title(), ".") {
			t.Errorf("%s: known %v, title %q", got[i], got[i].Known(), got[i].Title())
		}
	}
	if len(problemTitles) != len(specProblemTypes) {
		t.Errorf("%d titles for %d types", len(problemTitles), len(specProblemTypes))
	}
}

func TestProblemTypeURI(t *testing.T) {
	cases := map[ProblemType]string{
		ProblemBankAccountUnverified:   "https://api.zoikosuite.com/problems/bank-account-unverified",
		ProblemCashSourceStale:         "https://api.zoikosuite.com/problems/cash-source-stale",
		ProblemTreasuryAuthInvalidated: "https://api.zoikosuite.com/problems/treasury-auth-invalidated",
	}
	for pt, want := range cases {
		if got := pt.URI(); got != want {
			t.Errorf("%s.URI() = %q, want %q", pt, got, want)
		}
	}
	for _, pt := range []ProblemType{"", "bank_account_unverified", "SOMETHING_ELSE", " CASH_SOURCE_STALE"} {
		if pt.Known() || pt.URI() != "" || pt.Title() != "" {
			t.Errorf("%q is not a §4 type but Known=%v URI=%q Title=%q", pt, pt.Known(), pt.URI(), pt.Title())
		}
	}
}
