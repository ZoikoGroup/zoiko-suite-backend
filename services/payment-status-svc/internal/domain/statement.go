package domain

import (
	"fmt"
	"math/big"
	"strings"
	"time"
)

// Statement evidence (tracker PY-06). BNK-07 resolves finality from "authenticated callbacks,
// polls, bank reports and statement evidence", and "conflicting provider/statement evidence raises
// exception rather than silent overwrite". banking-connector-svc announces each normalized
// transaction on an accepted statement; this service matches it to the payment whose reference it
// carries and settles, confirms or contradicts that payment.

// AttemptSubject is what one BNK-06 attempt was sent as, from BNK-06's own outcome events. It is the
// only record this service has of a payment's amount, currency and paying account, so it is what a
// statement line is checked against.
type AttemptSubject struct {
	TenantID        string
	AttemptID       string
	LegalEntityID   string
	SourceReference string
	EndToEndID      string
	ProviderRef     string
	Amount          string // exact decimal text
	Currency        string
	PayerAccountRef string
}

// StatementTransaction is banking-connector-svc's confirmed canonical transaction: a normalized line
// on an accepted statement. Amount is exact signed text; negative is money out of the account.
type StatementTransaction struct {
	TenantID        string
	LegalEntityID   string
	TransactionID   string
	StatementID     string
	StatementLineID string
	BankAccountID   string
	TransactionDate time.Time
	Amount          string
	Currency        string
	RawReference    string

	// ValueDate is the bank's value date of the line, YYYY-MM-DD (banking-connector B17); nil when the bank gave none.
	// TransactionDate is the booking date.
	ValueDate *string
}

// What a matched statement line did. The first four name a payment; AMBIGUOUS and UNLINKED cannot.
const (
	MatchSettled   = "SETTLED"   // the payment was not final; the statement settled it
	MatchConfirmed = "CONFIRMED" // the payment was already SETTLED and the line agrees
	MatchConflict  = "CONFLICT"  // the line contradicts the payment; an exception was raised on it
	MatchHeld      = "HELD"      // the payment already has an open exception; recorded, nothing changed
	MatchAmbiguous = "AMBIGUOUS" // the reference names more than one attempt or payment
	MatchUnlinked  = "UNLINKED"  // the reference names an attempt but no payment has been recorded for it
)

const (
	FinalitySourceStatement = "STATEMENT"
	StatementMappingVersion = "payment-status-svc.statement-match.v1"
	// StatementActor is the principal stamped on what the statement consumer writes: there is no human
	// or upstream principal to attribute it to.
	StatementActor = "payment-status-svc.statement-evidence-consumer"

	EventStatementConfirmationLinked = "STATEMENT_CONFIRMATION_LINKED"
	EventStatementEvidenceHeld       = "STATEMENT_EVIDENCE_HELD"
	// EventStatementConflictRaised is the outbox event for an exception a statement line raised. It is
	// not PAYMENT_STATUS_CONFLICT_RAISED: that one names bank-reconciliation-svc's own statement line,
	// which its consumer resolves; this one names banking-connector-svc's line, which it cannot.
	EventStatementConflictRaised = "STATEMENT_EVIDENCE_CONFLICT_RAISED"
)

// DecideStatementMatch decides what one statement line means for the one payment its reference
// names. It is pure: the store gathers the facts under a row lock and applies the result.
//
//   - An open exception on the payment holds the evidence; nothing changes until an operator closes it.
//   - A second line for a payment that a line already settled or confirmed is a possible duplicate
//     debit: a conflict, never a second confirmation.
//   - The line must be money out of the payer account the attempt named, in its currency, for exactly
//     its amount. Any difference is a conflict, even on a payment that is already SETTLED.
//   - A matching line settles a payment that is not final and confirms a SETTLED one. On a REJECTED,
//     CANCELLED or RETURNED payment it is a conflict: the bank shows the money left.
func DecideStatementMatch(status ExecutionStatus, hasOpenConflict, otherLineSettled bool, s AttemptSubject, t StatementTransaction) (outcome, reason string) {
	if hasOpenConflict {
		return MatchHeld, "the payment already has an open exception"
	}
	if otherLineSettled {
		return MatchConflict, "another statement line already settled this payment: possible duplicate debit"
	}
	if diffs := subjectDifferences(s, t); len(diffs) > 0 {
		return MatchConflict, "statement line differs from the payment: " + strings.Join(diffs, "; ")
	}
	switch {
	case status == StatusSettled:
		return MatchConfirmed, "statement confirms the settled payment"
	case IsFinal(status):
		return MatchConflict, fmt.Sprintf("statement shows the payment debited but its status is %s", status)
	default:
		return MatchSettled, "statement shows the payment debited"
	}
}

func subjectDifferences(s AttemptSubject, t StatementTransaction) []string {
	var diffs []string
	if strings.TrimSpace(t.BankAccountID) == "" || t.BankAccountID != s.PayerAccountRef {
		diffs = append(diffs, fmt.Sprintf("account %q, payment paid from %q", t.BankAccountID, s.PayerAccountRef))
	}
	if !strings.EqualFold(strings.TrimSpace(t.Currency), strings.TrimSpace(s.Currency)) {
		diffs = append(diffs, fmt.Sprintf("currency %s, payment %s", t.Currency, s.Currency))
	}
	lineAmount, okLine := new(big.Rat).SetString(strings.TrimSpace(t.Amount))
	paid, okPaid := new(big.Rat).SetString(strings.TrimSpace(s.Amount))
	switch {
	case !okLine || !okPaid:
		diffs = append(diffs, fmt.Sprintf("amount %q or payment amount %q is not a decimal", t.Amount, s.Amount))
	case lineAmount.Sign() >= 0:
		diffs = append(diffs, fmt.Sprintf("amount %s is not money out of the account", t.Amount))
	case new(big.Rat).Neg(lineAmount).Cmp(paid) != 0:
		diffs = append(diffs, fmt.Sprintf("amount %s, payment %s", t.Amount, s.Amount))
	}
	return diffs
}
