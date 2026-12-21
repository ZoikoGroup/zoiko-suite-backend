package domain

import "time"

// BNK-08 Cash Position. Before this file, GetEffectiveCash
// (internal/handler/handler.go) was a pure live-composition read — the
// exact bank-balance/AP/obligations arithmetic this file's
// CalculateCashPosition reuses — that never persisted anything.
// CashPositionSnapshot is the doc's own entity: a real
// Calculated -> Published -> Superseded lifecycle with its own table,
// mirroring the append-only/superseded-by shape every other
// history/evidence table in this service already uses
// (bank_account_history, bank_account_ownership_evidence).
//
// "Stale" is deliberately NOT a stored status — the doc's own words:
// "stale is derived from source freshness, not operator choice." A
// PUBLISHED snapshot whose bank-balance component has aged past
// BankBalanceStalenessThreshold is reported as stale at READ time
// (GetCashPosition/GetCashPositionAsOf's EffectiveStatus field), never by
// mutating the stored status column.
const (
	CashPositionCalculated = "CALCULATED"
	CashPositionPublished  = "PUBLISHED"
	CashPositionSuperseded = "SUPERSEDED"
)

// OldestBankBalanceAsOf is the as-of time of the oldest bank balance a
// snapshot composed — the time the position as a whole is only as fresh
// as. ok is false when it composed none.
func OldestBankBalanceAsOf(lines []CashPositionAccountLine) (oldest time.Time, ok bool) {
	for _, l := range lines {
		if !ok || l.AsOfTimestamp.Before(oldest) {
			oldest, ok = l.AsOfTimestamp, true
		}
	}
	return oldest, ok
}

// CashPositionStale is "stale is derived from source freshness, not
// operator choice", evaluated at now rather than frozen at calculation:
// true when the calculation itself found a stale or missing bank balance,
// or when any bank balance it composed is not current at now
// (BankBalanceStale: aged to BankBalanceStalenessThreshold, or dated after
// now). A snapshot calculated and published from fresh balances therefore
// becomes stale as those balances age, instead of being served as current
// indefinitely. Every balance is judged, not only the oldest: a balance
// dated in the future is never the oldest.
func CashPositionStale(staleAtCalculation bool, lines []CashPositionAccountLine, now time.Time) bool {
	if staleAtCalculation {
		return true
	}
	for _, l := range lines {
		if BankBalanceStale(l.AsOfTimestamp, now) {
			return true
		}
	}
	return false
}

// CanPublishCashPosition additionally requires !HasStaleComponent at the
// call site (checked in the store, not here, since it needs the row's own
// value) — the doc's "never silently carry forward old bank balance as
// current" rule applied to the one command that marks a snapshot
// authoritative.
func CanPublishCashPosition(status string) bool { return status == CashPositionCalculated }

// CanSupersedeCashPosition: any non-SUPERSEDED snapshot can be superseded
// — a CALCULATED one that turned out wrong, or a PUBLISHED one being
// replaced by a fresher calculation.
func CanSupersedeCashPosition(status string) bool {
	return status == CashPositionCalculated || status == CashPositionPublished
}

// CashPositionAccountLine is one bank account's contribution to a
// snapshot's BankBalance — the real data GetAccountDrilldown reads back,
// captured at calculate time.
type CashPositionAccountLine struct {
	BankAccountID string    `json:"bank_account_id"`
	AccountName   string    `json:"account_name"`
	Balance       Decimal   `json:"balance"`
	AsOfTimestamp time.Time `json:"as_of_timestamp"`
	// Currency is Balance's currency (TR-08; empty on positions calculated
	// before, which counted the reporting currency only). Translation is set
	// when it is not the reporting currency.
	Currency    string           `json:"currency,omitempty"`
	Translation *LineTranslation `json:"translation,omitempty"`
}

