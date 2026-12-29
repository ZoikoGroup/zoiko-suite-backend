package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// BNK-09 Treasury Transfer: a real maker-checker flow replacing the old
// InitiateTransfer, which only moved two internal cash_balances rows and
// called nothing external. PENDING_APPROVAL is the maker's initial state;
// APPROVED means the checker has signed off; SUBMITTED means
// payment-initiation-adapter-svc (BNK-06) has accepted the payment
// attempt; LEDGER_POSTED/INTERCOMPANY_PAIRED are cross-entity-only
// intermediate states; COMPLETED and REJECTED are terminal — see
// migration 000004's own reject_terminal_transfer_mutation trigger.
const (
	// TransferDraft is the doc's own first state ("Draft -> PendingApproval
	// -> ..."), reachable only when a caller opts in via
	// CreateTreasuryTransferParams.SaveAsDraft — CreateTreasuryTransfer's
	// default (unset) behavior is UNCHANGED for backward compatibility,
	// same posture as migration 000003's BNK-01 default.
	TransferDraft           = "DRAFT"
	TransferPendingApproval = "PENDING_APPROVAL"
	TransferApproved        = "APPROVED"
	// TransferAuthorized is the doc's own additional dual-control step
	// ("Approved/Authorized" in the doc's state model), required only for
	// cross-entity transfers — see AuthorizeTreasuryTransfer/
	// CanAuthorizeTransfer. Same-entity transfers skip straight from
	// APPROVED to SUBMITTED, unchanged from before this state existed.
	TransferAuthorized         = "AUTHORIZED"
	TransferSubmitted          = "SUBMITTED"
	TransferLedgerPosted       = "LEDGER_POSTED"
	TransferIntercompanyPaired = "INTERCOMPANY_PAIRED"
	TransferCompleted          = "COMPLETED"
	TransferRejected           = "REJECTED"
	// TransferReturned is reached when a transfer that already reached the
	// bank (SUBMITTED/LEDGER_POSTED/INTERCOMPANY_PAIRED) comes back
	// unexecuted — not terminal; ResolveTreasuryTransfer moves it onward.
	TransferReturned = "RETURNED"
	// TransferCancelled is reachable only before the bank ever saw the
	// transfer (DRAFT/PENDING_APPROVAL/APPROVED) via CancelBeforeSubmission,
	// or from RETURNED via ResolveTreasuryTransfer's "cancel" outcome —
	// terminal either way.
	TransferCancelled = "CANCELLED"
)

func CanApproveTransfer(status string) bool { return status == TransferPendingApproval }
func CanRejectTransfer(status string) bool  { return status == TransferPendingApproval }

// CanAuthorizeTransfer: only APPROVED, and only for cross-entity
// transfers — same-entity transfers have no "Authorized" step at all
// (they go straight from APPROVED to submission), matching the doc's own
// SoD line tying the extra dual-control step specifically to cross-entity
// movement, not a universal requirement.
func CanAuthorizeTransfer(status string, isCrossEntity bool) bool {
	return status == TransferApproved && isCrossEntity
}

// CanAmendTransfer/CanSubmitTransferForApproval: DRAFT-only. There is no
// approval yet to invalidate at this stage, which is what keeps the doc's
// SoD rule ("amount/date change invalidates approval") moot for these —
// amending is only ever legal before any approval exists.
func CanAmendTransfer(status string) bool             { return status == TransferDraft }
func CanSubmitTransferForApproval(status string) bool { return status == TransferDraft }

// CanCancelBeforeSubmission: anything strictly before the bank has seen
// the transfer — DRAFT, PENDING_APPROVAL, APPROVED, or AUTHORIZED (but
// not yet SUBMITTED).
func CanCancelBeforeSubmission(status string) bool {
	switch status {
	case TransferDraft, TransferPendingApproval, TransferApproved, TransferAuthorized:
		return true
	default:
		return false
	}
}

