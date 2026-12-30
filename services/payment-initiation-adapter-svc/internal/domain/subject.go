package domain

import (
	"fmt"
	"strings"
	"time"
)

// AuthorizedSubject is what an upstream approved for one payment, read from that upstream's own
// live record (tracker PY-01, SPEC_DEVIATIONS A2). BNK-06 invariant 13: "BNK-06 accepts only an
// exact, still-valid authorized payment instruction; it cannot mutate
// payer/payee/amount/currency/date/purpose". Matching the opaque fingerprint alone proved only that
// the caller held a live approval, not that the attempt is the payment that was approved.
type AuthorizedSubject struct {
	// LegalEntityID is empty when the upstream record does not carry one (a treasury transfer);
	// the payer account's own legal entity is then checked against treasury-svc instead.
	LegalEntityID   string
	PayerAccountRef string
	PayeeRef        string
	Amount          Decimal // exact
	Currency        string
	// ExecutionDate is the approved value date as YYYY-MM-DD, or empty when the upstream does not
	// approve one (an AR refund, and a treasury transfer created before treasury TR-15, execute on
	// submission).
	ExecutionDate string
}

const (
	// ErrAuthorizedSubjectMismatch: the request names a different payer, payee, amount, currency,
	// date or legal entity than the upstream approved. Nothing is prepared.
	ErrAuthorizedSubjectMismatch = sentinel("the payment does not match what was authorized")
	// ErrAuthorizedSubjectInFlight: another live attempt (different idempotency key and source
	// reference) already pays this authorized subject. One approval pays once.
	ErrAuthorizedSubjectInFlight = sentinel("another attempt already pays this authorized payment")
	// ErrAuthorizationSourceRequired: every attempt must name the upstream that authorized it, so
	// its subject can be checked (the old empty-source exemption is closed).
	ErrAuthorizationSourceRequired = sentinel("authorization_source is required: every payment must name the record that authorized it")
)

// SubjectDifferences lists every protected field of req that differs from the authorized subject.
// Amounts compare as exact decimals ("500" equals "500.0000"); currency codes compare
// case-insensitively; the execution date compares as a calendar day in UTC. An empty result means
// the request is exactly the authorized payment.
func SubjectDifferences(req PrepareAttemptRequest, s AuthorizedSubject) []string {
	var diffs []string
	if s.LegalEntityID != "" && s.LegalEntityID != req.LegalEntityID {
		diffs = append(diffs, fmt.Sprintf("legal entity %q, authorized %q", req.LegalEntityID, s.LegalEntityID))
	}
	if strings.TrimSpace(s.PayerAccountRef) == "" || s.PayerAccountRef != req.PayerAccountRef {
		diffs = append(diffs, fmt.Sprintf("payer account %q, authorized %q", req.PayerAccountRef, s.PayerAccountRef))
	}
	if strings.TrimSpace(s.PayeeRef) == "" || s.PayeeRef != req.PayeeRef {
		diffs = append(diffs, fmt.Sprintf("payee %q, authorized %q", req.PayeeRef, s.PayeeRef))
	}
	if strings.TrimSpace(s.Currency) == "" || !strings.EqualFold(strings.TrimSpace(s.Currency), strings.TrimSpace(req.Currency)) {
		diffs = append(diffs, fmt.Sprintf("currency %q, authorized %q", req.Currency, s.Currency))
	}
	got, errGot := req.Amount.Rat()
	want, errWant := s.Amount.Rat()
	switch {
	case errGot != nil || errWant != nil:
		diffs = append(diffs, fmt.Sprintf("amount %q or authorized amount %q is not a decimal", req.Amount, s.Amount))
	case want.Sign() <= 0:
		diffs = append(diffs, fmt.Sprintf("authorized amount %s is not positive", s.Amount))
	case got.Cmp(want) != 0:
		diffs = append(diffs, fmt.Sprintf("amount %s, authorized %s", req.Amount, s.Amount))
	}
	if s.ExecutionDate != "" && req.ExecutionDate.UTC().Format(time.DateOnly) != s.ExecutionDate {
		diffs = append(diffs, fmt.Sprintf("execution date %s, authorized %s", req.ExecutionDate.UTC().Format(time.DateOnly), s.ExecutionDate))
	}
	return diffs
}
