package domain

import (
	"errors"
	"time"
)

// TR-05c2 (CTO directives ZS-FIN-CTO-002 T8, ZS-FIN-CTO-003 Q18): a payment settled or confirmed by a bank statement
// line keeps that line's booking date, the bank's value date (when the bank gave one) and which line it was. The
// value date is banking-connector-svc's, never derived here: a line without one leaves it unknown.

// EventStatementSettlementEvidenced is the outbox event for a SETTLED payment (settled by a provider or by hand)
// that a statement line has just confirmed: the payment's settlement now has bank dates. A payment the statement
// itself settles announces them on PAYMENT_SETTLED instead.
const EventStatementSettlementEvidenced = "PAYMENT_SETTLEMENT_EVIDENCED"

// ErrInvalidBankDate is a bank date that is not a calendar date written YYYY-MM-DD.
var ErrInvalidBankDate = errors.New("bank date must be a calendar date written YYYY-MM-DD")

const bankDateLayout = "2006-01-02"

// ParseBankDate accepts only a calendar date written YYYY-MM-DD (from 1900), the form banking-connector-svc sends.
func ParseBankDate(s string) (string, error) {
	d, err := time.Parse(bankDateLayout, s)
	if err != nil || d.Year() < 1900 {
		return "", ErrInvalidBankDate
	}
	return s, nil
}

// StatementEvidenceReference names the statement line a settlement rests on, the same text the finality evidence
// records.
func StatementEvidenceReference(statementLineID string) string {
	return "bank-statement-line:" + statementLineID
}

// BookingDate is the statement line's booking date as a calendar date: its posted date in UTC, the day
// banking-connector-svc's own records use (its inbound settlements' booking_date).
func (t StatementTransaction) BookingDate() string {
	return t.TransactionDate.UTC().Format(bankDateLayout)
}
