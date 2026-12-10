package domain

// BR-02c: reconciling items. ZS-CONTROL-001 §10: "Timing differences: identify
// as reconciling item with expected clearing date; do not treat as permanent
// mismatch." §14: "Outstanding items: checks/transfers/deposits in transit
// carry expected clearing date and age until cleared." §20: "Clearance
// requires authoritative correction/reclassification/application, not manual
// status-only closure."
//
// Only BOOK-side items can be reconciling items: something already recorded
// in the ledger that the bank hasn't processed yet (a deposit in transit, a
// cheque or transfer not yet presented). The opposite (a bank fee the books
// don't have) is not a timing item; it needs a correcting posting, so it
// stays an exception.

import (
	"strings"
	"time"

	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// Reconciling-item categories. The category must agree with the book item's
// sign (positive = money into the bank account, normal_balance DEBIT).
const (
	// ReconcilingCategoryDepositInTransit: money recorded as received that
	// hasn't reached the bank yet. Positive.
	ReconcilingCategoryDepositInTransit = "DEPOSIT_IN_TRANSIT"
	// ReconcilingCategoryOutstandingPayment: a cheque or transfer issued and
	// recorded that the bank hasn't paid yet. Negative.
	ReconcilingCategoryOutstandingPayment = "OUTSTANDING_PAYMENT"
)

// ReconcilingItemStatus is the authoritative lifecycle. Overdue and age are
// derived on read and never overwrite it (ZS-CONTROL-001 §7).
type ReconcilingItemStatus string

const (
	ReconcilingItemPendingApproval ReconcilingItemStatus = "PENDING_APPROVAL"
	ReconcilingItemApproved        ReconcilingItemStatus = "APPROVED"
	ReconcilingItemRejected        ReconcilingItemStatus = "REJECTED"
	// ReconcilingItemCleared: a later run certified a match of the item's
	// journal to a bank line. Set only by certification, never by a command.
	ReconcilingItemCleared ReconcilingItemStatus = "CLEARED"
)

// ReconcilingItem is one declared timing difference on a frozen BOOK item.
// Amount, currency, journal and date are copied from the frozen book
// population, never from the caller (§10: a manual action "cannot hide amount
// difference").
type ReconcilingItem struct {
	ReconcilingItemID    string                `json:"reconciling_item_id"`
	TenantID             string                `json:"tenant_id"`
	LegalEntityID        string                `json:"legal_entity_id"`
	BankAccountID        string                `json:"bank_account_id"`
	RunID                string                `json:"run_id"`
	PopulationID         string                `json:"population_id"`
	BookRecordID         string                `json:"book_record_id"`
	JournalID            string                `json:"journal_id"`
	Amount               exact.Decimal         `json:"amount"`
	Currency             string                `json:"currency"`
	TransactionDate      string                `json:"transaction_date"`
	Category             string                `json:"category"`
	ExpectedClearingDate string                `json:"expected_clearing_date"`
	Reason               string                `json:"reason"`
	EvidenceRefs         []string              `json:"evidence_refs"`
	Status               ReconcilingItemStatus `json:"status"`
	DeclaredByPrincipal  string                `json:"declared_by_principal_id"`
	DeclaredAt           time.Time             `json:"declared_at"`
	DecidedByPrincipal   *string               `json:"decided_by_principal_id,omitempty"`
	DecidedAt            *time.Time            `json:"decided_at,omitempty"`
	DecisionReason       *string               `json:"decision_reason,omitempty"`
	ClearedByRunID       *string               `json:"cleared_by_run_id,omitempty"`
	ClearedAt            *time.Time            `json:"cleared_at,omitempty"`
	CorrelationID        string                `json:"correlation_id"`
	Version              int                   `json:"version"`

	// Derived on read (Derive), never stored.
	DaysOutstanding int  `json:"days_outstanding"`
	Overdue         bool `json:"overdue"`
}

// Derive sets the read-time aging signals as of now: days since the posting
// while the item is open, and Overdue once an approved item passes its
// expected clearing date without clearing.
func (it *ReconcilingItem) Derive(now time.Time) {
	day := func(s string) (time.Time, bool) {
		t, err := time.Parse("2006-01-02", s)
		return t, err == nil
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	it.DaysOutstanding, it.Overdue = 0, false
	open := it.Status == ReconcilingItemPendingApproval || it.Status == ReconcilingItemApproved
	if posted, ok := day(it.TransactionDate); ok && open && today.After(posted) {
		it.DaysOutstanding = int(today.Sub(posted).Hours() / 24)
	}
	if expected, ok := day(it.ExpectedClearingDate); ok && it.Status == ReconcilingItemApproved && today.After(expected) {
		it.Overdue = true
	}
}

// DeclareReconcilingItemRequest names a frozen, unresolved BOOK item of the
// run and classifies it. It deliberately has no amount.
type DeclareReconcilingItemRequest struct {
	BookRecordID         string   `json:"book_record_id"`
	Category             string   `json:"category"`
	ExpectedClearingDate string   `json:"expected_clearing_date"` // YYYY-MM-DD
	Reason               string   `json:"reason"`
	EvidenceRefs         []string `json:"evidence_refs,omitempty"`
	CorrelationID        string   `json:"correlation_id"`
}

// DecideReconcilingItemRequest approves or rejects a pending item. A
// rejection needs a reason.
type DecideReconcilingItemRequest struct {
	Reason string `json:"reason,omitempty"`
}

// ReconcilingItemFilter lists items by run or by bank account, optionally by
// status. At least one of RunID / BankAccountID is required.
type ReconcilingItemFilter struct {
	RunID         string
	LegalEntityID string
	BankAccountID string
	Status        ReconcilingItemStatus
	Limit         int
}

const (
	maxReconcilingReasonLen  = 2000
	maxReconcilingEvidence   = 20
	maxReconcilingEvidenceID = 255
)

// ValidateDeclaration checks the request on its own, and against the frozen
// book item's amount and the run's statement date: the category must exist
// and agree with the sign, the clearing date can't precede the statement date,
// and the reason must say something.
func ValidateDeclaration(req DeclareReconcilingItemRequest, amount exact.Decimal, statementDate string) error {
	switch req.Category {
	case ReconcilingCategoryDepositInTransit:
		if amount.Sign() <= 0 {
			return ErrReconcilingItemInvalid.with("a deposit in transit is money into the account; this book item is not")
		}
	case ReconcilingCategoryOutstandingPayment:
		if amount.Sign() >= 0 {
			return ErrReconcilingItemInvalid.with("an outstanding payment is money out of the account; this book item is not")
		}
	default:
		return ErrReconcilingItemInvalid.with("category must be DEPOSIT_IN_TRANSIT or OUTSTANDING_PAYMENT")
	}
	expected, err := time.Parse("2006-01-02", req.ExpectedClearingDate)
	if err != nil || expected.Format("2006-01-02") != req.ExpectedClearingDate {
		return ErrReconcilingItemInvalid.with("expected_clearing_date must be YYYY-MM-DD")
	}
	if req.ExpectedClearingDate < statementDate {
		return ErrReconcilingItemInvalid.with("expected_clearing_date can't be before the statement date")
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" || len(reason) > maxReconcilingReasonLen {
		return ErrReconcilingItemInvalid.with("reason is required (at most 2000 characters)")
	}
	if len(req.EvidenceRefs) > maxReconcilingEvidence {
		return ErrReconcilingItemInvalid.with("at most 20 evidence_refs")
	}
	for _, ref := range req.EvidenceRefs {
		if strings.TrimSpace(ref) == "" || len(ref) > maxReconcilingEvidenceID {
			return ErrReconcilingItemInvalid.with("each evidence_ref must be 1-255 characters")
		}
	}
	return nil
}

var (
	// ErrReconcilingItemInvalid: the declaration or decision is malformed.
	ErrReconcilingItemInvalid = detailedError("invalid reconciling item")
	// ErrReconcilingItemNotUnresolved: the named record isn't an unmatched
	// BOOK item of this run's frozen population.
	ErrReconcilingItemNotUnresolved = errorString("the record is not an unmatched book item of this run's frozen population")
	// ErrReconcilingItemExists: the book item already has a live (pending,
	// approved or cleared) declaration.
	ErrReconcilingItemExists = errorString("this book item already has a reconciling item")
	// ErrReconcilingItemNotFound: no such item in the tenant.
	ErrReconcilingItemNotFound = errorString("reconciling item not found")
	// ErrReconcilingItemSelfApproval: maker-checker; the declarer can't decide.
	ErrReconcilingItemSelfApproval = errorString("the principal who declared a reconciling item can't approve or reject it")
	// ErrReconcilingItemInvalidTransition: the item isn't pending (or the run
	// is closed), so it can't be decided.
	ErrReconcilingItemInvalidTransition = errorString("the reconciling item can't make that transition")
	// ErrReconcilingItemRunClosed: the run is certified or superseded; its
	// population can no longer be explained.
	ErrReconcilingItemRunClosed = errorString("the run is certified or superseded")
	// ErrReconcilingItemsPending: CTO directive D2.3, "certification must reject pending approval items": an item
	// nobody has approved or rejected is unexplained, whatever the policy tolerance.
	ErrReconcilingItemsPending = errorString("one or more reconciling items are still pending approval; approve or reject them before certifying")
	// ErrPredecessorChainIncomplete: CTO directive D2.2, "do not silently skip missing runs": the run carries an item
	// forward across a day this service saw a statement or a run for that has no CERTIFIED run.
	ErrPredecessorChainIncomplete = errorString("the carried-forward chain is incomplete: a day between the item's origin and this run has a statement or run but no certified run")
	// ErrReconcilingItemJournalInUse: CTO directive D2.4, no double counting: the journal is already matched to a
	// bank line, or already explained by another live reconciling item.
	ErrReconcilingItemJournalInUse = errorString("the book item's journal is already matched, or already explained by another reconciling item")
)

// detailedError is an error kind that can carry a specific reason while
// still matching itself with errors.Is.
type detailedError string

func (e detailedError) Error() string { return string(e) }

func (e detailedError) with(detail string) error { return detailError{kind: e, detail: detail} }

type detailError struct {
	kind   detailedError
	detail string
}

func (d detailError) Error() string { return string(d.kind) + ": " + d.detail }

func (d detailError) Is(target error) bool { return target == error(d.kind) }
