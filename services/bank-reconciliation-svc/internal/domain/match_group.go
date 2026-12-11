package domain

import (
	"time"

	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// MatchGroupStatus is a BankMatchGroup's lifecycle (BR-03a): PROPOSED ->
// CONFIRMED | REJECTED; CONFIRMED -> REVERSED (an unmatch). A group is never
// edited or deleted; a correction is a reversal and a new group.
type MatchGroupStatus string

const (
	MatchGroupProposed  MatchGroupStatus = "PROPOSED"
	MatchGroupConfirmed MatchGroupStatus = "CONFIRMED"
	MatchGroupRejected  MatchGroupStatus = "REJECTED"
	MatchGroupReversed  MatchGroupStatus = "REVERSED"
)

// How a group was made.
const (
	MatchMethodDirect       = "DIRECT"        // matched in one step (direct route, automatic matching)
	MatchMethodMakerChecker = "MAKER_CHECKER" // proposed by one principal, decided by another
	MatchMethodLegacy       = "LEGACY"        // back-filled from the line columns
	MatchMethodAutomatic    = "AUTOMATIC"     // recorded by the matching engine under the run's pinned rules (BR-04a)
)

// Book-side reference types.
const (
	MatchRefJournal      = "JOURNAL"       // a general-ledger-svc journal
	MatchRefCanonicalTxn = "CANONICAL_TXN" // a BNK-04 canonical transaction (banking-connector-svc)
)

// MatchGroupBankItem is one statement line in a group, with its amount.
type MatchGroupBankItem struct {
	StatementLineID string        `json:"statement_line_id"`
	Amount          exact.Decimal `json:"amount"`
	Active          bool          `json:"active"`
}

// MatchGroupBookItem is one counterpart in a group, with the amount allocated
// to the group ("explicit allocation", ZS-CONTROL-001 §10).
type MatchGroupBookItem struct {
	RefType           string        `json:"ref_type"`
	RefID             string        `json:"ref_id"`
	Amount            exact.Decimal `json:"amount"`
	Active            bool          `json:"active"`
	LegacyDoubleClaim bool          `json:"legacy_double_claim,omitempty"`
}

// MatchGroup is a BankMatchGroup (Banking spec §5, BNK-05: "exact/partial/
// manual match and evidence"; ZS-CONTROL-001 MatchResult: match id, side-A
// refs, side-B refs, rule, differences, result).
type MatchGroup struct {
	MatchGroupID          string           `json:"match_group_id"`
	TenantID              string           `json:"tenant_id"`
	LegalEntityID         string           `json:"legal_entity_id"`
	BankAccountID         string           `json:"bank_account_id"`
	Status                MatchGroupStatus `json:"status"`
	Method                string           `json:"method"`
	BookRefType           string           `json:"book_ref_type"`
	Currency              string           `json:"currency"`
	BankTotal             exact.Decimal    `json:"bank_total"`
	BookTotal             exact.Decimal    `json:"book_total"`
	Difference            exact.Decimal    `json:"difference"`
	ProposedByPrincipalID string           `json:"proposed_by_principal_id"`
	ProposedAt            time.Time        `json:"proposed_at"`
	DecidedByPrincipalID  *string          `json:"decided_by_principal_id,omitempty"`
	DecidedAt             *time.Time       `json:"decided_at,omitempty"`
	DecisionReason        *string          `json:"decision_reason,omitempty"`
	ReversedByPrincipalID *string          `json:"reversed_by_principal_id,omitempty"`
	ReversedAt            *time.Time       `json:"reversed_at,omitempty"`
	ReversalReason        *string          `json:"reversal_reason,omitempty"`
	Source                string           `json:"source"`
	LegacyIssue           *string          `json:"legacy_issue,omitempty"`
	CorrelationID         *string          `json:"correlation_id,omitempty"`
	// Version is the aggregate version the ETag carries (ZS-API-001 §10): advanced by the database on every change.
	Version int64 `json:"version"`
	// BR-04a: the identity of an automatic match. ProposedBy is the human
	// preparer, DecidedBy the human checker (nil for a match the rules
	// confirmed themselves); ExecutedBy is the engine service identity.
	ExecutedByPrincipalID *string              `json:"executed_by_principal_id,omitempty"`
	RunID                 *string              `json:"run_id,omitempty"`
	RuleVersionID         *string              `json:"rule_version_id,omitempty"`
	RulesSHA256           *string              `json:"rules_sha256,omitempty"`
	PassID                *string              `json:"pass_id,omitempty"`
	Confidence            *string              `json:"confidence,omitempty"`
	CreatedAt             time.Time            `json:"created_at"`
	BankItems             []MatchGroupBankItem `json:"bank_items"`
	BookItems             []MatchGroupBookItem `json:"book_items"`
}

// MatchGroupFilter selects groups for ListMatchGroups: exactly one of a
// statement line, a journal or a canonical transaction.
type MatchGroupFilter struct {
	StatementLineID string
	JournalID       string
	TransactionID   string
}

var (
	// ErrCounterpartAlreadyMatched: the journal or canonical transaction is
	// already in an active (proposed or confirmed) match group: a second claim
	// would let one book entry explain two bank lines.
	ErrCounterpartAlreadyMatched = errorString("the journal or transaction is already matched (or proposed) to another statement line; reverse that match first")
	// ErrMatchGroupNotFound: no such group for this tenant.
	ErrMatchGroupNotFound = errorString("match group not found")
	// ErrMatchGroupMissing: a line is in a matched/proposed state but has no
	// live group (inconsistent data; never guessed around).
	ErrMatchGroupMissing = errorString("the statement line has no live match group; the match state is inconsistent")
	// ErrInvalidMatchGroupFilter: ListMatchGroups needs exactly one filter.
	ErrInvalidMatchGroupFilter = errorString("give exactly one of statement_line_id, journal_id or transaction_id")
)

// BR-03b1: multi-line groups (one-to-many and many-to-many within one day's
// frozen population), proposed and decided as a whole.

// MaxMatchGroupLines bounds a multi-line group's bank side.
const MaxMatchGroupLines = 50

// ProposeMatchGroupRequest is POST /v1/match-groups: at least two statement
// lines and their counterparts (journals or canonical transactions, not both),
// every line and counterpart used in full.
type ProposeMatchGroupRequest struct {
	StatementLineIDs []string `json:"statement_line_ids"`
	JournalIDs       []string `json:"journal_ids,omitempty"`
	TransactionIDs   []string `json:"transaction_ids,omitempty"`
}

// MatchGroupDecisionRequest is the body of reject and reverse.
type MatchGroupDecisionRequest struct {
	Reason string `json:"reason"`
}

// MatchGroupRef is one counterpart of a proposed group with the amount it
// contributes (its verified net cash movement, or the transaction amount).
type MatchGroupRef struct {
	RefType string
	RefID   string
	Amount  exact.Decimal
}

var (
	// ErrInvalidMatchGroupRequest: fewer than two lines, too many, duplicates,
	// no counterpart, or journals and transactions mixed.
	ErrInvalidMatchGroupRequest = errorString("a match group needs 2 to 50 distinct statement lines and 1 to 10 distinct journals or transactions (not both)")
	// ErrMatchGroupLinesIncompatible: the lines are not one day's bank side of
	// one account: different legal entity, bank account, currency, statement
	// date, cash account, source statement, or frozen population.
	ErrMatchGroupLinesIncompatible = errorString("the statement lines can't be matched together: they must share legal entity, bank account, currency, statement date, cash account, source and frozen population")
	// ErrMatchGroupUseGroupEndpoint: a line of a multi-line group can't be
	// confirmed on its own.
	ErrMatchGroupUseGroupEndpoint = errorString("the statement line belongs to a multi-line match group; confirm it with POST /v1/match-groups/{id}/confirm")
	// ErrMatchGroupTotalsDiffer: the lines' total is not exactly the
	// counterparts' total (BR-03a/b matches are exact; a difference needs an
	// approved tolerance, BR-03c).
	ErrMatchGroupTotalsDiffer = errorString("the statement lines' total does not equal the counterparts' total exactly")
	// ErrMatchGroupReasonInvalid: a reject or reverse needs a reason of 1 to
	// 500 characters.
	ErrMatchGroupReasonInvalid = errorString("a reason of 1 to 500 characters is required")
)