// CashPositionSnapshot is BNK-08's real persisted entity.
type CashPositionSnapshot struct {
	SnapshotID        string    `json:"snapshot_id"`
	TenantID          string    `json:"tenant_id"`
	LegalEntityID     string    `json:"legal_entity_id"`
	ReportingCurrency string    `json:"reporting_currency"`
	AsOfTimestamp     time.Time `json:"as_of_timestamp"`

	BankBalance Decimal `json:"bank_balance"`
	// RestrictedAmount (TR-09, directive T12) is the governed sum of the
	// entity's account restrictions in force at the position's as-of date
	// (see store.entityRestrictions), not a figure the caller sent.
	RestrictedAmount     Decimal `json:"restricted_amount"`
	PendingAPCommitments Decimal `json:"pending_ap_commitments"`
	PayrollObligations   Decimal `json:"payroll_obligations"`
	TaxLiabilities       Decimal `json:"tax_liabilities"`
	AvailableCash        Decimal `json:"available_cash"`

	FXRateVersion    string                    `json:"fx_rate_version,omitempty"`
	AccountBreakdown []CashPositionAccountLine `json:"account_breakdown"`

	// TR-08 (directive T11): the translation rule, the native totals of every
	// account counted or excluded, the balances excluded because they could
	// not be translated (TranslationPartial: the position cannot be
	// published), and the rounded total minus its rounded lines.
	TranslationPolicyVersion    string                 `json:"translation_policy_version,omitempty"`
	NativeBankTotals            map[string]Decimal     `json:"native_bank_totals,omitempty"`
	TranslationExclusions       []TranslationExclusion `json:"translation_exclusions"`
	TranslationPartial          bool                   `json:"translation_partial"`
	TranslationRoundingResidual Decimal                `json:"translation_rounding_residual,omitempty"`

	// RestrictionsUnknown (TR-09): an account in the position has no
	// approved restriction attestation in force, so RestrictedAmount may
	// be short of the truth. The position is partial and cannot be
	// published.
	RestrictionsUnknown bool `json:"restrictions_unknown"`
	// DeclaredRestrictedAmount is the restricted_amount the caller sent, if
	// any: kept as non-authoritative metadata while callers move to the
	// governed records (directive T12). It is in no figure above.
	DeclaredRestrictedAmount Decimal `json:"declared_restricted_amount,omitempty"`

	Status string `json:"status"`
	// EffectiveStatus is Status, except PUBLISHED becomes "STALE" (never
	// stored) when HasStaleComponent — see this file's own doc comment.
	// Computed by the store on every read, never persisted.
	EffectiveStatus string `json:"effective_status"`
	// HasStaleComponent is CashPositionStale at the time of the read: the
	// flag stored at calculation, or the composed bank balances having aged
	// past the threshold since.
	HasStaleComponent      bool       `json:"has_stale_component"`
	PublishedByPrincipalID string     `json:"published_by_principal_id,omitempty"`
	PublishedAt            *time.Time `json:"published_at,omitempty"`
	SupersededBy           *string    `json:"superseded_by,omitempty"`

	CalculatedByPrincipalID string    `json:"calculated_by_principal_id"`
	CorrelationID           string    `json:"correlation_id,omitempty"`
	CreatedAt               time.Time `json:"created_at"`
}

// CalculateCashPositionParams. The restricted amount is not an input: the
// store derives it from the governed restriction records (TR-09) and
// computes AvailableCash = BankBalance - Restricted - AP - Payroll - Tax.
// DeclaredRestrictedAmount is what the caller sent, if anything, recorded
// as non-authoritative metadata only.
type CalculateCashPositionParams struct {
	TenantID, LegalEntityID, ReportingCurrency string
	DeclaredRestrictedAmount                   Decimal
	CorrelationID                              string
	ActorPrincipalID                           string
}

// CashPositionCalculation is the composed result of the exact
// bank-balance/AP/obligations arithmetic GetEffectiveCash already
// performs — computed by the handler (which owns the cross-service
// clients), then handed to the store to persist as a new snapshot row.
type CashPositionCalculation struct {
	BankBalance          Decimal
	PendingAPCommitments Decimal
	PayrollObligations   Decimal
	TaxLiabilities       Decimal
	AvailableCash        Decimal
	AccountBreakdown     []CashPositionAccountLine
	HasStaleComponent    bool
	AsOfTimestamp        time.Time
	FXRateVersion        string
	// Translation (TR-08) is nil only for callers that compose a single
	// currency; the store then counts the reporting currency alone.
	Translation *CashTranslation
}

// RefreshCashPositionParams recalculates and, if PriorSnapshotID is set,
// atomically supersedes that prior snapshot with the new one in the same
// transaction — "refresh" is "calculate again, then retire the old one,"
// not a separate mechanism from Calculate/Supersede. The prior snapshot
// must be for the same legal entity and reporting currency.
type RefreshCashPositionParams struct {
	CalculateCashPositionParams
	PriorSnapshotID string
}

type PublishCashPositionParams struct {
	TenantID, SnapshotID, ActorPrincipalID string
}

type SupersedeCashPositionParams struct {
	TenantID, SnapshotID, NewSnapshotID string
}

var (
	ErrCashPositionSnapshotNotFound  = errorString("cash position snapshot not found")
	ErrInvalidCashPositionTransition = errorString("cash position snapshot is not in a state that permits this action")
	// ErrCashPositionStaleCannotPublish is the doc's own rule applied to
	// PublishCashPositionSnapshot: a snapshot with a stale component
	// cannot be marked authoritative — recalculate first.
	ErrCashPositionStaleCannotPublish = errorString("cash position snapshot has a stale component and cannot be published as current")
	// ErrCashPositionRestrictionsUnknown (TR-09): a position over an account
	// whose restrictions are not attested is partial; it cannot be marked
	// authoritative. Record the attestation, then recalculate.
	ErrCashPositionRestrictionsUnknown = errorString("cash position snapshot includes an account whose restrictions are not known and cannot be published")
	// ErrCashPositionScopeMismatch: a snapshot can only be superseded by a
	// different, live snapshot for the same legal entity and reporting
	// currency — never by one for another entity, which would let a
	// caller authorized for one entity retire another's position.
	ErrCashPositionScopeMismatch = errorString("a cash position snapshot can only be superseded by another live snapshot for the same legal entity and reporting currency")
)