// CanMarkTransferReturned: only once the bank has actually seen it.
func CanMarkTransferReturned(status string) bool {
	switch status {
	case TransferSubmitted, TransferLedgerPosted, TransferIntercompanyPaired:
		return true
	default:
		return false
	}
}

func CanResolveTransfer(status string) bool { return status == TransferReturned }

// CanExecuteTransfer gates ExecuteTreasuryTransfer, which is a resumable
// saga driver — every non-terminal, post-approval status is a legal entry
// point, since the handler picks up from wherever the transfer currently
// is rather than requiring one specific status.
// Accounting bases of a transfer's journal (T8, ZS-FIN-CTO-002).
const (
	AccountingBasisSettlement = "SETTLEMENT"
	AccountingBasisSubmission = "SUBMISSION"
)

// AwaitingSettlement reports whether the transfer has been sent to the bank
// and BNK-07 has not yet reported it settled. Until then no accounting
// consequence is recorded for a cross-entity transfer (T8 containment).
func AwaitingSettlement(t *TreasuryTransfer) bool {
	if t.SettledAt != nil {
		return false
	}
	switch t.Status {
	case TransferSubmitted, TransferLedgerPosted, TransferIntercompanyPaired:
		return true
	}
	return false
}

// AuthorizationNotIndependent reports a cross-entity transfer that is
// AUTHORIZED (not yet sent) by the same person who approved it. T14 makes
// that impossible from now on; this finds the ones authorized before it.
// After submission it no longer matters: the money has moved and the ledger
// steps must still record it.
func AuthorizationNotIndependent(t *TreasuryTransfer) bool {
	return t.IsCrossEntity && t.Status == TransferAuthorized &&
		t.AuthorizerPrincipalID != "" && t.AuthorizerPrincipalID == t.CheckerPrincipalID
}

func CanExecuteTransfer(status string) bool {
	switch status {
	case TransferApproved, TransferAuthorized, TransferSubmitted, TransferLedgerPosted, TransferIntercompanyPaired:
		return true
	default:
		return false
	}
}

