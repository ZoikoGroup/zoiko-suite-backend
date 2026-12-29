package domain

// TR-05c3 (CTO directives ZS-FIN-CTO-002 T8, ZS-FIN-CTO-003 Q18): each leg of a transfer carries its own bank
// evidence and dates. The debit leg is payment-status-svc's statement-proven settlement of the payment that settled the
// transfer (TR-05c2); the credit leg is banking-connector-svc's confirmed inbound settlement, classified TRANSFER, that
// a person links to the transfer (D5: nothing confirms inbound money automatically). A transfer's single cross-entity
// journal is posted on the bank value date only when both legs carry the same one; legs on different dates, with no
// approved in-transit policy, are an accounting exception that holds the journal and blocks the close.

import "time"

// Transfer legs.
const (
	LegDebit  = "DEBIT"
	LegCredit = "CREDIT"
)

// CreditEvidencePrefix names an inbound settlement as a credit leg's evidence.
const CreditEvidencePrefix = "banking-inbound-settlement:"

// Close blocker kinds (TreasuryCloseBlocker.Kind).
const (
	// CloseBlockerLegDatesDiffer: the accounting exception: the legs settled on different bank value dates and no
	// in-transit policy is approved.
	CloseBlockerLegDatesDiffer = "LEG_VALUE_DATES_DIFFER"
	// CloseBlockerJournalHeld: a settled cross-entity transfer whose journal is not posted (a leg's evidence or bank
	// value date is missing, or it is waiting to be posted).
	CloseBlockerJournalHeld = "JOURNAL_HELD"
	// CloseBlockerCreditReversed: the journal was posted on a credit Banking has since reversed, and no other credit
	// evidences the leg.
	CloseBlockerCreditReversed = "CREDIT_EVIDENCE_REVERSED"
)

var (
	// ErrLegValueDatesDiffer: the legs settled on different bank value dates and no in-transit policy is approved; the
	// journal is held as an accounting exception.
	ErrLegValueDatesDiffer = errorString("the transfer's legs settled on different bank value dates and no in-transit policy is approved; the journal is held as an accounting exception")
	// ErrLegEvidenceConflict: a leg already carries other evidence; evidence is never replaced.
	ErrLegEvidenceConflict = errorString("the transfer's leg already carries other bank evidence")
	// ErrInboundCreditNotFound: no confirmed inbound TRANSFER credit with that settlement id has reached treasury.
	ErrInboundCreditNotFound = errorString("no confirmed inbound transfer credit with that settlement id")
	// ErrInboundCreditMismatch: the credit is not exactly the transfer's amount and currency into its receiving account.
	ErrInboundCreditMismatch = errorString("the inbound credit is not exactly the transfer's amount and currency into its receiving account")
	// ErrInboundCreditLinked: the credit already evidences another transfer.
	ErrInboundCreditLinked = errorString("the inbound credit already evidences another transfer")
	// ErrInboundCreditReversed: Banking reversed the credit; it evidences nothing.
	ErrInboundCreditReversed = errorString("Banking reversed the inbound credit; it evidences nothing")
	// ErrCreditLegNotSent: a credit is evidence of money a transfer sent; this transfer has not been sent.
	ErrCreditLegNotSent = errorString("the transfer has not been sent; there is no credit to evidence")
	// ErrCreditLinkerNotIndependent: the transfer's maker does not evidence its receipt.
	ErrCreditLinkerNotIndependent = errorString("the transfer's maker cannot link the evidence of its receipt")
	// ErrInvalidThroughDate: the close-blocker query's date is not a calendar date written YYYY-MM-DD.
	ErrInvalidThroughDate = errorString("through must be a calendar date written YYYY-MM-DD")
)

// TransferLeg is one leg's bank evidence, written once.
type TransferLeg struct {
	Leg               string    `json:"leg"`
	LegalEntityID     string    `json:"legal_entity_id"`
	BankAccountID     string    `json:"bank_account_id"`
	BookingDate       string    `json:"booking_date"`
	ValueDate         *string   `json:"value_date,omitempty"` // the bank's; absent when the bank gave none
	EvidenceReference string    `json:"evidence_reference"`
	PaymentID         string    `json:"payment_id,omitempty"`
	SettlementID      string    `json:"settlement_id,omitempty"`
	Reversed          bool      `json:"reversed,omitempty"` // a credit Banking has since reversed
	SourceEventID     string    `json:"source_event_id"`
	RecordedBy        string    `json:"recorded_by"`
	RecordedAt        time.Time `json:"recorded_at"`
}

// LegException is the accounting exception of legs settled on different bank value dates.
type LegException struct {
	Kind            string `json:"kind"`
	DebitValueDate  string `json:"debit_value_date"`
	CreditValueDate string `json:"credit_value_date"`
}

// TransferLegs is a transfer's leg evidence and what it means for the journal.
type TransferLegs struct {
	TransferID      string         `json:"transfer_id"`
	Debit           *TransferLeg   `json:"debit,omitempty"`
	Credit          *TransferLeg   `json:"credit,omitempty"` // the live credit: not reversed
	ReversedCredits []*TransferLeg `json:"reversed_credits"`
	// ValueDate is the bank value date the journal is posted on: set only when both legs carry the same one.
	ValueDate *string       `json:"value_date,omitempty"`
	Exception *LegException `json:"accounting_exception,omitempty"`
}

// InboundTransferCredit is banking-connector-svc's confirmed inbound settlement classified TRANSFER, as delivered.
type InboundTransferCredit struct {
	TenantID          string
	SettlementID      string
	LegalEntityID     string
	BankAccountID     string
	TransactionID     string
	Amount            string
	CurrencyCode      string
	BookingDate       string
	BankValueDate     *string
	CustomerReference string
	SourceEventID     string
	SourcePayloadHash string
}

