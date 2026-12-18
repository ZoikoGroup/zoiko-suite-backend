// Package domain defines the authoritative domain types for
// payment-initiation-adapter-svc — BNK-06 of the Banking, Cash & Treasury
// baseline. Its job per spec: "Transmit an already approved payment
// instruction to a bank/PSP through a durable, idempotent external attempt
// while preserving exact authorization subject and provider evidence."
//
// THE PROVIDER ADAPTER BOUNDARY — read before anything else. The Banking
// spec itself names "Provider Adapter" as a dependency of BNK-06 but never
// gives it its own numbered section or contract anywhere in the spec set —
// it is the genuinely pluggable point where a real bank/PSP integration
// (a specific bank's API, a SWIFT gateway, a payment processor's SDK,
// real credentials) would be implemented. This service defines that
// boundary as a real Go interface (ProviderAdapter) and ships a real,
// working, clearly-labeled StubProviderAdapter behind it — deterministic,
// simulates the full range of real outcomes (accepted / timeout /
// rejected), and is never disguised as a real bank connection. Swapping in
// a real provider means implementing this same interface against a real
// API; nothing else in this service would need to change. This is not a
// shortcut — separating orchestration/durability from the provider-specific
// wire protocol is how real payment-initiation systems are actually built.
//
// What IS real, not fabricated, on this side of that boundary:
//
//   - Durable-attempt-before-network-call is enforced by construction:
//     PrepareAttempt persists a PREPARED row BEFORE SubmitAttempt is ever
//     called, and SubmitAttempt requires an existing PREPARED row — there
//     is no code path that calls the adapter without a durable record
//     already committed. This is the literal fix for the spec's own named
//     negative-path scenario ("attempt record created after external
//     call").
//   - "Provider timeout triggers new payment ID" is structurally
//     impossible: RetrySameAttempt re-submits the SAME AttemptID/
//     IdempotencyKey row — there is no code path that creates a second
//     attempt for the same payment intent. A timeout moves the attempt to
//     PENDING_UNKNOWN, never REJECTED, matching "UNKNOWN is a first-class
//     financial state" from the spec's own refinements.
//   - Once PREPARED, an attempt's authorized fields (amount, currency,
//     payer/payee references, authorization fingerprint) are immutable —
//     enforced by a database trigger — the direct fix for "payment amount
//     changed after authorization."
//   - "Payment sent from suspended/unverified account" is checked against
//     treasury-svc's BNK-01 record: PrepareAttempt requires the caller to
//     assert PayerAccountVerified=true AND re-fetches the account, refusing
//     it unless it is ACTIVE with ownership verified in the caller's tenant.
//     The caller-attested flag alone is only a cheap early rejection; the
//     treasury-svc lookup is the gate. A treasury-svc failure is a 503, never
//     an assumed-good account.
package domain

import (
	"strings"
	"time"
)

type AttemptStatus string

const (
	StatusPrepared                 AttemptStatus = "PREPARED"
	// StatusSubmitting is the durable "the request is leaving" state (INT-07): set by compare-and-set before the
	// network call, so a crash mid-call leaves a trace. It is never terminal and is never resolved by an
	// operator action; a stale one is swept to PENDING_UNKNOWN.
	StatusSubmitting AttemptStatus = "SUBMITTING"
	StatusSubmitted                AttemptStatus = "SUBMITTED"
	StatusPendingUnknown           AttemptStatus = "PENDING_UNKNOWN"
	StatusRejectedBeforeSubmission AttemptStatus = "REJECTED_BEFORE_SUBMISSION"
	StatusCancelled                AttemptStatus = "CANCELLED"
	StatusQuarantined              AttemptStatus = "QUARANTINED"
)

