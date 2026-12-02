package domain

// BR-11b: the BANK side read from BNK-03 (banking-connector-svc), which owns
// "Statement/source evidence, balances, source IDs and import watermark"
// (Banking spec authority table). bank-reconciliation-svc keeps a projection
// of the statement's lines (one statement_lines row per BNK-03 line id) only
// to hold match state.

import (
	"encoding/json"
	"fmt"

	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// Bank-side source modes (BANK_SIDE_SOURCE).
const (
	// BankSourceLegacy: lines come from this service's own POST
	// /v1/statement-lines register (the pre-BR-11b behaviour).
	BankSourceLegacy = "legacy"
	// BankSourceBNK03: lines come from BNK-03's accepted statement; the
	// ingest route is retired.
	BankSourceBNK03 = "bnk03"
)

// BankLine is one BNK-03 statement line of the run's accepted statement.
type BankLine struct {
	LineID         string // BNK-03 line id: also the projection's statement_line_id
	StatementID    string
	Reference      string
	Amount         exact.Decimal
	Currency       string
	PostedDate     string
	CanonicalTxnID string // the line's active BNK-04 canonical transaction, "" when none
}

// ExcludedStatement is a statement in the run's window that is NOT used:
// QUARANTINED or REJECTED. Recorded with the population (ZS-CONTROL-001 §9:
// exclusions carry criteria and count impact), never silently dropped.
type ExcludedStatement struct {
	StatementID string `json:"statement_id"`
	Status      string `json:"status"`
	LineCount   int    `json:"line_count"`
}

// BankPopulation is the BANK side as read from BNK-03 for one account and
// statement date: exactly one ACCEPTED statement and its lines.
type BankPopulation struct {
	StatementID string
	// BR-02b: the statement's own currency and balances, exactly as BNK-03
	// holds them. Fetch guarantees OpeningBalance + Σ Lines = ClosingBalance
	// and that every line is in Currency.
	Currency       string
	OpeningBalance exact.Decimal
	ClosingBalance exact.Decimal
	Lines          []BankLine
	Excluded       []ExcludedStatement
	// Watermark joins the statements and lines populations' watermarks, so a
	// change to either is a different source state.
	Watermark string
	Source    string
}

var (
	// ErrStatementMissing: BNK-03 has no statement for the account and date
	// ("missing statement days are exceptions", ZS-CONTROL-001 §14).
	ErrStatementMissing = errorString("BNK-03 has no statement for this bank account and date")
	// ErrStatementNotAccepted: the statement is still RECEIVED/VALIDATING
	// (BNK-03: "partial import cannot masquerade as complete").
	ErrStatementNotAccepted = errorString("the BNK-03 statement for this bank account and date is not ACCEPTED yet")
	// ErrStatementAmbiguous: more than one ACCEPTED statement for the account
	// and date; which one is the bank's truth isn't decidable here.
	ErrStatementAmbiguous = errorString("BNK-03 has more than one ACCEPTED statement for this bank account and date")
	// ErrBankSourceUnavailable / Inconsistent / Forbidden: banking-connector-svc
	// could not be read, answered with an untrustworthy population, or refused
	// the principal (BANKING_CONTROL_POPULATION_READ). Fail closed.
	ErrBankSourceUnavailable  = errorString("banking-connector-svc bank population unavailable")
	ErrBankSourceInconsistent = errorString("banking-connector-svc bank population is inconsistent")
	ErrBankSourceForbidden    = errorString("banking-connector-svc refused the bank population read: the principal needs BANKING_CONTROL_POPULATION_READ for this legal entity")
	// ErrBankProjectionConflict: a projected line no longer matches the
	// BNK-03 line it mirrors. BNK-03 lines are immutable, so this is
	// corruption: refused, never overwritten.
	ErrBankProjectionConflict = errorString("a projected statement line no longer matches its BNK-03 line")
	// ErrStatementLinesOwnedByBNK03: in bnk03 mode this service no longer
	// ingests statement lines (Microservices §18: one authoritative owner).
	ErrStatementLinesOwnedByBNK03 = errorString("statement lines are ingested by banking-connector-svc (BNK-03) in this environment; this route is retired")
)

// Values of reconciliation_populations.bank_source (migration 000022).
const (
	BankSourceLegacyLabel = "legacy"
	BankSourceBNK03Label  = "BNK-03"
)

// ExcludedStatements is the JSONB list of statements a population deliberately
// did not use; it scans from and is written as JSON.
type ExcludedStatements []ExcludedStatement

// Scan implements sql.Scanner for the JSONB column.
func (e *ExcludedStatements) Scan(src any) error {
	var b []byte
	switch v := src.(type) {
	case nil:
		*e = ExcludedStatements{}
		return nil
	case []byte:
		b = v
	case string:
		b = []byte(v)
	default:
		return fmt.Errorf("cannot scan %T into ExcludedStatements", src)
	}
	var out []ExcludedStatement
	if err := json.Unmarshal(b, &out); err != nil {
		return err
	}
	if out == nil {
		out = []ExcludedStatement{}
	}
	*e = out
	return nil
}