type TreasuryTransfer struct {
	TransferID          string  `json:"transfer_id"`
	TenantID            string  `json:"tenant_id"`
	SourceBankAccountID string  `json:"source_bank_account_id"`
	TargetBankAccountID string  `json:"target_bank_account_id"`
	Amount              Decimal `json:"amount"`
	CurrencyCode        string  `json:"currency_code"`
	CorrelationID       string  `json:"correlation_id,omitempty"`
	IsCrossEntity       bool    `json:"is_cross_entity"`
	ProtectedFieldHash  string  `json:"-"`
	Status              string  `json:"status"`
	MakerPrincipalID    string  `json:"maker_principal_id"`
	CheckerPrincipalID  string  `json:"checker_principal_id,omitempty"`
	// AuthorizerPrincipalID is set by AuthorizeTreasuryTransfer — the
	// doc's own additional dual-control step, required only for
	// cross-entity transfers ("cross-entity transfers may require
	// dual-entity/controller approval"). Empty for same-entity transfers,
	// which skip this step entirely.
	AuthorizerPrincipalID string `json:"authorizer_principal_id,omitempty"`
	RejectReason          string `json:"reject_reason,omitempty"`
	PaymentAttemptID      string `json:"payment_attempt_id,omitempty"`
	SourceJournalID       string `json:"source_journal_id,omitempty"`
	IntercompanyEntryID   string `json:"intercompany_entry_id,omitempty"`
	CancelReason          string `json:"cancel_reason,omitempty"`
	ReturnReason          string `json:"return_reason,omitempty"`
	ResolutionNote        string `json:"resolution_note,omitempty"`
	// TR-05: the BNK-07 settlement evidence. A transfer is COMPLETED only
	// once it is on file; nil SettledAt on a COMPLETED transfer means it
	// was completed before TR-05, at submission, without evidence.
	SettledAt                *time.Time `json:"settled_at,omitempty"`
	SettlementPaymentID      string     `json:"settlement_payment_id,omitempty"`
	SettlementFinalitySource string     `json:"settlement_finality_source,omitempty"`
	// AccountingBasis says when the transfer's journal was posted (T8,
	// ZS-FIN-CTO-002): SETTLEMENT, after BNK-07's settlement evidence was on
	// file, or SUBMISSION, before that rule, when Execute posted on BNK-06's
	// SUBMITTED. Empty while the transfer has no journal.
	AccountingBasis string `json:"accounting_basis,omitempty"`
	// TR-06: each resubmission sends a new payment, generation n
	// (TransferPaymentKey). ReturnSource says who recorded the return:
	// BNK-07 (the payment is resolved) or an operator (it may not be).
	// PriorPaymentOpen holds the next payment until BNK-07 resolves the
	// previous one (ZS-SVC-E-001 §2 invariant 16).
	PaymentGeneration int       `json:"payment_generation"`
	ReturnSource      string    `json:"return_source,omitempty"`
	PriorPaymentOpen  bool      `json:"prior_payment_open,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`

	// TR-15: the value date (YYYY-MM-DD) and purpose the approval binds
	// (§2 invariant 21). Empty on a transfer created before TR-15, which
	// executes on submission.
	ValueDate string `json:"value_date,omitempty"`
	Purpose   string `json:"purpose,omitempty"`

	// TransferType (ZS-FIN-CTO-003 Q1) is the governed type; empty for a transfer raised before it (not approvable).
	// The enablement ids are the register entries its approval relied on (Q1: revoking one blocks its release).
	TransferType           string `json:"transfer_type,omitempty"`
	SourceTypeEnablementID string `json:"source_type_enablement_id,omitempty"`
	TargetTypeEnablementID string `json:"target_type_enablement_id,omitempty"`

	// SubmittedByPrincipalID (Q3) is who released the transfer to the bank; empty before release or before 000033.
	SubmittedByPrincipalID string `json:"submitted_by_principal_id,omitempty"`

	// ChargeBearer is the maker's choice (OUR, SHA, BEN; ZS-FIN-CTO-003 Q7). The fee basis is fixed at approval: the
	// policy it relied on, the cap, what the payer may be debited beyond the principal (reserved with it) and the
	// maximum payer debit. Empty before approval.
	ChargeBearer         string  `json:"charge_bearer,omitempty"`
	FeePolicyID          string  `json:"fee_policy_id,omitempty"`
	FeeMethod            string  `json:"fee_method,omitempty"`
	MaxFee               Decimal `json:"max_fee,omitempty"`
	AdditionalPayerDebit Decimal `json:"additional_payer_debit,omitempty"`
	MaxPayerDebit        Decimal `json:"max_payer_debit,omitempty"`

	// TR-15b4b (ZS-FIN-CTO-003 Q4): the certified rail calendar profile (banking-connector-svc B19) the approval relied
	// on, and the one in force when the payment was released. Empty before approval or release, and for transfers
	// approved or released before 000039.
	ApprovalRailProfileID     string `json:"approval_rail_profile_id,omitempty"`
	ApprovalRailProfileDigest string `json:"approval_rail_profile_digest,omitempty"`
	DispatchRailProfileID     string `json:"dispatch_rail_profile_id,omitempty"`
	DispatchRailProfileDigest string `json:"dispatch_rail_profile_digest,omitempty"`
}

// ApprovalRail and DispatchRail are the rail calendar evidence the transfer's approval and release bound.
func (t *TreasuryTransfer) ApprovalRail() RailCalendarEvidence {
	return RailCalendarEvidence{ProfileID: t.ApprovalRailProfileID, ProfileDigest: t.ApprovalRailProfileDigest}
}

func (t *TreasuryTransfer) DispatchRail() RailCalendarEvidence {
	return RailCalendarEvidence{ProfileID: t.DispatchRailProfileID, ProfileDigest: t.DispatchRailProfileDigest}
}

