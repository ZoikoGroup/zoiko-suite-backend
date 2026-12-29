package domain

import "time"

// BNK-10 FX Exposure. No real market-data FX feed exists anywhere in this
// platform — fx_rates is therefore explicit, versioned, admin/caller-
// supplied input, the same honesty pattern as the Audit domain's
// sample_size being explicit auditor input rather than a derived
// formula. Exposure recognition is a live composition read (same pattern
// as EffectiveCashResponse) over the existing AP/AR/obligations clients,
// converted at the latest recorded rate — never a persisted snapshot, so
// there is nothing here for a stale table to silently drift from.
//
// RunFXScenario is pure computation over the SAME composed AR/AP/
// obligations data, using a caller-supplied hypothetical rate instead of
// the latest recorded one. It has no outbound client to
// payment-initiation-adapter-svc, general-ledger-svc or
// intercompany-accounting-svc — not merely unused at runtime, but not
// imported anywhere in this package, so it is structurally incapable of
// ever moving money.

// FXRate is one append-only, versioned rate observation — see migration
// 000005's own reject_fx_rate_mutation trigger. CurrencyPair is
// "{EXPOSURE}/{FUNCTIONAL}", e.g. "EUR/USD" meaning Rate is how many USD
// one EUR is worth.
type FXRate struct {
	RateID                string    `json:"rate_id"`
	TenantID              string    `json:"tenant_id"`
	CurrencyPair          string    `json:"currency_pair"`
	Rate                  Decimal   `json:"rate"`
	EffectiveAt           time.Time `json:"effective_at"`
	RecordedByPrincipalID string    `json:"recorded_by_principal_id"`
	CreatedAt             time.Time `json:"created_at"`
}

type RecordFXRateParams struct {
	TenantID, CurrencyPair string
	Rate                   Decimal
	EffectiveAt            time.Time
	RecordedByPrincipalID  string
}

// FXExposureBucket buckets one AP/AR/obligation category's amount into a
// maturity window, converted to the functional currency at whatever rate
// the caller (GetFXExposure vs. RunFXScenario) is using.
type FXExposureBucket struct {
	MaturityBucket           string  `json:"maturity_bucket"`
	Category                 string  `json:"category"`
	ExposureCurrencyAmount   Decimal `json:"exposure_currency_amount"`
	FunctionalCurrencyAmount Decimal `json:"functional_currency_amount"`
}

// FXExposureResponse is GetFXExposure's live composition result.
// RateIsStale mirrors BNK-08's own freshness discipline: a rate older
// than FXRateStalenessThreshold is flagged, not silently used as if it
// were current.
type FXExposureResponse struct {
	TenantID              string             `json:"tenant_id"`
	LegalEntityID         string             `json:"legal_entity_id"`
	ExposureCurrency      string             `json:"exposure_currency"`
	FunctionalCurrency    string             `json:"functional_currency"`
	RateUsed              Decimal            `json:"rate_used"`
	RateAsOf              time.Time          `json:"rate_as_of"`
	RateIsStale           bool               `json:"rate_is_stale"`
	Buckets               []FXExposureBucket `json:"buckets"`
	TotalExposureAmount   Decimal            `json:"total_exposure_currency_amount"`
	TotalFunctionalAmount Decimal            `json:"total_functional_currency_amount"`
	AsOfTimestamp         time.Time          `json:"as_of_timestamp"`

	// TR-17: the bank balances counted, whether a balance is missing or
	// stale, and the source population's hash and item count.
	BankBalances          []FXBankBalanceRef `json:"bank_balances"`
	SourceIsStale         bool               `json:"source_is_stale"`
	SourcePopulationHash  string             `json:"source_population_hash"`
	SourcePopulationCount int                `json:"source_population_count"`

	// TR-17b1 (B56). ReportingCurrency is the currency the figures are translated into, the one the caller asked for:
	// FunctionalCurrency, functional_currency_amount and total_functional_currency_amount keep their names from before
	// TR-17b1 and mean the same currency. EntityFunctionalCurrency is the legal entity's functional currency as REF-01
	// states it: it decides what is foreign, and an exposure in it is refused.
	ReportingCurrency               string            `json:"reporting_currency"`
	EntityFunctionalCurrency        string            `json:"entity_functional_currency"`
	EntityFunctionalCurrencySource  string            `json:"entity_functional_currency_source"`
	EntityFunctionalCurrencyVersion int64             `json:"entity_functional_currency_version"`
	Coverage                        []FXCoverageEntry `json:"coverage"`
	RateBasis                       string            `json:"rate_basis"`
	RateBasisNote                   string            `json:"rate_basis_note"`
}