// AuthorizationSourcePaymentAuthorization is the AP-10 source
// (payment-authorization-svc) PrepareAttempt independently verifies via
// AuthorizationClient (Wave 11a).
//
// AuthorizationSourceTreasury is the BNK-09 source (Wave 11b, closing the
// carve-out AuthorizationSourcePaymentAuthorization's Wave 11a comment
// used to document): treasury-svc's own ExecuteTreasuryTransfer now sends
// a real fingerprint — domain.TransferFingerprint over the approved
// transfer's identity/amount/account/checker fields — and PrepareAttempt
// independently re-fetches and compares it against treasury-svc's
// GetTreasuryTransferFingerprint via TreasuryClient, the same
// live-refetch-and-compare idiom as the AP-10 path, just against a
// different upstream.
//
// Any other AuthorizationSource value is rejected
// (ErrUnrecognizedAuthorizationSource) rather than silently trusted, and an
// empty one is refused too (ErrAuthorizationSourceRequired, tracker PY-01):
// the old empty-source exemption let a caller skip every check by omitting
// the field. Every source is now also bound to its authorized subject
// (payer, payee, exact amount, currency and, where approved, the date): see
// AuthorizedSubject in subject.go.
const (
	AuthorizationSourcePaymentAuthorization = "PAYMENT_AUTHORIZATION_SVC"
	AuthorizationSourceTreasury             = "TREASURY_SVC"
	// AuthorizationSourcePayroll is WFP-07: an approved payroll payment instruction in
	// payroll-run-svc. PrepareAttempt re-fetches the instruction's approved fingerprint from
	// payroll-run-svc and refuses a mismatch, the same live-refetch idiom as the other two.
	AuthorizationSourcePayroll = "PAYROLL_RUN_SVC"
	// AuthorizationSourceReceivables is AR-10: an approved customer refund in
	// accounts-receivable-svc, bound by its approved RefundBinding hash (tracker PY-01).
	AuthorizationSourceReceivables = "ACCOUNTS_RECEIVABLE_SVC"
)

func CanSubmit(s AttemptStatus) bool                 { return s == StatusPrepared }
func CanCancelBeforeSubmission(s AttemptStatus) bool { return s == StatusPrepared }
func CanRetry(s AttemptStatus) bool                  { return s == StatusPendingUnknown }
func CanResolveAmbiguous(s AttemptStatus) bool       { return s == StatusPendingUnknown }
func CanQuarantine(s AttemptStatus) bool {
	return s == StatusPrepared || s == StatusPendingUnknown
}