// PaymentFinality is what payment-status-svc (BNK-07) reports about the
// payment of a treasury transfer: its canonical execution status, whether
// provider and bank evidence still disagree, and the evidence identity.
// TR-05.
type PaymentFinality struct {
	TransferID      string
	Generation      int // the payment generation the report is about (TR-06)
	PaymentID       string
	Status          string // BNK-07 ExecutionStatus: SETTLED, REJECTED, RETURNED, CANCELLED, ...
	HasOpenConflict bool
	FinalitySource  string
	ObservedAt      time.Time // BNK-07's UpdatedAt for the state
	// SourceEventID and SourcePayloadHash identify the BNK-07 event that carried the report (TR-05e: a return is
	// linked to the event that reported it).
	SourceEventID     string
	SourcePayloadHash string

	// TR-05c3: the statement line's settlement evidence payment-status-svc carries (TR-05c2), when a statement line
	// settled or confirmed the payment. The value date is the bank's; nil when the bank gave none.
	SettlementBookingDate       *string
	SettlementValueDate         *string
	SettlementEvidenceReference *string
}

// Who recorded a transfer's return (TR-06).
const (
	ReturnSourceBank     = "BNK-07"
	ReturnSourceOperator = "OPERATOR"
)

// transferSourcePrefix is the SourceReference prefix of a treasury
// transfer's BNK-06 attempts, which BNK-07 carries on.
const transferSourcePrefix = "treasury-transfer:"

// TransferPaymentKey is the identity of a transfer's payment generation at
// BNK-06: its idempotency key and authorization id, and, prefixed, its
// source reference. Generation 1 is the transfer id itself, as before
// TR-06, so existing attempts keep their keys; generation n > 1 is
// "<transfer_id>:<n>".
func TransferPaymentKey(transferID string, generation int) string {
	if generation <= 1 {
		return transferID
	}
	return transferID + ":" + strconv.Itoa(generation)
}

// TransferSourceReference is the BNK-06 source reference of a transfer's
// payment generation.
func TransferSourceReference(transferID string, generation int) string {
	return transferSourcePrefix + TransferPaymentKey(transferID, generation)
}

// ParseTransferPaymentKey is TransferPaymentKey's inverse. ok is false for
// an empty id or a generation that is not a whole number above 1.
func ParseTransferPaymentKey(key string) (transferID string, generation int, ok bool) {
	transferID, gen, hasGen := strings.Cut(key, ":")
	if transferID == "" {
		return "", 0, false
	}
	if !hasGen {
		return transferID, 1, true
	}
	n, err := strconv.Atoi(gen)
	if err != nil || n <= 1 || strconv.Itoa(n) != gen {
		return "", 0, false
	}
	return transferID, n, true
}

// ParseTransferSourceReference reads a BNK-06/BNK-07 source reference. ok
// is false when it is not a treasury transfer's.
func ParseTransferSourceReference(ref string) (transferID string, generation int, ok bool) {
	key, isTransfer := strings.CutPrefix(ref, transferSourcePrefix)
	if !isTransfer {
		return "", 0, false
	}
	return ParseTransferPaymentKey(key)
}

// BNK-07 execution statuses treasury acts on (payment-status-svc
// internal/domain/types.go).
const (
	PaymentSettled   = "SETTLED"
	PaymentRejected  = "REJECTED"
	PaymentReturned  = "RETURNED"
	PaymentCancelled = "CANCELLED"
)

type CreateTreasuryTransferParams struct {
	TenantID, SourceBankAccountID, TargetBankAccountID string
	Amount                                             Decimal
	CurrencyCode                                       string
	ValueDate, Purpose                                 string // TR-15, validated by ValidateTransferSubject
	TransferType                                       string // ZS-FIN-CTO-003 Q1; optional until approval
	ChargeBearer                                       string // ZS-FIN-CTO-003 Q7; optional until approval
	IsCrossEntity                                      bool
	CorrelationID                                      string
	MakerPrincipalID                                   string
	// SaveAsDraft creates the transfer in DRAFT instead of the default
	// PENDING_APPROVAL — opt-in only, see TransferDraft's own doc comment.
	SaveAsDraft bool
}

