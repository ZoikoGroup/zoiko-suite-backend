package banking

import "strings"

// ProblemType is one of the Banking domain's stable problem types (ZS-SVC-E-001
// §4, "Shared Command, Error & State Contract"). It is the RFC 9457 problem
// type of a refusal: ZS-API-001 §12 puts it in the problem document's "type"
// member as a URI, while "code" keeps the service's finer lower_snake_case code
// (as in ZS-API-001's own example, type domain-validation with code
// invoice_tax_point_invalid). A client branching on the §4 condition matches the
// type; one branching on the precise refusal matches the code.
//
// Every Banking service names a §4 condition with these values, so the same
// condition has one type across bank-account, connector, statement,
// reconciliation, payment and treasury APIs.
type ProblemType string

const (
	ProblemBankAccountUnverified    ProblemType = "BANK_ACCOUNT_UNVERIFIED"
	ProblemConnectionRevoked        ProblemType = "CONNECTION_REVOKED"
	ProblemStatementDuplicate       ProblemType = "STATEMENT_DUPLICATE"
	ProblemNormalizationAmbiguous   ProblemType = "NORMALIZATION_AMBIGUOUS"
	ProblemReconciliationUnresolved ProblemType = "RECONCILIATION_UNRESOLVED"
	ProblemPaymentSubjectChanged    ProblemType = "PAYMENT_SUBJECT_CHANGED"
	ProblemPaymentOutcomeUnknown    ProblemType = "PAYMENT_OUTCOME_UNKNOWN"
	ProblemCallbackReplayed         ProblemType = "CALLBACK_REPLAYED"
	ProblemFinalStateConflict       ProblemType = "FINAL_STATE_CONFLICT"
	ProblemCashSourceStale          ProblemType = "CASH_SOURCE_STALE"
	ProblemTreasuryAuthInvalidated  ProblemType = "TREASURY_AUTH_INVALIDATED"
)

// ProblemTypeBase is ZS-API-001 §12's problem type URI prefix.
const ProblemTypeBase = "https://api.zoikosuite.com/problems/"

var problemTitles = map[ProblemType]string{
	ProblemBankAccountUnverified:    "The bank account is not verified for this use.",
	ProblemConnectionRevoked:        "The bank connection has been revoked.",
	ProblemStatementDuplicate:       "The bank statement has already been received.",
	ProblemNormalizationAmbiguous:   "The bank data cannot be normalized unambiguously.",
	ProblemReconciliationUnresolved: "The reconciliation has unresolved items.",
	ProblemPaymentSubjectChanged:    "The payment's protected details changed after approval.",
	ProblemPaymentOutcomeUnknown:    "The outcome of an earlier payment attempt is not known yet.",
	ProblemCallbackReplayed:         "The bank or provider callback was already processed.",
	ProblemFinalStateConflict:       "The evidence conflicts with a final state already recorded.",
	ProblemCashSourceStale:          "The cash source is too old to rely on.",
	ProblemTreasuryAuthInvalidated:  "The treasury approval or authorization is no longer valid.",
}

// ProblemTypes lists the §4 problem types in the specification's order.
func ProblemTypes() []ProblemType {
	return []ProblemType{
		ProblemBankAccountUnverified, ProblemConnectionRevoked, ProblemStatementDuplicate,
		ProblemNormalizationAmbiguous, ProblemReconciliationUnresolved, ProblemPaymentSubjectChanged,
		ProblemPaymentOutcomeUnknown, ProblemCallbackReplayed, ProblemFinalStateConflict,
		ProblemCashSourceStale, ProblemTreasuryAuthInvalidated,
	}
}

// Known reports whether t is a §4 problem type.
func (t ProblemType) Known() bool {
	_, ok := problemTitles[t]
	return ok
}

// URI is the problem document's "type" member: ZS-API-001 §12's base followed
// by the type in lower case with hyphens (BANK_ACCOUNT_UNVERIFIED becomes
// https://api.zoikosuite.com/problems/bank-account-unverified). "" for a value
// that is not a §4 type, so an unknown value is never published as one.
func (t ProblemType) URI() string {
	if !t.Known() {
		return ""
	}
	return ProblemTypeBase + strings.ReplaceAll(strings.ToLower(string(t)), "_", "-")
}

// Title is the problem document's "title": a short, fixed summary of the type
// (RFC 9457 §3.1.3: it does not change between occurrences). "" when unknown.
func (t ProblemType) Title() string {
	return problemTitles[t]
}
