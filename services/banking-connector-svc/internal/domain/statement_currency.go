package domain

import (
	"errors"
	"time"
)

// CurrencyRule is what ValidateStatement needs to know about the statement's
// currency (BR-01b): the account currency, and how many minor-unit decimals
// ISO 4217 allows it on the statement date, as currency-registry-svc (REF-02)
// says. Known is false when the registry doesn't know the currency or has no
// minor unit in force on that date: a data problem, so the statement is
// quarantined. A registry that can't be reached is not a CurrencyRule at all
// (ErrCurrencyRegistryUnavailable): validation is retried, never decided.
type CurrencyRule struct {
	Code       string
	MinorUnits int
	Known      bool
}

// StatementCurrencyContext is what the handler reads before validating, to
// resolve the CurrencyRule: the account currency, the statement date (the
// minor units in force then) and the status (only RECEIVED is validated).
type StatementCurrencyContext struct {
	Currency      string
	StatementDate time.Time
	Status        string
}

var (
	// ErrStatementCurrencyInvalid: an amount has more decimals than its
	// currency's minor units, a line is not in the account currency, or the
	// currency itself is unknown. The statement was QUARANTINED with the reason.
	ErrStatementCurrencyInvalid = errors.New("statement amounts do not fit the account currency (ISO 4217 minor units) or a line is in another currency")
	// ErrCurrencyRegistryUnavailable: currency-registry-svc could not be asked;
	// the statement is left RECEIVED for a retry.
	ErrCurrencyRegistryUnavailable = errors.New("currency registry unavailable; the statement was not validated")
	// ErrCurrencyRuleMismatch: the rule passed in is for another currency than
	// the statement's account (a wiring fault, never data).
	ErrCurrencyRuleMismatch = errors.New("currency rule does not match the statement's account currency")
)