type ApproveTreasuryTransferParams struct {
	TenantID, TransferID, CheckerPrincipalID string
	// Rail (TR-15b4b) is the certified rail calendar profile the value date was checked against; required to approve.
	Rail RailCalendarEvidence
	// At (TR-15b4c) is the instant the approval was decided at, the one the calendar was asked at (zero: now).
	At time.Time
}

type AuthorizeTreasuryTransferParams struct {
	TenantID, TransferID, AuthorizerPrincipalID string
}

// ListTransfersParams is ListTransfers' filter/pagination input —
// legal_entity_id/status are optional filters (empty = unfiltered).
type ListTransfersParams struct {
	TenantID, LegalEntityID, Status string
	Limit, Offset                   int
}

type RejectTreasuryTransferParams struct {
	TenantID, TransferID, CheckerPrincipalID, Reason string
}

// AmendTreasuryTransferParams: only the maker may amend, and only while
// still DRAFT. Every protected field is re-suppliable — the store
// recomputes protected_field_hash from the amended values. IsCrossEntity
// is re-derived by the handler from the amended accounts' legal entities,
// exactly as CreateTreasuryTransfer derives it, so changing an account
// can never leave a cross-entity movement classified as same-entity.
type AmendTreasuryTransferParams struct {
	TenantID, TransferID                     string
	SourceBankAccountID, TargetBankAccountID string
	Amount                                   Decimal
	CurrencyCode                             string
	ValueDate, Purpose                       string // TR-15, validated by ValidateTransferSubject
	TransferType                             string // ZS-FIN-CTO-003 Q1
	ChargeBearer                             string // ZS-FIN-CTO-003 Q7
	IsCrossEntity                            bool
	ActorPrincipalID                         string
}

type SubmitTransferForApprovalParams struct {
	TenantID, TransferID, ActorPrincipalID string
}

// CancelBeforeSubmissionParams: only the maker may cancel their own
// transfer, matching the doc's command name exactly.
type CancelBeforeSubmissionParams struct {
	TenantID, TransferID, Reason, ActorPrincipalID string
}

// MarkTransferReturnedParams is an operator action (not maker-restricted)
// recording that the bank returned an already-submitted transfer
// unexecuted — the real trigger for the doc's TreasuryTransferReturned
// event.
type MarkTransferReturnedParams struct {
	TenantID, TransferID, Reason, ActorPrincipalID string
}

// ResolveTreasuryTransferParams: Resolution is "RESUBMIT" (back to
// PENDING_APPROVAL for a fresh maker-checker cycle — the prior approval
// is gone, the payment/ledger/intercompany correlation ids from the
// returned attempt are cleared) or "CANCEL" (-> CANCELLED, abandoned for
// good).
type ResolveTreasuryTransferParams struct {
	TenantID, TransferID, Resolution, Note, ActorPrincipalID string
}

const (
	ResolutionResubmit = "RESUBMIT"
	ResolutionCancel   = "CANCEL"
)