// FXRateStalenessThreshold: a rate not refreshed within this window is
// flagged RateIsStale — same "never present stale as current" doctrine
// as BNK-08's BankBalanceStalenessThreshold, applied to FX rates instead.
const FXRateStalenessThreshold = 24 * time.Hour

type RunFXScenarioRequest struct {
	LegalEntityID    string `json:"legal_entity_id"`
	ExposureCurrency string `json:"exposure_currency"`
	// ReportingCurrency (TR-17b1) is the currency to translate into; FunctionalCurrency is its name from before and
	// means the same. Either may be sent; both, only with the same value.
	ReportingCurrency  string  `json:"reporting_currency"`
	FunctionalCurrency string  `json:"functional_currency"`
	HypotheticalRate   Decimal `json:"hypothetical_rate"`
}

// FXScenarioResponse reuses FXExposureResponse's shape for the
// hypothetical-rate result, plus the delta against the CURRENT recognized
// exposure (computed at the latest recorded rate) so a caller can see the
// swing a rate move would produce without it ever being written anywhere.
type FXScenarioResponse struct {
	Current               FXExposureResponse `json:"current"`
	Scenario              FXExposureResponse `json:"scenario"`
	FunctionalAmountDelta Decimal            `json:"functional_amount_delta"`
}

var (
	ErrFXRateNotFound = errorString("no FX rate has been recorded for this currency pair")
	ErrInvalidFXRate  = errorString("fx rate must be a positive number")
)

// ── FXExposureSnapshot (Wave 15) ────────────────────────────────────────────
//
// GetFXExposure/RunFXScenario above remain exactly what they were: live,
// never-persisted composition reads. FXExposureSnapshot is the doc's
// separate, real entity — CalculateFXExposure persists what
// buildExposure (internal/handler/bnk10_handler.go) already computes,
// with the same Calculated->Published->Superseded lifecycle Wave 14 gave
// BNK-08's CashPositionSnapshot. RunFXScenario is UNCHANGED — its
// hypothetical-rate output is never written here, keeping the doc's own
// "scenario outputs remain analytical and separate from approved
// treasury actions" rule structurally true, not just documented.
const (
	FXExposureCalculated = "CALCULATED"
	FXExposurePublished  = "PUBLISHED"
	FXExposureSuperseded = "SUPERSEDED"
)

// FXExposureStale is BNK-10's staleness evaluated at now rather than
// frozen at calculation, mirroring CashPositionStale: true when the
// calculation itself used a stale rate, or when the recorded rate it used
// has since aged past FXRateStalenessThreshold. A same-currency snapshot
// (rateVersion empty: the identity rate, no recorded rate behind it) never
// goes stale on rate age.
func FXExposureStale(staleAtCalculation bool, rateVersion string, rateAsOf, now time.Time) bool {
	if staleAtCalculation {
		return true
	}
	return rateVersion != "" && now.Sub(rateAsOf) > FXRateStalenessThreshold
}

func CanPublishFXExposure(status string) bool { return status == FXExposureCalculated }
func CanSupersedeFXExposure(status string) bool {
	return status == FXExposureCalculated || status == FXExposurePublished
}