type PaymentInitiationAttempt struct {
	AttemptID                string
	TenantID                 *string
	LegalEntityID            string
	SourceReference          string // caller's own reference (e.g. AP-11's instruction_id)
	AuthorizationFingerprint string
	// AuthorizationID/AuthorizationSource identify which upstream record
	// and service AuthorizationFingerprint was derived from, so
	// PrepareAttempt can independently re-fetch and compare it rather than
	// trusting it as given — see AuthorizationSourcePaymentAuthorization's
	// own doc comment.
	AuthorizationID      string
	AuthorizationSource  string
	PayerAccountRef      string
	PayeeRef             string
	Amount               Decimal
	Currency             string
	ExecutionDate        time.Time
	PaymentReference     string
	PayerAccountVerified bool

	IdempotencyKey string

	Status                  AttemptStatus
	ProviderRequestID       string
	ProviderResponseRef     string
	RejectionReason         string
	QuarantineReason        string
	AmbiguousResolutionNote string

	SubmittedAt *time.Time
	ResolvedAt  *time.Time

	// ResolutionEvidenceRef and ResolvedByPrincipalID (PY-03) record what
	// an ambiguous attempt's resolution rests on and who asserted it.
	// Empty unless ResolveAmbiguousSubmission resolved it.
	ResolutionEvidenceRef string
	ResolvedByPrincipalID string

	CreatedByPrincipalID string
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

// PaymentAttemptSummary is ListPaymentAttempts' list-row shape
// (SPEC_DEVIATIONS A1) — deliberately narrower than
// PaymentInitiationAttempt. payer_account_ref, payee_ref,
// authorization_fingerprint, idempotency_key, payment_reference and the
// free-text resolution notes are excluded: bulk-enumerating them across
// every attempt for a legal entity is a materially larger exposure than a
// caller already authorized to read one attempt at a time seeing them via
// GetPaymentAttempt, which is exactly Invariant 2's "raw values never
// appear in list APIs" concern. Everything an operator needs to answer
// "which attempts are PENDING_UNKNOWN/SUBMITTING for this entity" is here.
type PaymentAttemptSummary struct {
	AttemptID            string
	LegalEntityID        string
	SourceReference      string
	Amount               Decimal
	Currency             string
	Status               AttemptStatus
	ExecutionDate        time.Time
	CreatedByPrincipalID string
	SubmittedAt          *time.Time
	ResolvedAt           *time.Time
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

// ListPaymentAttemptsFilter: LegalEntityID is mandatory (there is no
// tenant-wide list — the same scoping GetPaymentAttempt's authorization
// already requires). Status is optional; AfterID/Limit are a keyset cursor
// over (created_at, attempt_id) DESC, not plain offset pagination, so a
// concurrent insert/update never shifts a page's contents.
type ListPaymentAttemptsFilter struct {
	LegalEntityID string
	Status        string
	AfterID       string
	Limit         int
}

type AttemptEvent struct {
	EventID          string
	TenantID         *string
	AttemptID        string
	EventType        string
	Detail           string
	ActorPrincipalID string
	CreatedAt        time.Time
}

const (
	EventInitiationPrepared  = "PAYMENT_INITIATION_PREPARED"
	EventPaymentSubmitted    = "PAYMENT_SUBMITTED"
	EventSubmissionAmbiguous = "PAYMENT_SUBMISSION_AMBIGUOUS"
	EventSubmissionRejected  = "PAYMENT_SUBMISSION_REJECTED"
	EventAttemptCancelled    = "PAYMENT_ATTEMPT_CANCELLED"
	EventAttemptQuarantined  = "PAYMENT_ATTEMPT_QUARANTINED"
	EventAmbiguousResolved   = "PAYMENT_SUBMISSION_AMBIGUITY_RESOLVED"
)

// ── request DTOs ────────────────────────────────────────────────────────────

type PrepareAttemptRequest struct {
	LegalEntityID            string
	SourceReference          string
	AuthorizationFingerprint string
	AuthorizationID          string
	AuthorizationSource      string
	PayerAccountRef          string
	PayeeRef                 string
	Amount                   Decimal
	Currency                 string
	ExecutionDate            time.Time
	PaymentReference         string
	PayerAccountVerified     bool
	IdempotencyKey           string

	// ProviderKey, Rail and ConnectorID bind the attempt to a certified provider profile, a rail (message
	// version) and an approved connector (INT-05). An empty ProviderKey keeps the legacy stub path.
	ProviderKey string
	Rail        string
	ConnectorID string
}

// ResolveAmbiguousRequest is an operator's assertion of what the provider
// did with a PENDING_UNKNOWN attempt (PY-03). BNK-06's evidence line
// ("provider ID, raw response reference") makes the evidence mandatory:
//   - ResolvedStatus: SUBMITTED or REJECTED_BEFORE_SUBMISSION.
//   - Note: why, in words (required).
//   - EvidenceRef: what the assertion rests on, for example a QueryProvider
//     result, a provider ticket or a statement line (required).
//   - ProviderRef: the provider's reference for the payment; required for
//     SUBMITTED, because BNK-07 matches statement lines by it (PY-06).
type ResolveAmbiguousRequest struct {
	ResolvedStatus AttemptStatus
	Note           string
	EvidenceRef    string
	ProviderRef    string
}

// Field limits for a resolution: the evidence and provider references are
// identifiers, the note is prose.
const (
	MaxResolutionNoteLength = 2000
	MaxResolutionRefLength  = 255
)

// NormalizeResolution trims the request and checks it is a complete
// resolution: the outcome, a reason, the evidence it rests on and, for
// SUBMITTED, the provider's reference.
func NormalizeResolution(req ResolveAmbiguousRequest) (ResolveAmbiguousRequest, error) {
	req.Note = strings.TrimSpace(req.Note)
	req.EvidenceRef = strings.TrimSpace(req.EvidenceRef)
	req.ProviderRef = strings.TrimSpace(req.ProviderRef)
	switch {
	case req.ResolvedStatus != StatusSubmitted && req.ResolvedStatus != StatusRejectedBeforeSubmission:
		return req, ErrInvalidResolution
	case req.Note == "":
		return req, ErrResolutionReasonRequired
	case req.EvidenceRef == "":
		return req, ErrResolutionEvidenceRequired
	case req.ResolvedStatus == StatusSubmitted && req.ProviderRef == "":
		return req, ErrResolutionProviderRefRequired
	case len(req.Note) > MaxResolutionNoteLength || len(req.EvidenceRef) > MaxResolutionRefLength || len(req.ProviderRef) > MaxResolutionRefLength:
		return req, ErrResolutionFieldTooLong
	}
	return req, nil
}

// IsSameResolution reports whether a already carries exactly this
// resolution by this principal: a repeated request, answered with the
// result instead of a conflict. req must be normalized.
func IsSameResolution(a *PaymentInitiationAttempt, req ResolveAmbiguousRequest, principalID string) bool {
	if a.ResolvedAt == nil || a.Status != req.ResolvedStatus || a.ResolvedByPrincipalID != principalID ||
		a.ResolutionEvidenceRef != req.EvidenceRef {
		return false
	}
	return req.ResolvedStatus != StatusSubmitted || a.ProviderRequestID == req.ProviderRef
}

type QuarantineRequest struct {
	Reason string
}

// ── sentinel errors ─────────────────────────────────────────────────────────

type sentinel string

func (s sentinel) Error() string { return string(s) }

const (
	ErrAttemptNotFound         = sentinel("payment initiation attempt not found")
	ErrInvalidTransition       = sentinel("invalid payment initiation attempt state transition")
	ErrIdempotencyKeyRequired  = sentinel("idempotency_key is required")
	ErrDuplicateIdempotencyKey = sentinel("an attempt already exists for this idempotency key")
	// ErrUnresolvedAttemptExists is Invariant #16: a source_reference with
	// an attempt in PREPARED/PENDING_UNKNOWN/SUBMITTED must not get a
	// second one — the existing one has to resolve (get rejected or get
	// cancelled) first. SUBMITTED is included: this service never
	// transitions an attempt OUT of SUBMITTED (finality tracking is
	// BNK-07/payment-status-svc's own concern), so a second send for the
	// same source_reference must never happen once the first was already
	// submitted, regardless of how it later resolves downstream. A
	// genuine retry after a real failure mints a NEW source_reference.
	// Unlike ErrDuplicateIdempotencyKey this is checked even when the
	// caller supplies a brand-new idempotency_key, which is exactly the
	// gap this closes: a caller retrying with a fresh key for the same
	// underlying instruction could otherwise create a second, concurrent
	// live attempt.
	ErrUnresolvedAttemptExists    = sentinel("an unresolved attempt already exists for this source_reference")
	ErrPayerAccountNotVerified    = sentinel("payer_account_verified must be true to submit a payment")
	ErrInvalidResolution          = sentinel("resolved_status must be SUBMITTED or REJECTED_BEFORE_SUBMISSION")
	ErrProviderAdapterUnavailable = sentinel("provider adapter unavailable")
	ErrStoreUnavailable           = sentinel("store unavailable")

	// PY-03: a resolution is an assertion about money that may have moved;
	// it carries its evidence and is never made by the payment's creator.
	ErrResolutionReasonRequired      = sentinel("a resolution needs a Note saying why")
	ErrResolutionEvidenceRequired    = sentinel("a resolution needs EvidenceRef: what the outcome was confirmed from")
	ErrResolutionProviderRefRequired = sentinel("resolving as SUBMITTED needs ProviderRef: the provider's reference for the payment")
	ErrResolutionFieldTooLong        = sentinel("Note is limited to 2000 characters, EvidenceRef and ProviderRef to 255")
	ErrResolverIsCreator             = sentinel("the principal who created the payment cannot assert its outcome")

	// ErrInvalidAmount/ErrAmountPrecision: Amount is not a positive decimal,
	// or the NUMERIC(18,4) column cannot hold it exactly — see decimal.go.
	// ErrAmountPrecision is a column-capacity check only (4 decimal places,
	// 14 integer digits, applied identically to every currency); a
	// currency's own real decimal-places rule is
	// ErrAmountExceedsCurrencyPrecision below.
	ErrInvalidAmount   = sentinel("amount must be a positive decimal number")
	ErrAmountPrecision = sentinel("amount must have at most four decimal places and at most 14 integer digits")

	// ErrAuthorizationFingerprintRequired/Mismatch/Unavailable are Wave
	// 11a's real fingerprint verification outcomes for an
	// AuthorizationSourcePaymentAuthorization attempt — see
	// clients/authorization.go.
	ErrAuthorizationFingerprintRequired = sentinel("authorization_fingerprint and authorization_id are required for this authorization_source")
	ErrAuthorizationFingerprintMismatch = sentinel("authorization_fingerprint does not match the live authorization record")
	ErrAuthorizationServiceUnavailable  = sentinel("payment-authorization-svc unavailable")

	// ErrTreasuryFingerprintMismatch/Unavailable are Wave 11b's fingerprint
	// verification outcomes for an AuthorizationSourceTreasury attempt —
	// see clients/treasury.go's VerifyTransferFingerprint.
	ErrTreasuryFingerprintMismatch = sentinel("authorization_fingerprint does not match the live treasury transfer record")

	// ErrPayrollFingerprintMismatch: the WFP-07 instruction is not APPROVED or its approved fingerprint differs.
	ErrPayrollFingerprintMismatch = sentinel("authorization_fingerprint does not match the live approved payroll payment instruction")

	// ErrRefundFingerprintMismatch: the AR-10 refund is not released for payment or its approved hash differs.
	ErrRefundFingerprintMismatch = sentinel("authorization_fingerprint does not match the live approved customer refund")

	// ErrUnrecognizedAuthorizationSource (Wave 11b): a non-empty
	// authorization_source outside AuthorizationSourcePaymentAuthorization/
	// AuthorizationSourceTreasury is refused rather than silently trusted
	// — see this file's doc comment on those two constants.
	ErrUnrecognizedAuthorizationSource = sentinel("unrecognized authorization_source")
)