var (
	ErrTransferNotFound          = errorString("treasury transfer not found")
	ErrInvalidTransferTransition = errorString("treasury transfer is not in a state that permits this action")
	ErrTransferSelfApproval      = errorString("the principal who created a treasury transfer cannot also approve it")
	// ErrTransferSelfAuthorization backs AuthorizeTreasuryTransfer's own
	// SoD check — the doc's literal words: "Maker cannot authorize own
	// transfer where policy applies."
	ErrTransferSelfAuthorization = errorString("the principal who created a treasury transfer cannot also authorize it")
	// ErrTransferAuthorizerIsApprover: ZS-FIN-CTO-002 T14 (tracker TR-16c),
	// the maker, the approver and the authorizer of a cross-entity transfer
	// are three different people.
	ErrTransferAuthorizerIsApprover = errorString("the principal who approved a cross-entity treasury transfer cannot also authorize it")
	// ErrTransferAuthorizationNotIndependent: a cross-entity transfer
	// authorized before T14 by the person who approved it is not sent. The
	// maker cancels it and raises a new one; there is no re-authorization.
	ErrTransferAuthorizationNotIndependent = errorString("this cross-entity treasury transfer was authorized by the person who approved it and cannot be sent; cancel it and raise a new one")
	// ErrCrossEntityTransferRequiresAuthorization backs ExecuteTreasuryTransfer:
	// a cross-entity transfer sitting APPROVED cannot be submitted directly
	// — AuthorizeTreasuryTransfer must run first. Same-entity transfers
	// never hit this; CanAuthorizeTransfer only applies to cross-entity.
	ErrCrossEntityTransferRequiresAuthorization = errorString("cross-entity treasury transfers require AuthorizeTreasuryTransfer before they can be submitted")
	ErrTransferHashMismatch                     = errorString("treasury transfer's protected fields do not match their state at creation")
	ErrPaymentAdapterUnavailable                = errorString("payment-initiation-adapter-svc unavailable")
	ErrPaymentRejected                          = errorString("payment-initiation-adapter-svc rejected the payment attempt")
	ErrGLServiceUnavailable                     = errorString("general-ledger-svc unavailable")
	ErrIntercompanyServiceUnavailable           = errorString("intercompany-accounting-svc unavailable")

	// ErrPaymentRefused: TR-07. BNK-06 refused to prepare the attempt (a 4xx
	// such as an amount it cannot carry, or another live attempt for the
	// same approval). Definitive: retrying the same transfer will not help.
	ErrPaymentRefused = errorString("payment-initiation-adapter-svc refused the payment")

	// ErrOnlyMakerMayModifyTransfer backs AmendTreasuryTransfer,
	// SubmitTransferForApproval and CancelBeforeSubmission — the doc names
	// these as the maker's own commands over their own not-yet-approved
	// transfer; a different principal has no legitimate reason to invoke
	// them (contrast with checker-only ApproveTreasuryTransfer/
	// RejectTreasuryTransfer, which enforce the opposite direction).
	ErrOnlyMakerMayModifyTransfer = errorString("only the principal who created this treasury transfer may amend, submit for approval, or cancel it")
	ErrInvalidResolution          = errorString("resolution must be RESUBMIT or CANCEL")
)

// TR-15 (A26): the value date and purpose of a transfer. ZS-SVC-E-001 BNK-09
// required inputs include "value date; purpose"; §2 invariant 21 binds them
// into the authorization.
var (
	ErrValueDateInvalid = errorString("value_date must be a date, YYYY-MM-DD")
	// ErrValueDatePassed: a value date before today in every time zone in
	// use (TR-15b4c, B55; before, the UTC day) at create, amend, approval or
	// execution. One that has passed only in the paying rail's time zone is
	// the rail calendar's refusal (rail_date_in_past). An approved transfer
	// whose value date has passed is not sent; it is cancelled and created
	// again.
	ErrValueDatePassed = errorString("value_date has passed")
	ErrPurposeRequired = errorString("purpose is required, at most 500 characters")
	// ErrCrossCurrencyTransfer: the transfer's currency is not the currency
	// of both accounts. Cross-currency transfers need a requested FX/rate
	// basis and an FX quote (BNK-09), which this service does not have yet,
	// so they are refused rather than sent as a same-currency payment.
	ErrCrossCurrencyTransfer = errorString("the transfer currency must be the currency of both accounts; cross-currency transfers are not supported")
)

// MaxTransferPurposeLength is the purpose column's limit (migration 000022).
const MaxTransferPurposeLength = 500

