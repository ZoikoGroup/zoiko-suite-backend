// Package domain defines the authoritative domain types for bank-reconciliation-svc.
//
// Per docs/architecture/03-microservices.md §10.5, this service owns
// statement matching, reconciliation state, exception queues, and
// reconciliation evidence. Matching is verified against general-ledger-svc's
// real FINALIZED journals (status, legal entity, and net amount all
// cross-checked) — a suggestion may one day be intelligence-assisted, but
// final reconciliation state always remains governed and evidential
// (the spec's critical constraint). Intelligence-assisted suggestion
// scoring is out of scope for v1 — matching here is always an explicit,
// caller-supplied journal_id, verified deterministically.
package domain

import (
	"time"

	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// StatementLineStatus is the reconciliation lifecycle for one ingested bank
// statement line: UNMATCHED -> MATCHED, UNMATCHED -> EXCEPTION, and
// EXCEPTION -> MATCHED once the correct ledger entry is found. MATCHED is
// terminal — unlike purchase-request-svc's fork, an EXCEPTION here is not a
// dead end, it's a queue item that gets resolved.
type StatementLineStatus string

const (
	StatementLineStatusUnmatched StatementLineStatus = "UNMATCHED"
	StatementLineStatusMatched   StatementLineStatus = "MATCHED"
	StatementLineStatusException StatementLineStatus = "EXCEPTION"

	// StatementLineStatusPendingConfirmation is the maker-checker manual-
	// match path's intermediate state: ProposeMatch (maker) sets it,
	// ConfirmMatch (checker, a different principal) advances it to
	// MATCHED. This is additive alongside the original single-actor
	// MatchStatementLine, which is unchanged for backward compatibility.
	StatementLineStatusPendingConfirmation StatementLineStatus = "PENDING_CONFIRMATION"
)

// ValidStatementLineTransitions documents the state machine. Enforcement
// itself lives in the store's atomic conditional UPDATEs, not this map.
var ValidStatementLineTransitions = map[StatementLineStatus][]StatementLineStatus{
	StatementLineStatusUnmatched:           {StatementLineStatusMatched, StatementLineStatusException, StatementLineStatusPendingConfirmation},
	StatementLineStatusException:           {StatementLineStatusMatched, StatementLineStatusPendingConfirmation},
	StatementLineStatusPendingConfirmation: {StatementLineStatusMatched, StatementLineStatusException},
	StatementLineStatusMatched:             {},
}

// StatementLine is one ingested bank statement transaction awaiting
// reconciliation against general-ledger-svc's journal truth.
type StatementLine struct {
	StatementLineID string              `json:"statement_line_id"`
	TenantID        string              `json:"tenant_id"`
	LegalEntityID   string              `json:"legal_entity_id"`
	BankAccountID   string              `json:"bank_account_id"`
	StatementDate   time.Time           `json:"statement_date"`
	Amount          exact.Decimal       `json:"amount"`
	CurrencyCode    string              `json:"currency_code"`
	BankReference   string              `json:"bank_reference"`
	Status          StatementLineStatus `json:"status"`

	// GLCashAccountCode is the general-ledger account code representing this
	// bank account — the piece of information that makes the DIRECTION of a
	// match verifiable (a debit to it is money in, a credit is money out).
	// Nil only for rows ingested before migration 000003; such a line cannot
	// be matched at all rather than being matched on magnitude alone.
	GLCashAccountCode *string `json:"gl_cash_account_code,omitempty"`

	MatchedJournalID     *string    `json:"matched_journal_id,omitempty"`
	MatchedTransactionID *string    `json:"matched_transaction_id,omitempty"`
	MatchedByPrincipalID *string    `json:"matched_by_principal_id,omitempty"`
	MatchedAt            *time.Time `json:"matched_at,omitempty"`

	// MatchedJournalIDs is set instead of MatchedJournalID when this line
	// was matched against two or more journals together (A2b part 2):
	// loaded from statement_line_matched_journals (migration 000015) once
	// the line reaches MATCHED. The two fields are mutually exclusive.
	MatchedJournalIDs []string `json:"matched_journal_ids,omitempty"`

	ExceptionReason      *string    `json:"exception_reason,omitempty"`
	FlaggedByPrincipalID *string    `json:"flagged_by_principal_id,omitempty"`
	FlaggedAt            *time.Time `json:"flagged_at,omitempty"`

	// ProposedJournalID/ProposedByPrincipalID/ProposedAt are the
	// maker-checker manual-match path's "maker" record — set by
	// ProposeMatch, consumed (and cleared into the Matched* fields above)
	// by ConfirmMatch.
	ProposedJournalID     *string    `json:"proposed_journal_id,omitempty"`
	ProposedTransactionID *string    `json:"proposed_transaction_id,omitempty"`
	ProposedByPrincipalID *string    `json:"proposed_by_principal_id,omitempty"`
	ProposedAt            *time.Time `json:"proposed_at,omitempty"`

	// Version is the optimistic-concurrency counter (migration 000034), the ETag of the line.
	Version int64 `json:"version"`

	// ProposedJournalIDs is ProposedJournalID's many-to-one form (A2b part
	// 2): set instead of it while the line is PENDING_CONFIRMATION against
	// two or more journals together. The two fields are mutually exclusive.
	ProposedJournalIDs []string `json:"proposed_journal_ids,omitempty"`

	CorrelationID string    `json:"correlation_id"`
	CreatedAt     time.Time `json:"created_at"`
}

// ReconciliationCertificate is CompleteStatement's persisted evidence —
// append-only, one per (tenant, bank_account, statement_date). See
// migration 000006's own reject_certificate_mutation trigger.
// Migration 000008 adds optional run_id/population_id for the new run model;
// legacy certificates (created before 000008) carry NULL for these fields.
type ReconciliationCertificate struct {
	CertificateID          string    `json:"certificate_id"`
	TenantID               string    `json:"tenant_id"`
	LegalEntityID          string    `json:"legal_entity_id"`
	BankAccountID          string    `json:"bank_account_id"`
	StatementDate          string    `json:"statement_date"`
	MatchedLineCount       int       `json:"matched_line_count"`
	CertifiedByPrincipalID string    `json:"certified_by_principal_id"`
	CertifiedAt            time.Time `json:"certified_at"`
	CorrelationID          string    `json:"correlation_id,omitempty"`
	// Set by CertifyRun (migration 000008); nil for legacy certificates.
	RunID             *string `json:"run_id,omitempty"`
	PopulationID      *string `json:"population_id,omitempty"`
	PopulationVersion int     `json:"population_version,omitempty"`
	// BR-02c: the approved reconciling items (timing differences) this
	// certificate relied on, and their exact total. Zero on older certificates.
	ApprovedReconcilingItemCount  int           `json:"approved_reconciling_item_count"`
	ApprovedReconcilingItemAmount exact.Decimal `json:"approved_reconciling_item_amount"`
	// BR-02b: the balance proof the certificate relied on (closing balance =
	// book balance +/- open approved reconciling items, exactly). Nil on
	// certificates issued before the proof existed.
	BalanceResult             *BalanceResult `json:"balance_result,omitempty"`
	BalanceCurrency           *string        `json:"balance_currency,omitempty"`
	StatementClosingBalance   *exact.Decimal `json:"statement_closing_balance,omitempty"`
	BookBalance               *exact.Decimal `json:"book_balance,omitempty"`
	OpenReconcilingItemCount  *int           `json:"open_reconciling_item_count,omitempty"`
	OpenReconcilingItemAmount *exact.Decimal `json:"open_reconciling_item_amount,omitempty"`
	UnexplainedDifference     *exact.Decimal `json:"unexplained_difference,omitempty"`
}

// EvidenceConflict records a discrepancy between bank-reconciliation-svc's
// MATCHED decision and payment-status-svc's provider-confirmed status.
// Written by bank-reconciliation-svc when it receives a
// payment.status_conflict_raised event. Append-only for OPEN rows;
// ResolveEvidenceConflict transitions OPEN→RESOLVED.
type EvidenceConflict struct {
	ConflictID              string     `json:"conflict_id"`
	TenantID                string     `json:"tenant_id"`
	LegalEntityID           string     `json:"legal_entity_id"`
	RunID                   *string    `json:"run_id,omitempty"`
	PopulationID            *string    `json:"population_id,omitempty"`
	StatementLineID         string     `json:"statement_line_id"`
	MatchedTransactionID    *string    `json:"matched_transaction_id,omitempty"`
	MatchedJournalID        *string    `json:"matched_journal_id,omitempty"`
	PaymentID               string     `json:"payment_id"`
	ProviderRequestID       string     `json:"provider_request_id"`
	BankRecStatus           string     `json:"bank_rec_status"`
	ProviderConfirmedStatus string     `json:"provider_confirmed_status"`
	ConflictType            string     `json:"conflict_type"`
	ConflictReason          string     `json:"conflict_reason"`
	ConflictStatus          string     `json:"conflict_status"`
	SourceEventID           string     `json:"source_event_id"`
	RaisedAt                time.Time  `json:"raised_at"`
	RaisedByPrincipalID     string     `json:"raised_by_principal_id"`
	ResolvedAt              *time.Time `json:"resolved_at,omitempty"`
	ResolvedByPrincipalID   *string    `json:"resolved_by_principal_id,omitempty"`
	ResolutionNote          *string    `json:"resolution_note,omitempty"`
	CorrelationID           string     `json:"correlation_id"`
}

// RaiseEvidenceConflictRequest is the input for raising an evidence conflict.
type RaiseEvidenceConflictRequest struct {
	TenantID                string `json:"tenant_id"`
	LegalEntityID           string `json:"legal_entity_id"`
	StatementLineID         string `json:"statement_line_id"`
	PaymentID               string `json:"payment_id"`
	ProviderRequestID       string `json:"provider_request_id"`
	BankRecStatus           string `json:"bank_rec_status"`
	ProviderConfirmedStatus string `json:"provider_confirmed_status"`
	ConflictReason          string `json:"conflict_reason"`
	SourceEventID           string `json:"source_event_id"`
	CorrelationID           string `json:"correlation_id"`
}

// ResolveEvidenceConflictRequest closes an OPEN conflict after exceptional
// review.
type ResolveEvidenceConflictRequest struct {
	ResolutionNote string `json:"resolution_note"`
}

// ── wire types ───────────────────────────────────────────────────────────────

// CreateStatementLineRequest is the input for ingesting a bank statement line.
//
// TenantID is accepted but is NOT what the row is written under — the
// verified X-Tenant-Id header is. It is kept so a caller that sends a tenant
// disagreeing with its own verified scope is refused outright (403) rather
// than silently having the header substituted, which would hide a real bug in
// the caller. See handler.CreateStatementLine.
type CreateStatementLineRequest struct {
	TenantID      string        `json:"tenant_id"`
	LegalEntityID string        `json:"legal_entity_id"`
	BankAccountID string        `json:"bank_account_id"`
	StatementDate time.Time     `json:"statement_date"`
	Amount        exact.Decimal `json:"amount"`
	CurrencyCode  string        `json:"currency_code"`
	BankReference string        `json:"bank_reference"`
	// GLCashAccountCode is required: without it the direction of any future
	// match against this line is unverifiable. See migration 000003.
	GLCashAccountCode string `json:"gl_cash_account_code"`
	CorrelationID     string `json:"correlation_id"`
}

// MatchStatementLineRequest names the match candidate. transaction_id is
// preferred and refers to a banking-connector-svc canonical transaction.
// journal_id is the deprecated GL-journal path kept for backward
// compatibility — if both are present, transaction_id wins.
//
// journal_ids is that same deprecated journal path's many-to-one extension
// (A2b part 2: ZS-CONTROL-001 section 10's "many-to-one / one-to-many ...
// support split payments, consolidated receipts, fees and settlements with
// explicit allocation") — for a payment booked as two or more journals
// that individually never sum to the line but together do. Mutually
// exclusive with journal_id and transaction_id, and must name 2 or more
// distinct journal ids.
type MatchStatementLineRequest struct {
	TransactionID string   `json:"transaction_id"`        // preferred
	JournalID     string   `json:"journal_id"`            // deprecated: use transaction_id
	JournalIDs    []string `json:"journal_ids,omitempty"` // deprecated path's many-to-one form; 2 or more
}

// FlagExceptionRequest requires a reason — an exception with no stated
// reason isn't a useful queue item for whoever investigates it later.
type FlagExceptionRequest struct {
	Reason string `json:"reason"`
}

// ListStatementLinesFilter contains filters for querying statement lines.
//
// TenantID is always the caller's VERIFIED scope, never a query parameter.
// It used to be read from ?tenant_id, which made the explicit tenant filter
// the store is careful about filter by a value the caller chose.
type ListStatementLinesFilter struct {
	TenantID      string
	BankAccountID string
	StatementDate string
	Status        string
	// JournalIDs, when non-empty, ANDs with BankAccountID/StatementDate/Status
	// exactly like every other field here, and additionally requires the line
	// to name one of these general-ledger-svc journal ids as its matched or
	// proposed counterpart — scalar (single-journal match) or recorded in
	// statement_line_matched_journals (the many-to-one match path, A2b part
	// 2). The expected caller asks with JournalIDs alone. This is the
	// lookup-by-journal-id capability reconciliation-intelligence-svc's A2b
	// part 3 needs to stop proposing a journal that is already somebody
	// else's match or pending proposal: this service is the only one that
	// knows a journal has been claimed, because the claim is recorded here,
	// not on the journal itself.
	JournalIDs []string
	// Limit bounds the page. The register grows by one row per bank
	// transaction, so an unbounded read is a full statement history in one
	// response — and it was the default.
	Limit int
}

// Page bounds for ListStatementLines.
const (
	DefaultListLimit = 200
	MaxListLimit     = 1000
)

// MaxJournalLookupIDs bounds ListStatementLinesFilter.JournalIDs. Each id
// costs one entry in the query's array-membership test; a caller with more
// candidate journals than this must page the lookup in batches rather than
// send one unbounded array.
const MaxJournalLookupIDs = 200

// MaxMatchJournals bounds journal_ids (A2b part 2's many-to-one match
// path): each id costs one general-ledger-svc round trip to verify, so an
// unbounded list would let one request fan out indefinitely.
const MaxMatchJournals = 10

// JournalAllocation is one journal's verified contribution to a many-to-one
// match (A2b part 2): its own signed net cash movement on the statement
// line's cash account, exact, in the line's currency (BR-01). Computed and
// verified once (every journal's own net, summed, must equal the line's
// amount exactly) and then recorded in statement_line_matched_journals as
// the "explicit allocation" evidence ZS-CONTROL-001 section 10 requires —
// never the caller's own claim.
type JournalAllocation struct {
	JournalID string
	NetAmount exact.Decimal
}

// ── errors ───────────────────────────────────────────────────────────────────

type errorString string

func (e errorString) Error() string { return string(e) }

var (
	ErrStatementLineNotFound = errorString("statement line not found")
	ErrInvalidTransition     = errorString("invalid statement line status transition")
	ErrStoreUnavailable      = errorString("bank reconciliation store unavailable")

	ErrAuthorizationDenied             = errorString("authorization denied for this bank reconciliation action")
	ErrAuthorizationServiceUnavailable = errorString("authorization-svc unavailable")

	// ErrIdentityMissing is returned when a mutation request carries no
	// resolved identity (no X-Principal-Id header) — the request never
	// passed through gateway-auth-svc's ForwardAuth verification. Fail
	// closed, same pattern as every other Phase 3 service.
	ErrIdentityMissing = errorString("caller identity missing")

	// ErrLedgerVerificationFailed means general-ledger-svc was reached and
	// answered, but the referenced journal doesn't satisfy the match
	// (not found, not FINALIZED, wrong legal entity, or amount mismatch).
	ErrLedgerVerificationFailed = errorString("ledger verification failed: referenced journal does not satisfy the match")
	// ErrLedgerServiceUnavailable means general-ledger-svc could not be
	// reached or returned an unexpected status — fail closed, never treat
	// as a pass.
	ErrLedgerServiceUnavailable = errorString("general-ledger-svc unavailable")

	ErrCanonicalTransactionNotFound = errorString("canonical transaction not found")
	ErrCanonicalVerificationFailed  = errorString("canonical transaction verification failed")
	ErrBankingConnectorUnavailable  = errorString("banking-connector-svc unavailable")

	// ErrStatementIncomplete means at least one line for the given bank
	// account + statement date is still UNMATCHED.
	ErrStatementIncomplete = errorString("statement has unresolved (UNMATCHED or PENDING_CONFIRMATION) lines")

	// ErrTenantScopeMissing is returned when a request carries no verified
	// tenant scope. Distinguished from "not found" so it answers 401 rather
	// than 404: a caller with no scope at all was being told the row does not
	// exist, which is a different — and reassuring — thing to be told.
	ErrTenantScopeMissing = errorString("caller tenant scope missing")

	// ErrTenantScopeMismatch is returned when a request body names a tenant
	// other than the caller's verified scope.
	ErrTenantScopeMismatch = errorString("tenant_id does not match the caller's verified tenant scope")

	// ErrInvalidIdentifier is returned when an identifier or date is
	// malformed (SQLSTATE 22P02 / 22007 / 22001). Without this the driver
	// error surfaced as 503 store_unavailable — reporting a database outage
	// for what is a caller mistake, and sending the console's health display
	// the wrong signal.
	ErrInvalidIdentifier = errorString("malformed identifier or date")

	// ErrCashAccountUnknown is returned when a statement line has no
	// gl_cash_account_code, so the direction of a proposed match cannot be
	// verified. Refusing is deliberate: the alternative is the magnitude-only
	// comparison that migration 000003 exists to retire, which would accept a
	// payment out as reconciling a receipt in.
	ErrCashAccountUnknown = errorString("statement line has no gl_cash_account_code, so the direction of a match cannot be verified")

	// ErrLegalEntityMismatch is returned when the legal entity a caller was
	// authorized against is not the one the statement lines actually belong
	// to. Without this check the authorization and the resource were
	// independent: a caller could be authorized against an entity it holds
	// rights over and then act on a bank account belonging to another.
	ErrLegalEntityMismatch = errorString("bank account does not belong to the legal entity the caller was authorized against")

	// ErrMatchSelfConfirmation is the maker-checker manual-match path's
	// real dual-control rule: the principal who proposed a match cannot
	// also confirm it.
	ErrMatchSelfConfirmation = errorString("the principal who proposed a match cannot also confirm it")

	// ErrInvalidJournalIDs is returned when journal_ids does not name at
	// least 2 distinct, non-empty journal ids, or names more than
	// MaxMatchJournals — A2b part 2's many-to-one path is for a specific,
	// bounded split, not an open-ended search.
	ErrInvalidJournalIDs = errorString("journal_ids must name between 2 and 10 distinct journal ids")

	// ErrTooManyJournalIDs is returned when ListStatementLinesFilter.JournalIDs
	// names more than MaxJournalLookupIDs — a caller with more candidates must
	// page the lookup in batches.
	ErrTooManyJournalIDs = errorString("journal_ids lookup names more than the maximum allowed journal ids")

	// EvidenceConflict errors.
	ErrConflictNotFound        = errorString("evidence conflict not found")
	ErrConflictAlreadyResolved = errorString("evidence conflict is already resolved")
)