// FXExposureSnapshot is BNK-10's real persisted entity.
type FXExposureSnapshot struct {
	SnapshotID         string    `json:"snapshot_id"`
	TenantID           string    `json:"tenant_id"`
	LegalEntityID      string    `json:"legal_entity_id"`
	ExposureCurrency   string    `json:"exposure_currency"`
	FunctionalCurrency string    `json:"functional_currency"`
	AsOfTimestamp      time.Time `json:"as_of_timestamp"`

	RateUsed    Decimal   `json:"rate_used"`
	RateAsOf    time.Time `json:"rate_as_of"`
	RateVersion string    `json:"rate_version,omitempty"`
	// NettingScope records what this calculation's scope actually was —
	// see this file's own doc comment: always single-entity today, never
	// silently implying a netting algorithm that doesn't exist.
	NettingScope string `json:"netting_scope"`

	Buckets             []FXExposureBucket `json:"buckets"`
	GrossExposureAmount Decimal            `json:"gross_exposure_amount"`
	NetExposureAmount   Decimal            `json:"net_exposure_amount"`

	Status string `json:"status"`
	// EffectiveStatus mirrors BNK-08's own derived-staleness pattern:
	// PUBLISHED becomes "STALE" (never stored) when HasStaleComponent.
	EffectiveStatus        string     `json:"effective_status"`
	HasStaleComponent      bool       `json:"has_stale_component"`
	PublishedByPrincipalID string     `json:"published_by_principal_id,omitempty"`
	PublishedAt            *time.Time `json:"published_at,omitempty"`
	SupersededBy           *string    `json:"superseded_by,omitempty"`

	CalculatedByPrincipalID string    `json:"calculated_by_principal_id"`
	CorrelationID           string    `json:"correlation_id,omitempty"`
	CreatedAt               time.Time `json:"created_at"`

	// TR-17: the source population this snapshot was calculated from.
	// Empty on a snapshot calculated before TR-17.
	SourcePopulationHash  string             `json:"source_population_hash,omitempty"`
	SourcePopulationCount int                `json:"source_population_count"`
	BankBalances          []FXBankBalanceRef `json:"bank_balances,omitempty"`

	// TR-17b1 (B56), as on FXExposureResponse. ReportingCurrency is always FunctionalCurrency, the column's name from
	// before. The rest is empty on a snapshot calculated before TR-17b1: its functional_currency was whatever the
	// caller sent, and nothing recorded what it covered or what kind of rate it used.
	ReportingCurrency               string            `json:"reporting_currency"`
	EntityFunctionalCurrency        string            `json:"entity_functional_currency,omitempty"`
	EntityFunctionalCurrencySource  string            `json:"entity_functional_currency_source,omitempty"`
	EntityFunctionalCurrencyVersion *int64            `json:"entity_functional_currency_version,omitempty"`
	Coverage                        []FXCoverageEntry `json:"coverage,omitempty"`
	RateBasis                       string            `json:"rate_basis,omitempty"`
	RateBasisNote                   string            `json:"rate_basis_note,omitempty"`
}

// FXExposureCalculation is buildExposure's result, handed to the store to
// persist — same "handler composes, store persists" split Wave 14 uses.
type FXExposureCalculation struct {
	RateUsed            Decimal
	RateAsOf            time.Time
	RateVersion         string
	HasStaleComponent   bool
	Buckets             []FXExposureBucket
	GrossExposureAmount Decimal
	NetExposureAmount   Decimal
	AsOfTimestamp       time.Time

	SourcePopulationHash  string // TR-17
	SourcePopulationCount int
	BankBalances          []FXBankBalanceRef

	// TR-17b1: the entity's functional currency (REF-01), the coverage and the rate basis.
	EntityFunctional EntityFunctionalCurrency
	Coverage         []FXCoverageEntry
	RateBasis        string
}

// CalculateFXExposureParams. FunctionalCurrency is the reporting currency (TR-17b1: the column keeps its name from
// before); the entity's functional currency is FXExposureCalculation.EntityFunctional.
type CalculateFXExposureParams struct {
	TenantID, LegalEntityID, ExposureCurrency, FunctionalCurrency string
	NettingScope                                                  string
	CorrelationID                                                 string
	ActorPrincipalID                                              string
}

type RefreshFXExposureParams struct {
	CalculateFXExposureParams
	PriorSnapshotID string
}

type PublishFXExposureParams struct {
	TenantID, SnapshotID, ActorPrincipalID string
}

type SupersedeFXExposureParams struct {
	TenantID, SnapshotID, NewSnapshotID string
}

var (
	ErrFXExposureSnapshotNotFound  = errorString("fx exposure snapshot not found")
	ErrInvalidFXExposureTransition = errorString("fx exposure snapshot is not in a state that permits this action")
	// ErrFXExposureStaleCannotPublish mirrors
	// ErrCashPositionStaleCannotPublish — a snapshot calculated from a
	// stale FX rate cannot be marked authoritative.
	ErrFXExposureStaleCannotPublish = errorString("fx exposure snapshot was calculated from a stale rate and cannot be published as current")
	// ErrFXExposureScopeMismatch mirrors ErrCashPositionScopeMismatch: a
	// snapshot is superseded only by a different, live snapshot for the
	// same legal entity and currency pair.
	ErrFXExposureScopeMismatch = errorString("an fx exposure snapshot can only be superseded by another live snapshot for the same legal entity and currency pair")
)