// ValidateTransferSubject checks a new or amended transfer's value date and
// purpose and returns them normalized: the date as YYYY-MM-DD, the purpose
// trimmed. A value date that is before today in every time zone in use at
// now is refused (TR-15b4c: a draft asks no calendar, so a date still today
// somewhere is kept; approval asks the paying rail's calendar). There is no
// upper bound: the rail calendar refuses a date it does not cover.
func ValidateTransferSubject(valueDate, purpose string, now time.Time) (string, string, error) {
	d, err := time.Parse(time.DateOnly, strings.TrimSpace(valueDate))
	if err != nil {
		return "", "", ErrValueDateInvalid
	}
	if d.Before(dateAt(now, LastZoneOffset)) {
		return "", "", ErrValueDatePassed
	}
	purpose = strings.TrimSpace(purpose)
	if purpose == "" || utf8.RuneCountInString(purpose) > MaxTransferPurposeLength {
		return "", "", ErrPurposeRequired
	}
	return d.Format(time.DateOnly), purpose, nil
}

// UTCDate is t's calendar date in UTC, at midnight.
func UTCDate(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// TransferFingerprint (Wave 11b) is treasury-svc's own analogue of
// payment-proposal-svc's GetFingerprint (payment-proposal-svc/internal/
// handler/handler.go:663-684): a live, re-derivable hash of "the approved
// transfer subject" that payment-initiation-adapter-svc's PrepareAttempt
// (Wave 11a) independently re-fetches and compares by TransferID, instead
// of trusting a caller-supplied fingerprint outright — closing the
// AuthorizationSource carve-out Wave 11a left open for BNK-09-originated
// attempts.
//
// Field set decision: the doc names no concrete field set for BNK-09's
// own fingerprint. Rather than invent an unrelated design, this reuses
// exactly the fields ApproveTreasuryTransfer's own existing
// protected_field_hash already protects (Amount, CurrencyCode,
// SourceBankAccountID, TargetBankAccountID — see pg_store.go's
// protectedFieldHash), plus the transfer's identity (TransferID, Status)
// and the checker's identity (CheckerPrincipalID stands in for the plan's
// candidate "ApprovedByPrincipalID" — there is no separate
// approved_by_principal_id/approved_at column on treasury_transfers, and
// checker_principal_id/status/updated_at together are what the table
// actually records about approval, so this hashes what is real rather
// than adding columns to match a hypothetical field list). Algorithm/
// encoding mirrors payment-proposal-svc's GetFingerprint exactly:
// sha256 over the pipe-joined fields, hex-encoded, "sha256:" prefixed.
// Amount is formatted to 4 decimal places (not proposal-svc's 2) to match
// this table's own NUMERIC(20,4) precision. It is formatted from the exact
// Decimal, not a float64.
//
// Compatibility: the fingerprint is live, never stored by treasury-svc.
// payment-initiation-adapter-svc re-fetches this endpoint and compares the
// string it was given, so both sides always use the current algorithm; it
// does not hardcode the old %.4f rendering. An attempt already prepared
// before this deploy keeps executing without re-verification. A repeated
// PrepareAttempt carrying an old fingerprint fails closed rather than
// silently accepting a different value, which is the safe direction.
//
// TR-15: the value date and purpose are part of it (§2 invariant 21), the
// purpose last because it is free text. A transfer created before TR-15 has
// neither and keeps its earlier fingerprint, so a payment prepared just
// before the deploy still verifies just after it.
func TransferFingerprint(t *TreasuryTransfer) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%s|%s|%s|%s",
		t.TransferID, t.Status, t.Amount.MoneyText(), t.CurrencyCode, t.SourceBankAccountID, t.TargetBankAccountID, t.CheckerPrincipalID)
	if t.ValueDate != "" || t.Purpose != "" {
		fmt.Fprintf(h, "|%s|%s", t.ValueDate, t.Purpose)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}