// InboundTransferCreditReversal is Banking's reversal of a TRANSFER credit.
type InboundTransferCreditReversal struct {
	TenantID      string
	SettlementID  string
	ReversalID    string
	Reason        string
	SourceEventID string
}

// LinkCreditEvidenceParams links a confirmed inbound credit to a transfer as its credit leg.
type LinkCreditEvidenceParams struct {
	TenantID         string
	TransferID       string
	SettlementID     string
	ActorPrincipalID string
}

// TreasuryCloseBlocker is a cross-entity transfer that keeps an entity's books from closing.
type TreasuryCloseBlocker struct {
	Kind                string  `json:"kind"`
	TransferID          string  `json:"transfer_id"`
	SourceLegalEntityID string  `json:"source_legal_entity_id"`
	TargetLegalEntityID string  `json:"target_legal_entity_id"`
	Amount              Decimal `json:"amount"`
	CurrencyCode        string  `json:"currency_code"`
	// AffectsFrom is the first day it affects: the earlier leg value date when they differ; otherwise the debit's bank
	// value date, else its booking date, else the day BNK-07 reported the settlement.
	AffectsFrom     string  `json:"affects_from"`
	DebitValueDate  *string `json:"debit_value_date,omitempty"`
	CreditValueDate *string `json:"credit_value_date,omitempty"`
	Reason          string  `json:"reason"`
}

// CloseCandidate is a settled cross-entity transfer as the close-blocker check sees it.
type CloseCandidate struct {
	TransferID          string
	Status              string
	SourceLegalEntityID string
	TargetLegalEntityID string
	Amount              Decimal
	CurrencyCode        string
	SettledAt           time.Time
	Debit               *TransferLeg
	Credit              *TransferLeg // live
	CreditReversed      bool         // some credit linked to it was reversed
}

// LegsValueDate is the bank value date a transfer's single journal can be posted on: both legs evidenced with the
// same bank value date. differ is set when both carry one and they are not the same day.
func LegsValueDate(debit, credit *TransferLeg) (date string, ok bool, differ bool) {
	if debit == nil || credit == nil || debit.ValueDate == nil || credit.ValueDate == nil {
		return "", false, false
	}
	if *debit.ValueDate != *credit.ValueDate {
		return "", false, true
	}
	return *debit.ValueDate, true, false
}

// ClassifyCloseBlocker says whether a settled cross-entity transfer blocks the close, and from which day. A journal not
// yet posted (the transfer is still SUBMITTED) always does: the money left but the books do not say so. A posted one
// does only when its live legs now disagree, or its credit was reversed with nothing in its place.
func ClassifyCloseBlocker(c CloseCandidate) *TreasuryCloseBlocker {
	b := &TreasuryCloseBlocker{TransferID: c.TransferID, SourceLegalEntityID: c.SourceLegalEntityID,
		TargetLegalEntityID: c.TargetLegalEntityID, Amount: c.Amount, CurrencyCode: c.CurrencyCode}
	if c.Debit != nil {
		b.DebitValueDate = c.Debit.ValueDate
	}
	if c.Credit != nil {
		b.CreditValueDate = c.Credit.ValueDate
	}
	b.AffectsFrom = UTCDate(c.SettledAt).Format(time.DateOnly)
	if c.Debit != nil {
		b.AffectsFrom = c.Debit.BookingDate
		if c.Debit.ValueDate != nil {
			b.AffectsFrom = *c.Debit.ValueDate
		}
	}
	posted := c.Status != TransferSubmitted
	if _, _, differ := LegsValueDate(c.Debit, c.Credit); differ {
		b.Kind = CloseBlockerLegDatesDiffer
		b.AffectsFrom = min(*c.Debit.ValueDate, *c.Credit.ValueDate)
		b.Reason = "the legs settled on different bank value dates and no in-transit policy is approved"
		return b
	}
	switch {
	case !posted:
		b.Kind = CloseBlockerJournalHeld
		switch {
		case c.Debit == nil:
			b.Reason = "the debit leg has no statement evidence"
		case c.Debit.ValueDate == nil:
			b.Reason = "the bank gave no value date for the debit"
		case c.Credit == nil && c.CreditReversed:
			b.Reason = "the linked credit was reversed by Banking; no credit evidences the leg"
		case c.Credit == nil:
			b.Reason = "the credit leg is not evidenced (no confirmed inbound credit linked)"
		case c.Credit.ValueDate == nil:
			b.Reason = "the bank gave no value date for the credit"
		default:
			b.Reason = "both legs are evidenced on the same bank value date; the journal is not posted yet"
		}
		return b
	case c.Credit == nil && c.CreditReversed:
		b.Kind = CloseBlockerCreditReversed
		b.Reason = "the journal was posted on a credit Banking has since reversed; no credit evidences the leg"
		return b
	}
	return nil
}

// ParseThroughDate accepts only a calendar date written YYYY-MM-DD.
func ParseThroughDate(s string) (time.Time, error) {
	d, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return time.Time{}, ErrInvalidThroughDate
	}
	return d, nil
}

// StatementLegEvidence reports whether a payment state carries a statement line's settlement evidence (TR-05c2): a
// booking date and the line. The value date may be unknown.
func StatementLegEvidence(f PaymentFinality) bool {
	return f.SettlementEvidenceReference != nil && *f.SettlementEvidenceReference != "" && f.SettlementBookingDate != nil
}
