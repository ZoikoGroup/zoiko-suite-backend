package domain

import (
	"regexp"
)

// TR-17b1 (treasury B56): what an FX exposure is measured against, and what it covers. ZS-SVC-E-001 BNK-10 takes the
// reporting currency from the caller and resolves the functional currency itself ("Server-resolved/derived context:
// functional currency; monetary/non-monetary classification where relevant; approved spot/forward/reference rates");
// the Service Requirements catalogue, provenance class S: "Client may request context but cannot override result".
// ZS-FIN-CTO-003: "FX positions show source/age and explicit nonpublishable partial state". Decision request T15
// (docs/architecture/treasury-open-decisions.md) records which of these the specifications already settle (T15a, T15e)
// and which wait for an owner (T15b publication, T15c-d sources, T15f forward rates, T15g buckets).

// EntityFunctionalCurrency is a legal entity's functional currency as REF-01 (tenant-entity-registry-svc) states it:
// the entity's default_currency_code, which the Canonical Data Model defines as the "Default functional currency".
// EntityVersion is the entity record's version the answer came from, so a snapshot names the reference it used.
type EntityFunctionalCurrency struct {
	Currency      string
	EntityVersion int64
}

// FXFunctionalCurrencySourceREF01 is the only source a snapshot's entity functional currency is taken from.
const FXFunctionalCurrencySourceREF01 = "REF-01"

// Rate bases: what every bucket of an exposure was translated at. None of them is a forward valuation: a future bucket
// is translated at today's rate (T15f; FORWARD is not a REF-03 rate type).
const (
	// FXRateBasisREF03Spot: REF-03's approved SPOT rate (FX_RATE_SOURCE_MODE=registry).
	FXRateBasisREF03Spot = "REF03_SPOT"
	// FXRateBasisTreasuryRecorded: the latest rate recorded in treasury's own fx_rates, which has no rate type.
	FXRateBasisTreasuryRecorded = "TREASURY_RECORDED"
	// FXRateBasisIdentity: the exposure currency is the reporting currency; nothing is translated.
	FXRateBasisIdentity = "IDENTITY"
	// FXRateBasisHypothetical: a scenario's caller-supplied rate (never persisted).
	FXRateBasisHypothetical = "HYPOTHETICAL"
)

// FXRateBasisNote is the sentence shown with a rate basis.
func FXRateBasisNote(basis string) string {
	switch basis {
	case FXRateBasisREF03Spot:
		return "Every maturity bucket is translated at today's approved REF-03 SPOT rate; this is not a forward valuation."
	case FXRateBasisTreasuryRecorded:
		return "Every maturity bucket is translated at the latest rate recorded in treasury, which has no rate type; this is not a forward valuation."
	case FXRateBasisIdentity:
		return "The exposure currency is the reporting currency; nothing is translated."
	case FXRateBasisHypothetical:
		return "Translated at the caller's hypothetical rate; an analytical scenario, not a valuation."
	}
	return ""
}

// Coverage statuses.
const (
	// FXCoverageCounted: the source class is read and every item of it in the exposure currency is in the figures.
	FXCoverageCounted = "COUNTED"
	// FXCoverageNotIntegrated: the source class is not in the figures at all.
	FXCoverageNotIntegrated = "NOT_INTEGRATED"
)

// Source classes BNK-10 names. BANK_BALANCE, RECEIVABLE and PAYABLE are the bucket categories of the counted classes.
const (
	FXSourceClassBankBalance  = FXCategoryBankBalance
	FXSourceClassReceivable   = "RECEIVABLE"
	FXSourceClassPayable      = "PAYABLE"
	FXSourceClassObligation   = "OBLIGATION"
	FXSourceClassIntercompany = "INTERCOMPANY"
	FXSourceClassLoan         = "LOAN"
	FXSourceClassForecast     = "FORECAST"
)

// FXClassificationMonetary is ACC-10's classification of a counted class. general-ledger-svc (migration 000021) holds an
// account monetary when the chart flags it or its control type is AR, AP, BANK, CLEARING, PAYROLL or INTERCOMPANY;
// treasury counts only classes that rule makes monetary by control type and classifies nothing itself (T15e).
const FXClassificationMonetary = "MONETARY"

// FXCoverageEntry is one source class of an exposure: counted or not, and on what basis.
type FXCoverageEntry struct {
	SourceClass string `json:"source_class"`
	Status      string `json:"status"`
	// Classification and ClassificationBasis are set on a counted class: MONETARY, by the ACC-10 control type named.
	Classification      string `json:"classification,omitempty"`
	ClassificationBasis string `json:"classification_basis,omitempty"`
	// Reason says why a class is not counted.
	Reason string `json:"reason,omitempty"`
}

// FXCoverage is the coverage of every exposure this build calculates, in a fixed order. It states facts only: which
// classes are material, and so whether a snapshot missing one may be published, waits for decision T15b.
func FXCoverage() []FXCoverageEntry {
	return []FXCoverageEntry{
		{SourceClass: FXSourceClassBankBalance, Status: FXCoverageCounted, Classification: FXClassificationMonetary, ClassificationBasis: "CONTROL_TYPE_BANK"},
		{SourceClass: FXSourceClassReceivable, Status: FXCoverageCounted, Classification: FXClassificationMonetary, ClassificationBasis: "CONTROL_TYPE_AR"},
		{SourceClass: FXSourceClassPayable, Status: FXCoverageCounted, Classification: FXClassificationMonetary, ClassificationBasis: "CONTROL_TYPE_AP"},
		{SourceClass: FXSourceClassObligation, Status: FXCoverageNotIntegrated, Reason: "obligations-svc records carry no amount and no currency, and ACC-10 gives them no monetary basis"},
		{SourceClass: FXSourceClassIntercompany, Status: FXCoverageNotIntegrated, Reason: "no intercompany position source is integrated (decision T15c)"},
		{SourceClass: FXSourceClassLoan, Status: FXCoverageNotIntegrated, Reason: "no loan position source is integrated (decision T15c)"},
		{SourceClass: FXSourceClassForecast, Status: FXCoverageNotIntegrated, Reason: "approved forecast cash flows are not integrated (decision T15d)"},
	}
}

// FXCountedFlowCategory reports whether a flow category is a class FXCoverage counts as a flow (bank balances are not
// flows). An exposure refuses a flow of any other category rather than counting what its coverage does not name.
func FXCountedFlowCategory(category string) bool {
	return category == FXSourceClassReceivable || category == FXSourceClassPayable
}

var currencyCodePattern = regexp.MustCompile(`^[A-Z]{3}$`)

// ValidCurrencyCode reports whether code has the ISO 4217 alphabetic form: three upper-case letters. Whether the
// currency exists is REF-02's to say; this only keeps "eur" from passing as a currency other than "EUR".
func ValidCurrencyCode(code string) bool { return currencyCodePattern.MatchString(code) }

var (
	// ErrLegalEntityNotInRegistry means REF-01 has no such legal entity in the tenant.
	ErrLegalEntityNotInRegistry = errorString("the legal entity is not in the tenant's entity registry (REF-01)")
	// ErrNotAForeignCurrency means the exposure currency is the entity's functional currency.
	ErrNotAForeignCurrency = errorString("the exposure currency is the legal entity's functional currency: it is not a foreign-currency exposure")
)
