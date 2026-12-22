package domain

import (
	"strings"
	"time"
	"unicode/utf8"
)

// BankAccount represents a registered bank account — BNK-01's own
// identity/ownership/verification/operational-status model, extending
// this pre-existing type in place rather than a new service.
type BankAccount struct {
	BankAccountID       string `json:"bank_account_id"`
	TenantID            string `json:"tenant_id"`
	LegalEntityID       string `json:"legal_entity_id"`
	AccountName         string `json:"account_name"`
	MaskedAccountNumber string `json:"masked_account_number"`
	BankIdentifier      string `json:"bank_identifier"`
	CurrencyCode        string `json:"currency_code"`
	AccountStatus       string `json:"account_status"`

	BranchRef               string `json:"branch_ref"`
	Country                 string `json:"country"`
	AccountType             string `json:"account_type"`
	RequestedOperationalUse string `json:"requested_operational_use"`
	TokenVersion            int    `json:"token_version"`
	CreatedByPrincipalID    string `json:"created_by_principal_id,omitempty"`
	SuspendReason           string `json:"suspend_reason,omitempty"`
	CloseReason             string `json:"close_reason,omitempty"`
	CorrelationID           string `json:"-"`

	// AccountNumberToken is this account's current row in
	// bank_account_identifier_tokens (migration 000015) — the real
	// key-management-svc vault token, never serialized. A non-empty value is
	// the ONE signal that this account's identifier is tokenized (see
	// Tokenized()); MaskedAccountNumber is always the safe display value
	// regardless, so an ordinary read never needs this field at all.
	AccountNumberToken string `json:"-"`

	// AccountNumberRaw carries the REAL account number from the handler to
	// the store for a TOKENIZATION_ENFORCED RegisterBankAccount call only.
	// It is never persisted directly — the handler tokenizes it before the
	// store ever sees this struct, and clears it immediately after — and
	// never serialized (json:"-") as a second line of defense even if a bug
	// left it set when a response is written.
	AccountNumberRaw string `json:"-"`

	// RowVersion (TR-18) is the account's version: 1 when created, one
	// more on every update (migration 000025). It is the account's ETag;
	// every account command must send it back (If-Match or
	// expected_version).
	RowVersion int64 `json:"row_version"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Tokenized reports whether this account's identifier is held as a real
// vault token (AccountNumberToken), rather than only ever a caller-supplied
// masked display string. Decided by the token row's presence, never by what
// MaskedAccountNumber looks like.
func (a *BankAccount) Tokenized() bool {
	return a != nil && a.AccountNumberToken != ""
}

// MaskAccountNumber is the masked display form of a bank identifier: the
// last 4 characters visible, everything before them "*". A value of 4
// characters or fewer is masked entirely rather than left in the clear.
// Computed from the REAL value, server-side, once at write/rotation time
// when tokenization is enforced — the same shape banking-connector-svc's and
// payee-banking-identity-svc's identical helper already uses.
func MaskAccountNumber(s string) string {
	if s == "" {
		return s
	}
	if len(s) <= 4 {
		return strings.Repeat("*", len(s))
	}
	return strings.Repeat("*", len(s)-4) + s[len(s)-4:]
}

// IsMaskedAccountNumber reports whether s is in the masked display form
// (TR-13): one or more "*" followed by at most 4 visible characters, the
// shape MaskAccountNumber produces. Any other value could be a real account
// number and is never stored or shown as the masked form.
func IsMaskedAccountNumber(s string) bool {
	visible := strings.TrimLeft(s, "*")
	return len(visible) < len(s) && !strings.Contains(visible, "*") && utf8.RuneCountInString(visible) <= 4
}

// DisplayMaskedAccountNumber is the value every read returns as the masked
// account number (TR-13): an empty or masked value as stored, anything else
// (written before TR-13, when the caller's value was stored as sent) masked
// now, so a real number stored then is not shown.
func DisplayMaskedAccountNumber(s string) string {
	if s == "" || IsMaskedAccountNumber(s) {
		return s
	}
	return MaskAccountNumber(strings.TrimSpace(s))
}

// BNK-01 operational-status lifecycle: "Draft → PendingVerification →
// Active → Suspended → Closed". RegisterBankAccount creates
// PENDING_VERIFICATION and VerifyBankAccountOwnership activates it (TR-11;
// migration 000019 refuses ACTIVE without ownership evidence). Accounts
// created ACTIVE before TR-11 keep that status. DRAFT has no command
// leading into it; one in DRAFT is activated by verification too.
const (
	BankAccountDraft               = "DRAFT"
	BankAccountPendingVerification = "PENDING_VERIFICATION"
	BankAccountActive              = "ACTIVE"
	BankAccountSuspended           = "SUSPENDED"
	BankAccountClosed              = "CLOSED"
)

func CanAmendMetadata(status string) bool {
	return status == BankAccountDraft || status == BankAccountPendingVerification || status == BankAccountActive || status == BankAccountSuspended
}
func CanChangeOperationalUse(status string) bool { return CanAmendMetadata(status) }
func CanSuspendAccount(status string) bool       { return status == BankAccountActive }
func CanReactivateAccount(status string) bool    { return status == BankAccountSuspended }
func CanCloseAccount(status string) bool {
	return status == BankAccountDraft || status == BankAccountPendingVerification || status == BankAccountActive || status == BankAccountSuspended
}
func CanRotateAccountToken(status string) bool { return status != BankAccountClosed }

// ActivatesOnVerification: TR-11, verified ownership moves an account out
// of DRAFT or PENDING_VERIFICATION into ACTIVE.
func ActivatesOnVerification(status string) bool {
	return status == BankAccountDraft || status == BankAccountPendingVerification
}

// OwnershipEvidence is orthogonal to AccountStatus — append-only,
// superseded by a new row on re-verification, never edited in place. See
// migration 000003's own doc comment: IsOwnershipVerified is a derived
// fact (does at least one non-superseded row exist), never a column.
type OwnershipEvidence struct {
	EvidenceID            string    `json:"evidence_id"`
	BankAccountID         string    `json:"bank_account_id"`
	TenantID              string    `json:"tenant_id"`
	VerificationMethod    string    `json:"verification_method"`
	EvidenceRef           string    `json:"evidence_ref"`
	VerifiedByPrincipalID string    `json:"verified_by_principal_id"`
	VerifiedAt            time.Time `json:"verified_at"`
	SupersededBy          *string   `json:"superseded_by,omitempty"`

	// AccountRowVersion (TR-18) is the account's version after this
	// verification: set on the verify response only, so the caller can
	// send the next command without reading the account again.
	AccountRowVersion int64 `json:"account_row_version,omitempty"`
}

// AccountHistoryEntry is one append-only snapshot of a bank account's
// mutable fields at the moment a BNK-01 command changed them — see
// migration 000006's own doc comment. Mirrors OwnershipEvidence's
// superseded-by shape: never edited in place, only ever superseded by the
// next entry.
type AccountHistoryEntry struct {
	HistoryID               string    `json:"history_id"`
	BankAccountID           string    `json:"bank_account_id"`
	TenantID                string    `json:"tenant_id"`
	AccountName             string    `json:"account_name"`
	MaskedAccountNumber     string    `json:"masked_account_number"`
	BankIdentifier          string    `json:"bank_identifier"`
	AccountStatus           string    `json:"account_status"`
	BranchRef               string    `json:"branch_ref"`
	Country                 string    `json:"country"`
	AccountType             string    `json:"account_type"`
	RequestedOperationalUse string    `json:"requested_operational_use"`
	TokenVersion            int       `json:"token_version"`
	ChangedByPrincipalID    string    `json:"changed_by_principal_id"`
	SuspendReason           string    `json:"suspend_reason,omitempty"`
	CloseReason             string    `json:"close_reason,omitempty"`
	EffectiveAt             time.Time `json:"effective_at"`
	SupersededBy            *string   `json:"superseded_by,omitempty"`
}

// ConnectionOption is one BNK-02 connection reported for a bank account
// via ListConnectionOptions (Wave 10d) — read-only data this service
// never owns; sourced live from banking-connector-svc, never persisted
// here.
type ConnectionOption struct {
	ConnectionID string   `json:"connection_id"`
	ProviderRef  string   `json:"provider_ref"`
	Status       string   `json:"status"`
	HealthStatus string   `json:"health_status"`
	Region       string   `json:"region"`
	Currency     string   `json:"currency"`
	ConsentScope []string `json:"consent_scope"`
}

// ── BNK-01 command params ───────────────────────────────────────────────────

type VerifyOwnershipParams struct {
	BankAccountID, TenantID         string
	VerificationMethod, EvidenceRef string
	VerifiedByPrincipalID           string
	CorrelationID                   string

	ExpectedVersion int64 // TR-18: see AccountCommandVersion
}

// AmendBankAccountMetadataParams: an empty field keeps its current value.
// bank_identifier is not here — it changes only through
// RotateAccountIdentifierToken.
type AmendBankAccountMetadataParams struct {
	BankAccountID, TenantID                      string
	AccountName, BranchRef, Country, AccountType string
	ActorPrincipalID                             string
	CorrelationID                                string

	ExpectedVersion int64 // TR-18
}

type ChangeOperationalUseParams struct {
	BankAccountID, TenantID, RequestedOperationalUse, ActorPrincipalID string
	CorrelationID                                                     string

	ExpectedVersion int64 // TR-18
}

type SuspendAccountParams struct {
	BankAccountID, TenantID, Reason, ActorPrincipalID string
	CorrelationID                                     string

	ExpectedVersion int64 // TR-18
}

type ReactivateAccountParams struct {
	BankAccountID, TenantID, ActorPrincipalID string
	CorrelationID                             string

	ExpectedVersion int64 // TR-18
}

type CloseAccountParams struct {
	BankAccountID, TenantID, Reason, ActorPrincipalID string
	CorrelationID                                     string

	ExpectedVersion int64 // TR-18
}

type RotateAccountTokenParams struct {
	BankAccountID, TenantID                   string
	NewMaskedAccountNumber, NewBankIdentifier string
	ActorPrincipalID                          string
	CorrelationID                             string

	// NewAccountNumberToken is the real vault token for the new identifier
	// — set by the handler (via tokenizer.Tokenize) only when
	// TOKENIZATION_ENFORCED is true, empty otherwise. When set, the store
	// writes a new bank_account_identifier_tokens row and supersedes the
	// account's previous one (if any) in the same transaction as the
	// masked_account_number/token_version update. NewMaskedAccountNumber
	// above is, in that case, the server-computed MaskAccountNumber(real
	// value) — never a caller-supplied masked string.
	NewAccountNumberToken string

	ExpectedVersion int64 // TR-18
}

// CashBalance represents a balance snapshot for a bank account.
type CashBalance struct {
	BalanceID        string    `json:"balance_id"`
	TenantID         string    `json:"tenant_id"`
	BankAccountID    string    `json:"bank_account_id"`
	LedgerBalance    Decimal   `json:"ledger_balance"`
	AvailableBalance Decimal   `json:"available_balance"`
	AsOfTimestamp    time.Time `json:"as_of_timestamp"`
	CorrelationID    string    `json:"correlation_id"`
	CreatedAt        time.Time `json:"created_at"`
}

// LiquidityThreshold represents a minimum required balance policy.
type LiquidityThreshold struct {
	ThresholdID            string    `json:"threshold_id"`
	TenantID               string    `json:"tenant_id"`
	LegalEntityID          string    `json:"legal_entity_id"`
	CurrencyCode           string    `json:"currency_code"`
	MinimumRequiredBalance Decimal   `json:"minimum_required_balance"`
	EscalationEmail        string    `json:"escalation_email"`
	CreatedAt              time.Time `json:"created_at"`
}

// RegisterBankAccountRequest input model. BranchRef/Country/AccountType/
// RequestedOperationalUse/CorrelationID are additive (BNK-01) fields —
// all optional so every existing caller's request body keeps working
// unchanged.
type RegisterBankAccountRequest struct {
	LegalEntityID       string `json:"legal_entity_id"`
	AccountName         string `json:"account_name"`
	MaskedAccountNumber string `json:"masked_account_number"`
	BankIdentifier      string `json:"bank_identifier"`
	CurrencyCode        string `json:"currency_code"`

	// AccountNumber is the REAL account number. Required, and used instead
	// of MaskedAccountNumber above, only when TOKENIZATION_ENFORCED=true —
	// the server tokenizes it via key-management-svc and derives the stored
	// masked form (last 4 digits) from it directly, never from caller
	// input. It is a deliberate, honest API contract change: before
	// enforcement, MaskedAccountNumber was already-masked data the caller
	// chose to send and this service merely stored as-is; once enforcement
	// is on, a real value is what the contract actually needs, so it gets
	// its own, honestly-named field rather than overloading a field called
	// "masked" with a real number. While tokenization is not enforced it
	// may be sent instead of MaskedAccountNumber: the masked form is derived
	// from it and the value itself is dropped. MaskedAccountNumber, in that
	// mode, is accepted only in the masked form (TR-13).
	AccountNumber string `json:"account_number,omitempty"`

	BranchRef               string `json:"branch_ref,omitempty"`
	Country                 string `json:"country,omitempty"`
	AccountType             string `json:"account_type,omitempty"`
	RequestedOperationalUse string `json:"requested_operational_use,omitempty"`
	CorrelationID           string `json:"correlation_id,omitempty"`
}

// SetThresholdRequest input model.
type SetThresholdRequest struct {
	LegalEntityID          string  `json:"legal_entity_id"`
	CurrencyCode           string  `json:"currency_code"`
	MinimumRequiredBalance Decimal `json:"minimum_required_balance"`
	EscalationEmail        string  `json:"escalation_email"`
}

// CashPositionResponse output model.
type CashPositionResponse struct {
	BankAccountID    string  `json:"bank_account_id"`
	AccountName      string  `json:"account_name"`
	CurrencyCode     string  `json:"currency_code"`
	LedgerBalance    Decimal `json:"ledger_balance"`
	AvailableBalance Decimal `json:"available_balance"`

	// AsOfTimestamp is null on a MISSING row (TR-19c): the account has no
	// balance, so there is no as-of time to show. Its amounts are null too
	// (an empty Decimal), never 0.
	AsOfTimestamp *time.Time `json:"as_of_timestamp"`

	// BalanceStatus, IsStale and StalenessThresholdSeconds (TR-19c) are the
	// row's freshness verdict: CURRENT, STALE (older than
	// BankBalanceStalenessThreshold, still shown) or MISSING (an ACTIVE
	// account with no balance). IsStale is true for STALE and MISSING, the
	// same meaning as ComponentFreshness.IsStale.
	BalanceStatus             string `json:"balance_status"`
	IsStale                   bool   `json:"is_stale"`
	StalenessThresholdSeconds int    `json:"staleness_threshold_seconds"`
}

// EffectiveCashResponse output model.
//
// BNK-08's own "never show stale balance as current" rule: Components
// carries a per-source freshness record so a caller (or this handler
// itself) can tell WHICH figure might be old, not just a single
// top-level AsOfTimestamp that silently blends a fresh live query
// (AP/obligations, always as-of-now — see ComponentFreshness's own doc
// comment) with a bank balance that may be hours or days stale.
type EffectiveCashResponse struct {
	TenantID                 string                `json:"tenant_id"`
	LegalEntityID            string                `json:"legal_entity_id"`
	CurrencyCode             string                `json:"currency_code"`
	CurrentBankBalance       Decimal               `json:"current_bank_balance"`
	RestrictedAmount         Decimal               `json:"restricted_amount"` // TR-09: governed restrictions in force today
	PendingAPCommitments     Decimal               `json:"pending_ap_commitments"`
	PayrollObligations       Decimal               `json:"payroll_obligations"`
	TaxLiabilities           Decimal               `json:"tax_liabilities"`
	ReservedPendingApprovals Decimal               `json:"reserved_pending_approvals"`
	EffectiveAvailableCash   Decimal               `json:"effective_available_cash"`
	AsOfTimestamp            time.Time             `json:"as_of_timestamp"`
	ThresholdDetails         *ThresholdAlertDetail `json:"threshold_details,omitempty"`

	Components        []ComponentFreshness `json:"components"`
	HasStaleComponent bool                 `json:"has_stale_component"`
	// RestrictionsUnknown (TR-09): these accounts have no approved
	// restriction attestation in force, so RestrictedAmount may be short
	// and the figure is partial.
	RestrictionsUnknown        bool     `json:"restrictions_unknown"`
	UnknownRestrictionAccounts []string `json:"unknown_restriction_accounts,omitempty"`
}

// ComponentFreshness records one composed figure's own as-of-time and
// staleness verdict. AP/obligations are synchronous live queries against
// their owning service — they are always "as of now" by construction, so
// their StalenessThresholdSeconds is 0 and IsStale is always false. Only
// CurrentBankBalance carries genuine staleness risk: it is a snapshot
// (cash_balances.as_of_timestamp) that nothing guarantees is recent.
type ComponentFreshness struct {
	Component                 string    `json:"component"`
	AsOfTimestamp             time.Time `json:"as_of_timestamp"`
	StalenessThresholdSeconds int       `json:"staleness_threshold_seconds"`
	IsStale                   bool      `json:"is_stale"`
}

// BankBalanceStalenessThreshold is the default staleness window for the
// bank-balance component of EffectiveCashResponse — a snapshot older than
// this is not "current" per the doc's own rule, and GetEffectiveCash
// fails closed (503) rather than presenting it as such.
const BankBalanceStalenessThreshold = 24 * time.Hour

// ThresholdAlertDetail output sub-model.
type ThresholdAlertDetail struct {
	MinimumRequiredBalance Decimal `json:"minimum_required_balance"`
	IsBreached             bool    `json:"is_breached"`
}

// InitiateTransferRequest input model.
type InitiateTransferRequest struct {
	SourceBankAccountID string  `json:"source_bank_account_id"`
	TargetBankAccountID string  `json:"target_bank_account_id"`
	Amount              Decimal `json:"amount"`
	CurrencyCode        string  `json:"currency_code"`
	CorrelationID       string  `json:"correlation_id"`
	// SaveAsDraft creates the transfer in DRAFT instead of the default
	// PENDING_APPROVAL — see CreateTreasuryTransferParams.SaveAsDraft.
	SaveAsDraft bool `json:"save_as_draft,omitempty"`
	// TR-15: required, see ValidateTransferSubject.
	ValueDate string `json:"value_date"`
	Purpose   string `json:"purpose"`
	// TransferType (ZS-FIN-CTO-003 Q1): SWEEP or INTERCOMPANY_FUNDING. Optional while drafting; required to approve.
	TransferType string `json:"transfer_type,omitempty"`
	// ChargeBearer (ZS-FIN-CTO-003 Q7): OUR, SHA or BEN. Optional while drafting; required to approve.
	ChargeBearer string `json:"charge_bearer,omitempty"`
}

type errorString string

func (e errorString) Error() string { return string(e) }

var (
	ErrBankAccountNotFound     = errorString("bank account not found")
	ErrThresholdNotFound       = errorString("liquidity threshold not found")
	ErrInvalidAmount           = errorString("invalid transfer or balance amount")
	ErrStoreUnavailable        = errorString("treasury store unavailable")
	ErrAuthorizationDenied     = errorString("authorization denied for this treasury action")
	ErrAuthzServiceUnavailable = errorString("authorization-svc unavailable")
	ErrIdentityMissing         = errorString("caller identity missing")
	ErrMinimumBalanceBreach    = errorString("action blocked: available cash drops below minimum required threshold")
	ErrAPServiceUnavailable    = errorString("accounts-payable-svc unavailable")
	ErrARServiceUnavailable    = errorString("accounts-receivable-svc unavailable")
	ErrObligationsUnavailable  = errorString("obligations-svc unavailable")

	// TR-02 (A27): BNK-09's "insufficient/uncertain liquidity blocks
	// completion". Insufficient: the latest available balance does not
	// cover this transfer plus the account's other transfers in flight.
	// Uncertain: there is no balance on file for the source account, or
	// the transfer is not in the account's currency.
	ErrInsufficientLiquidity = errorString("action blocked: available cash does not cover this transfer and the account's other transfers in flight")
	ErrLiquidityUncertain    = errorString("action blocked: the source account's available cash cannot be established")
	// TR-03 (A17): ZS-SVC-E-001's CASH_SOURCE_STALE. The source account's
	// latest bank balance is older than BankBalanceStalenessThreshold, the
	// same freshness rule BNK-08 applies to cash positions, so it cannot
	// stand as the account's cash now.
	ErrCashSourceStale = errorString("action blocked: the source account's latest bank balance is older than the freshness threshold")
	// TR-05: BNK-07 reports a settled treasury transfer as rejected or
	// cancelled, or another payment than the one that settled it as
	// returned. A COMPLETED transfer cannot change, and such a report
	// contradicts its settlement, so it is held for repair. The return of
	// the settling payment is a linked return aggregate (TR-05e).
	ErrSettledTransferReversed = errorString("bank reports a completed treasury transfer as reversed; it needs a governed reversal")

	// ErrTransferAwaitingSettlement: T8 containment (ZS-FIN-CTO-002). A
	// cross-entity transfer's journal and intercompany pairing are recorded
	// only once BNK-07 reports its payment settled; submission is
	// instruction evidence, not execution.
	ErrTransferAwaitingSettlement = errorString("the transfer's payment is not settled yet; its accounting is recorded on settlement")

	// ErrPriorPaymentUnresolved: TR-06, ZS-SVC-E-001 §2 invariant 16. A
	// resubmitted transfer's new payment is not sent while BNK-07 has not
	// resolved the previous one (its return was recorded by an operator).
	ErrPriorPaymentUnresolved = errorString("the transfer's previous payment is not resolved by the bank yet; a new payment cannot be sent")

	// ErrReturnedPaymentSettled: TR-06. BNK-07 reports settled a payment
	// treasury treats as returned (an operator's return, or a payment a
	// resubmission replaced): money may have moved twice. Held for review.
	ErrReturnedPaymentSettled = errorString("bank reports settled a payment the transfer treats as returned")

	// ErrPaymentGenerationSuperseded: TR-06. A BNK-06 fingerprint check for
	// a payment generation the transfer has moved past.
	ErrPaymentGenerationSuperseded = errorString("payment generation superseded by a resubmission")

	// ErrInvalidTransition is BNK-01's own CAS-mismatch sentinel — the
	// account exists but isn't in a state that permits the attempted
	// command (e.g. suspending a DRAFT account, or amending a CLOSED one).
	ErrInvalidTransition = errorString("bank account is not in a state that permits this action")

	// ErrSelfVerificationForbidden is BNK-01's maker-checker rule: the
	// principal who registered a bank account cannot also be the one who
	// verifies its ownership — mirrors BNK-09's ErrTransferSelfApproval.
	ErrSelfVerificationForbidden = errorString("the principal who created this bank account cannot also verify its ownership")

	// ErrAccountCreatorUnknown (TR-12): an account created before migration
	// 000003 has no recorded creator, so no verifier can be shown to be
	// independent of it. Its ownership is not verified; close it and
	// register it again.
	ErrAccountCreatorUnknown = errorString("this bank account has no recorded creator, so its ownership cannot be independently verified")
)

type ExpectedCashFlow struct {
	Amount   Decimal   `json:"amount"`
	DueDate  time.Time `json:"due_date"`
	Category string    `json:"category"` // RECEIVABLE, PAYABLE, OBLIGATION
}

type LiquidityForecastResponse struct {
	TenantID           string                 `json:"tenant_id"`
	LegalEntityID      string                 `json:"legal_entity_id"`
	CurrencyCode       string                 `json:"currency_code"`
	CurrentCashBalance Decimal                `json:"current_cash_balance"`
	AsOfTimestamp      time.Time              `json:"as_of_timestamp"`
	Forecast7Day       ForecastIntervalDetail `json:"forecast_7_day"`
	Forecast30Day      ForecastIntervalDetail `json:"forecast_30_day"`
	Forecast90Day      ForecastIntervalDetail `json:"forecast_90_day"`

	// Components and HasStaleComponent (TR-19b) carry the same freshness
	// rule as EffectiveCashResponse: every horizon starts from the current
	// bank balance, so the forecast is only as current as that balance. An
	// ACTIVE account with no balance (partial) or a balance older than
	// BankBalanceStalenessThreshold marks it stale; the figure is still
	// shown, labelled, never presented as current.
	Components        []ComponentFreshness `json:"components"`
	HasStaleComponent bool                 `json:"has_stale_component"`
}

type ForecastIntervalDetail struct {
	IntervalDays      int     `json:"interval_days"`
	ExpectedInflows   Decimal `json:"expected_inflows"`
	ExpectedOutflows  Decimal `json:"expected_outflows"`
	ForecastedBalance Decimal `json:"forecasted_balance"`
}

// SensitiveReadCheck is what treasury-svc asks authorization-svc before it
// reveals an account's real number (TR-14; BNK-01 "sensitive identifier
// access requires purpose + step-up/JIT policy"). The decision is never
// cached: each read is its own recorded decision.
type SensitiveReadCheck struct {
	TenantID      string
	PrincipalID   string
	LegalEntityID string
	ActionType    string
	BankAccountID string
	// Purpose is the caller's X-Purpose-Context, required.
	Purpose string
	// AuthnAgeSeconds and AssuranceLevel are the gateway's
	// X-Authn-Age-Seconds and X-Assurance-Level, forwarded as received so
	// authorization-svc can decide step-up. Empty is an unknown age, which
	// authorization-svc steps up by default.
	AuthnAgeSeconds string
	AssuranceLevel  string
	// PrivilegedSessionID is an approved just-in-time session
	// (X-Privileged-Session-Id), for a principal with no standing grant.
	PrivilegedSessionID string
	CorrelationID       string
}

// SensitiveReadDecision is authorization-svc's answer to a
// SensitiveReadCheck.
type SensitiveReadDecision struct {
	Outcome          string // GRANTED, STEP_UP or a denial
	AccessDecisionID string
	ReasonCodes      []string
}

// Sensitive read outcomes from authorization-svc's decision_outcome.
const (
	SensitiveReadGranted = "GRANTED"
	SensitiveReadStepUp  = "STEP_UP"
)

// SensitiveReadEvidence is the record of one real account number revealed
// (TR-14; BNK-01 NFR "sensitive-data retrieval low volume and separately
// monitored"). It never holds the number.
type SensitiveReadEvidence struct {
	TenantID            string
	LegalEntityID       string
	BankAccountID       string
	PrincipalID         string
	Purpose             string
	AccessDecisionID    string
	PrivilegedSessionID string
	CorrelationID       string
}
