// BNK-10 FX Exposure's HTTP surface — RecordFXRate, GetFXExposure,
// RunFXScenario. See internal/domain/bnk10.go's own doc comment for the
// honest scope: no real market-data feed exists, and RunFXScenario makes
// no outbound call to any payment/transfer-capable service — structurally,
// not just by policy, since this file imports nothing from
// internal/clients/bnk09_clients.go.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"sort"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

const actionRecordFXRate = "TREASURY_FX_RATE_RECORD"

// actionRunFXScenario is BNK-10's fx.scenario.run (TR-10).
const actionRunFXScenario = "TREASURY_FX_SCENARIO_RUN"

// platformScope is authorization-svc's sentinel for a platform-level
// decision (validation.go's PlatformScopeSentinel), the same literal
// financial-control-svc and governance-decision-log-svc send. An empty
// legal_entity_id is a 400 there, which the authz client reports as the
// authorization plane being unavailable.
const platformScope = "PLATFORM"

func fxCurrencyPair(exposureCurrency, functionalCurrency string) string {
	return exposureCurrency + "/" + functionalCurrency
}

// FXRates is where exposure translation takes its rate from when it is not treasury's own fx_rates table: REF-03
// (internal/ref03), with FX_RATE_SOURCE_MODE=registry. domain.ErrFXRateNotFound when there is no rate; any other
// error means the source could not be asked.
type FXRates interface {
	Latest(ctx context.Context, tenantID, base, quote string) (*domain.FXRate, error)
}

// WithFXRates makes REF-03 the rate source for exposure translation; treasury's own fx_rates then take no new rates.
func (h *Handler) WithFXRates(r FXRates) *Handler {
	h.fxRates = r
	return h
}

// latestRate is the rate exposure is translated at: REF-03's in registry mode, else the latest recorded here.
func (h *Handler) latestRate(ctx context.Context, tenantID, exposureCurrency, functionalCurrency string) (*domain.FXRate, error) {
	if h.fxRates != nil {
		return h.fxRates.Latest(ctx, tenantID, exposureCurrency, functionalCurrency)
	}
	return h.store.GetLatestFXRate(ctx, tenantID, fxCurrencyPair(exposureCurrency, functionalCurrency))
}

// ── POST /v1/treasury/fx/rates ────────────────────────────────────────────

type recordFXRateRequest struct {
	CurrencyPair string         `json:"currency_pair"`
	Rate         domain.Decimal `json:"rate"`
	EffectiveAt  time.Time      `json:"effective_at"`
}

func (h *Handler) RecordFXRate(w http.ResponseWriter, r *http.Request) {
	var req recordFXRateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if req.CurrencyPair == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "currency_pair")
		return
	}
	// NUMERIC(20,8): a rate with more than eight decimal places is refused,
	// never rounded by the column.
	if _, err := domain.ValidateRate(req.Rate); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_rate", err.Error())
		return
	}
	if req.EffectiveAt.IsZero() {
		req.EffectiveAt = time.Now().UTC()
	}

	tenantID := svcmiddleware.TenantFromContext(r.Context())
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	// Platform-level action: an FX rate isn't scoped to one legal entity,
	// it's a market observation shared across every entity that reports in
	// that currency pair. Before, this sent an empty legal_entity_id, which
	// authorization-svc refuses with a 400, so every RecordFXRate failed as
	// 503 authz_unavailable.
	if err := h.authz.CheckAllowed(r.Context(), principalID, platformScope, actionRecordFXRate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	// Registry mode: a rate recorded here would never be used. REF-03 owns exchange rates.
	if h.fxRates != nil {
		writeError(w, http.StatusConflict, "fx_rates_owned_by_ref03",
			"exchange rates are kept in REF-03 (tenant-entity-registry-svc): ingest them with POST /v1/fx/observations and approve them into a rate set there")
		return
	}

	rate, err := h.store.RecordFXRate(r.Context(), domain.RecordFXRateParams{
		TenantID: tenantID, CurrencyPair: req.CurrencyPair, Rate: req.Rate,
		EffectiveAt: req.EffectiveAt, RecordedByPrincipalID: principalID,
	})
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "store_error", err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, rate)
}

// buildExposure composes AR/AP/obligations for legalEntityID (reusing the
// exact same client calls EffectiveCashResponse already makes), buckets
// each flow into a maturity window by days-to-due, and converts to the
// functional currency at the given rate. Shared by GetFXExposure (the
// real recorded rate) and RunFXScenario (a caller-supplied hypothetical
// one) so both use identical bucketing logic.
func (h *Handler) buildExposure(r *http.Request, tenantID, legalEntityID, exposureCurrency, functionalCurrency string, rate domain.Decimal, rateAsOf time.Time, rateIsStale bool) (*domain.FXExposureResponse, error) {
	inflows, outflows, err := h.clients.GetLiquidityForecastData(r.Context(), tenantID, legalEntityID, exposureCurrency)
	if err != nil {
		return nil, err
	}
	// TR-17: the entity's own balances in the exposure currency are
	// exposure too (BNK-10 "foreign-currency bank balances").
	balances, missing, err := h.fxBankBalances(r.Context(), legalEntityID, exposureCurrency)
	if err != nil {
		return nil, err
	}
	population := domain.FXSourcePopulation{Inflows: inflows, Outflows: outflows, BankBalances: balances, MissingBankBalances: missing}
	populationHash, populationCount, err := population.Hash()
	if err != nil {
		return nil, err
	}

	type bucketKey struct{ bucket, category string }
	sums := map[bucketKey]*big.Rat{}
	add := func(key bucketKey, amount domain.Decimal, sign int) error {
		rr, rerr := amount.Rat()
		if rerr != nil {
			return rerr
		}
		if sums[key] == nil {
			sums[key] = new(big.Rat)
		}
		if sign < 0 {
			rr.Neg(rr)
		}
		sums[key].Add(sums[key], rr)
		return nil
	}
	bucketOf := func(due time.Time) string {
		days := int(time.Until(due).Hours() / 24)
		switch {
		case days <= 30:
			return "0-30D"
		case days <= 90:
			return "31-90D"
		case days <= 180:
			return "91-180D"
		case days <= 365:
			return "181-365D"
		default:
			return "365D+"
		}
	}
	for _, f := range inflows {
		if err := add(bucketKey{bucketOf(f.DueDate), f.Category}, f.Amount, 1); err != nil {
			return nil, err
		}
	}
	for _, f := range outflows {
		if err := add(bucketKey{bucketOf(f.DueDate), f.Category}, f.Amount, -1); err != nil {
			return nil, err
		}
	}
	for _, b := range balances {
		if err := add(bucketKey{domain.FXBucketCurrent, domain.FXCategoryBankBalance}, b.Amount, 1); err != nil {
			return nil, err
		}
	}

	rateRat, err := rate.Rat()
	if err != nil {
		return nil, err
	}

	resp := &domain.FXExposureResponse{
		TenantID: tenantID, LegalEntityID: legalEntityID,
		ExposureCurrency: exposureCurrency, FunctionalCurrency: functionalCurrency,
		RateUsed: rate, RateAsOf: rateAsOf, RateIsStale: rateIsStale,
		AsOfTimestamp: time.Now().UTC(),
		BankBalances:  balances, SourceIsStale: fxBalancesStale(balances, missing, time.Now()),
		SourcePopulationHash: populationHash, SourcePopulationCount: populationCount,
	}
	totalExposure := new(big.Rat)
	totalFunctional := new(big.Rat)
	for k, amount := range sums {
		// Exposure-currency sums are exact until this point. Both figures
		// are rendered at the NUMERIC(20,4) money scale, halves away from
		// zero: the persisted snapshot columns cannot hold more, and
		// rounding the bucket (not just the total) keeps the total equal
		// to the sum of the buckets the API returns.
		exposure, err := domain.Decimal(domain.CanonicalAmount(amount)).Rounded(domain.MoneyScale)
		if err != nil {
			return nil, err
		}
		functionalExact := new(big.Rat).Mul(amount, rateRat)
		functional, err := domain.Decimal(domain.CanonicalAmount(functionalExact)).Rounded(domain.MoneyScale)
		if err != nil {
			return nil, err
		}
		resp.Buckets = append(resp.Buckets, domain.FXExposureBucket{
			MaturityBucket: k.bucket, Category: k.category,
			ExposureCurrencyAmount: exposure, FunctionalCurrencyAmount: functional,
		})
		er, _ := exposure.Rat()
		fr, _ := functional.Rat()
		totalExposure.Add(totalExposure, er)
		totalFunctional.Add(totalFunctional, fr)
	}
	domain.SortFXBuckets(resp.Buckets)
	resp.TotalExposureAmount = domain.Decimal(domain.CanonicalAmount(totalExposure))
	resp.TotalFunctionalAmount = domain.Decimal(domain.CanonicalAmount(totalFunctional))
	return resp, nil
}

// fxBankBalances (TR-17) is the latest balance of every ACTIVE account the
// legal entity holds in currency, the same accounts a cash position counts
// (composeBankBalancesCtx). An ACTIVE account with no balance is returned
// as missing, not skipped; a store failure fails the calculation.
func (h *Handler) fxBankBalances(ctx context.Context, legalEntityID, currency string) ([]domain.FXBankBalanceRef, []string, error) {
	accts, err := h.store.ListBankAccounts(ctx, legalEntityID)
	if err != nil {
		return nil, nil, err
	}
	var ids []string
	for _, a := range accts {
		if a.CurrencyCode == currency && a.AccountStatus == domain.BankAccountActive {
			ids = append(ids, a.BankAccountID)
		}
	}
	sort.Strings(ids) // balances come back in one order
	if len(ids) == 0 {
		return nil, nil, nil
	}
	latest, err := h.store.GetLatestCashBalances(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	var refs []domain.FXBankBalanceRef
	var missing []string
	for _, id := range ids {
		b := latest[id]
		if b == nil {
			missing = append(missing, id)
			continue
		}
		refs = append(refs, domain.FXBankBalanceRef{BankAccountID: id, BalanceID: b.BalanceID, Amount: b.AvailableBalance, AsOfTimestamp: b.AsOfTimestamp})
	}
	return refs, missing, nil
}

// fxBalancesStale: a missing balance, or one older than the bank-balance
// threshold, makes the exposure's source stale, as it does a cash position.
func fxBalancesStale(refs []domain.FXBankBalanceRef, missing []string, now time.Time) bool {
	if len(missing) > 0 {
		return true
	}
	for _, b := range refs {
		// The same rule as every other treasury view (ZS-TR-CTO-001
		// T1/T7): aged to the threshold, or dated after now.
		if domain.BankBalanceStale(b.AsOfTimestamp, now) {
			return true
		}
	}
	return false
}

// ── GET /v1/treasury/fx/exposure ──────────────────────────────────────────

func (h *Handler) GetFXExposure(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	legalEntityID := q.Get("legal_entity_id")
	exposureCurrency := q.Get("exposure_currency")
	functionalCurrency := q.Get("functional_currency")
	if legalEntityID == "" || exposureCurrency == "" || functionalCurrency == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id, exposure_currency and functional_currency are required")
		return
	}

	tenantID := svcmiddleware.TenantFromContext(r.Context())
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionViewPositions); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	rate := domain.Decimal("1")
	var rateAsOf time.Time
	var rateIsStale bool
	if exposureCurrency != functionalCurrency {
		fxRate, err := h.latestRate(r.Context(), tenantID, exposureCurrency, functionalCurrency)
		if err != nil {
			switch {
			case errors.Is(err, domain.ErrFXRateNotFound):
				writeError(w, http.StatusUnprocessableEntity, "fx_rate_not_recorded", err.Error())
			case h.fxRates != nil:
				writeError(w, http.StatusServiceUnavailable, "fx_rate_source_unavailable", err.Error())
			default:
				writeError(w, http.StatusServiceUnavailable, "store_error", err.Error())
			}
			return
		}
		rate = fxRate.Rate
		rateAsOf = fxRate.EffectiveAt
		rateIsStale = time.Since(rateAsOf) > domain.FXRateStalenessThreshold
	} else {
		rateAsOf = time.Now().UTC()
	}

	resp, err := h.buildExposure(r, tenantID, legalEntityID, exposureCurrency, functionalCurrency, rate, rateAsOf, rateIsStale)
	if err != nil {
		h.log.Error("GetFXExposure: composition failed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "upstream_dependency_unavailable", "cannot compose FX exposure: AP/AR, obligations or bank balance data unavailable")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// ── POST /v1/treasury/fx/scenario ─────────────────────────────────────────
//
// Pure computation: reuses buildExposure with the caller-supplied
// hypothetical rate, and separately with the real latest recorded rate for
// comparison. Neither path calls anything beyond the existing AP/AR/
// obligations clients — no payment, ledger or intercompany client is
// imported by this file, so this handler cannot move money even if asked
// to; that is a structural property of the package, not a runtime check.
func (h *Handler) RunFXScenario(w http.ResponseWriter, r *http.Request) {
	var req domain.RunFXScenarioRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if req.LegalEntityID == "" || req.ExposureCurrency == "" || req.FunctionalCurrency == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id, exposure_currency and functional_currency are required")
		return
	}
	if req.HypotheticalRate == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "hypothetical_rate")
		return
	}
	// Same NUMERIC(20,8) rule as a recorded rate: refuse, never round.
	if _, err := domain.ValidateRate(req.HypotheticalRate); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_rate", err.Error())
		return
	}

	tenantID := svcmiddleware.TenantFromContext(r.Context())
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	// TR-10: BNK-10's own permission, fx.scenario.run, not the positions
	// view (access-control-svc migration 000072).
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionRunFXScenario); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	// The "current" side of the comparison needs a recorded rate, exactly
	// as GetFXExposure does. Before, a missing rate silently became 1.0 with
	// a zero as-of time and no staleness flag, so the delta compared the
	// hypothetical rate against parity and presented that as current.
	currentRate, currentRateAsOf, _, currentRateIsStale, notRecorded, err := h.resolveExposureRate(r, tenantID, req.ExposureCurrency, req.FunctionalCurrency)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "store_error", err.Error())
		return
	}
	if notRecorded {
		writeError(w, http.StatusUnprocessableEntity, "fx_rate_not_recorded", string(domain.ErrFXRateNotFound))
		return
	}

	current, err := h.buildExposure(r, tenantID, req.LegalEntityID, req.ExposureCurrency, req.FunctionalCurrency, currentRate, currentRateAsOf, currentRateIsStale)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "upstream_dependency_unavailable", "cannot compose current FX exposure")
		return
	}
	scenario, err := h.buildExposure(r, tenantID, req.LegalEntityID, req.ExposureCurrency, req.FunctionalCurrency, req.HypotheticalRate, time.Now().UTC(), false)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "upstream_dependency_unavailable", "cannot compose scenario FX exposure")
		return
	}

	delta, err := scenario.TotalFunctionalAmount.Sub(current.TotalFunctionalAmount)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "invalid_amount", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, domain.FXScenarioResponse{
		Current: *current, Scenario: *scenario,
		FunctionalAmountDelta: delta,
	})
}

// ── FXExposureSnapshot (Wave 15) ────────────────────────────────────────────

func (h *Handler) writeFXExposureErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrFXExposureSnapshotNotFound):
		writeError(w, http.StatusNotFound, "fx_exposure_snapshot_not_found", err.Error())
	case errors.Is(err, domain.ErrInvalidFXExposureTransition):
		writeError(w, http.StatusConflict, "invalid_transition", err.Error())
	case errors.Is(err, domain.ErrFXExposureStaleCannotPublish):
		writeError(w, http.StatusConflict, "stale_cannot_publish", err.Error())
	case errors.Is(err, domain.ErrFXExposureScopeMismatch):
		writeError(w, http.StatusConflict, "snapshot_scope_mismatch", err.Error())
	default:
		h.log.Error("fx exposure snapshot operation failed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_error", err.Error())
	}
}

// resolveExposureRate is the same rate-resolution GetFXExposure already
// does, factored out so CalculateFXExposure can reuse it without
// duplicating the same-currency/no-rate-recorded/staleness logic.
func (h *Handler) resolveExposureRate(r *http.Request, tenantID, exposureCurrency, functionalCurrency string) (rate domain.Decimal, rateAsOf time.Time, rateVersion string, rateIsStale bool, notRecorded bool, err error) {
	if exposureCurrency == functionalCurrency {
		return "1", time.Now().UTC(), "", false, false, nil
	}
	fxRate, ferr := h.latestRate(r.Context(), tenantID, exposureCurrency, functionalCurrency)
	if ferr != nil {
		if errors.Is(ferr, domain.ErrFXRateNotFound) {
			return "", time.Time{}, "", false, true, nil
		}
		return "", time.Time{}, "", false, false, ferr
	}
	return fxRate.Rate, fxRate.EffectiveAt, fxRate.RateID, time.Since(fxRate.EffectiveAt) > domain.FXRateStalenessThreshold, false, nil
}

type calculateFXExposureRequest struct {
	LegalEntityID      string `json:"legal_entity_id"`
	ExposureCurrency   string `json:"exposure_currency"`
	FunctionalCurrency string `json:"functional_currency"`
	CorrelationID      string `json:"correlation_id"`
}

// buildFXExposureCalculation composes exposure via the exact same
// buildExposure GetFXExposure/RunFXScenario already use, and derives the
// gross/net figures a persisted snapshot needs.
func (h *Handler) buildFXExposureCalculation(r *http.Request, tenantID, legalEntityID, exposureCurrency, functionalCurrency string) (*domain.FXExposureCalculation, error) {
	rate, rateAsOf, rateVersion, rateIsStale, notRecorded, err := h.resolveExposureRate(r, tenantID, exposureCurrency, functionalCurrency)
	if err != nil {
		return nil, err
	}
	if notRecorded {
		return nil, domain.ErrFXRateNotFound
	}
	resp, err := h.buildExposure(r, tenantID, legalEntityID, exposureCurrency, functionalCurrency, rate, rateAsOf, rateIsStale)
	if err != nil {
		return nil, err
	}
	grossParts := make([]domain.Decimal, 0, len(resp.Buckets))
	for _, b := range resp.Buckets {
		abs, aerr := b.FunctionalCurrencyAmount.Abs()
		if aerr != nil {
			return nil, aerr
		}
		grossParts = append(grossParts, abs)
	}
	gross, err := domain.SumDecimals(grossParts...)
	if err != nil {
		return nil, err
	}
	return &domain.FXExposureCalculation{
		RateUsed: rate, RateAsOf: rateAsOf, RateVersion: rateVersion, HasStaleComponent: rateIsStale || resp.SourceIsStale,
		Buckets: resp.Buckets, GrossExposureAmount: gross, NetExposureAmount: resp.TotalFunctionalAmount,
		AsOfTimestamp:        resp.AsOfTimestamp,
		SourcePopulationHash: resp.SourcePopulationHash, SourcePopulationCount: resp.SourcePopulationCount,
		BankBalances: resp.BankBalances,
	}, nil
}

// CalculateFXExposure handles
// POST /v1/treasury/fx/exposure-snapshot/calculate — the doc's own
// CalculateFXExposure command. netting_scope is always this single
// legal entity — see domain.FXExposureSnapshot's own doc comment on why
// no broader netting is invented here.
func (h *Handler) CalculateFXExposure(w http.ResponseWriter, r *http.Request) {
	var req calculateFXExposureRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if req.LegalEntityID == "" || req.ExposureCurrency == "" || req.FunctionalCurrency == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id, exposure_currency and functional_currency are required")
		return
	}
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionCalculateFXExposure); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	calc, err := h.buildFXExposureCalculation(r, tenantID, req.LegalEntityID, req.ExposureCurrency, req.FunctionalCurrency)
	if err != nil {
		if errors.Is(err, domain.ErrFXRateNotFound) {
			writeError(w, http.StatusUnprocessableEntity, "fx_rate_not_recorded", err.Error())
			return
		}
		h.log.Error("CalculateFXExposure: composition failed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "upstream_dependency_unavailable", "cannot compose FX exposure: AP/AR, obligations or bank balance data unavailable")
		return
	}
	snap, err := h.store.CreateFXExposureSnapshot(r.Context(), domain.CalculateFXExposureParams{
		TenantID: tenantID, LegalEntityID: req.LegalEntityID, ExposureCurrency: req.ExposureCurrency, FunctionalCurrency: req.FunctionalCurrency,
		NettingScope: "SINGLE_ENTITY:" + req.LegalEntityID, CorrelationID: req.CorrelationID, ActorPrincipalID: principalID,
	}, *calc)
	if err != nil {
		h.writeFXExposureErr(w, err)
		return
	}
	h.publishFXExposureCalculated(r.Context(), r.Header.Get("X-Correlation-ID"), principalID, *snap)
	writeJSON(w, http.StatusCreated, snap)
}

type refreshFXExposureRequest struct {
	calculateFXExposureRequest
	PriorSnapshotID string `json:"prior_snapshot_id"`
}

// RefreshFXExposure handles
// POST /v1/treasury/fx/exposure-snapshot/refresh — recalculates and, if
// prior_snapshot_id is given, supersedes it with the new one, same
// "calculate again, retire the old one" shape as BNK-08's
// RefreshCashPosition.
func (h *Handler) RefreshFXExposure(w http.ResponseWriter, r *http.Request) {
	var req refreshFXExposureRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if req.LegalEntityID == "" || req.ExposureCurrency == "" || req.FunctionalCurrency == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id, exposure_currency and functional_currency are required")
		return
	}
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionCalculateFXExposure); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	calc, err := h.buildFXExposureCalculation(r, tenantID, req.LegalEntityID, req.ExposureCurrency, req.FunctionalCurrency)
	if err != nil {
		if errors.Is(err, domain.ErrFXRateNotFound) {
			writeError(w, http.StatusUnprocessableEntity, "fx_rate_not_recorded", err.Error())
			return
		}
		writeError(w, http.StatusServiceUnavailable, "upstream_dependency_unavailable", "cannot compose FX exposure")
		return
	}
	// One transaction, and the prior snapshot must be for this same legal
	// entity and currency pair — see RefreshCashPosition.
	snap, err := h.store.RefreshFXExposureSnapshot(r.Context(), domain.RefreshFXExposureParams{
		CalculateFXExposureParams: domain.CalculateFXExposureParams{
			TenantID: tenantID, LegalEntityID: req.LegalEntityID, ExposureCurrency: req.ExposureCurrency, FunctionalCurrency: req.FunctionalCurrency,
			NettingScope: "SINGLE_ENTITY:" + req.LegalEntityID, CorrelationID: req.CorrelationID, ActorPrincipalID: principalID,
		},
		PriorSnapshotID: req.PriorSnapshotID,
	}, *calc)
	if err != nil {
		h.writeFXExposureErr(w, err)
		return
	}
	h.publishFXExposureCalculated(r.Context(), r.Header.Get("X-Correlation-ID"), principalID, *snap)
	writeJSON(w, http.StatusCreated, snap)
}

// publishFXExposureCalculated fires the doc's own FXExposureCalculated
// event, plus FXExposureBecameStale when the calculation's own
// HasStaleComponent already flags a stale rate — same already-computed
// trigger mapping as BNK-08's publishCashPositionCalculated.
func (h *Handler) publishFXExposureCalculated(ctx context.Context, correlationID, actorID string, snap domain.FXExposureSnapshot) {
	// Events are now enqueued in the store layer (CreateFXExposureSnapshot)
	// via the transactional outbox pattern.
}

// PublishFXExposureSnapshot handles
// POST /v1/treasury/fx/exposure-snapshot/{snapshotID}/publish.
func (h *Handler) PublishFXExposureSnapshot(w http.ResponseWriter, r *http.Request) {
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	snapshotID := chi.URLParam(r, "snapshotID")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	snap, err := h.store.GetFXExposureSnapshot(r.Context(), tenantID, snapshotID)
	if err != nil {
		h.writeFXExposureErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, snap.LegalEntityID, actionPublishFXExposure); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	updated, err := h.store.PublishFXExposureSnapshot(r.Context(), domain.PublishFXExposureParams{
		TenantID: tenantID, SnapshotID: snapshotID, ActorPrincipalID: principalID,
	})
	if err != nil {
		h.writeFXExposureErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

type supersedeFXExposureRequest struct {
	NewSnapshotID string `json:"new_snapshot_id"`
}

// SupersedeFXExposureSnapshot handles
// POST /v1/treasury/fx/exposure-snapshot/{snapshotID}/supersede.
func (h *Handler) SupersedeFXExposureSnapshot(w http.ResponseWriter, r *http.Request) {
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	snapshotID := chi.URLParam(r, "snapshotID")
	var req supersedeFXExposureRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.NewSnapshotID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "new_snapshot_id is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	snap, err := h.store.GetFXExposureSnapshot(r.Context(), tenantID, snapshotID)
	if err != nil {
		h.writeFXExposureErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, snap.LegalEntityID, actionCalculateFXExposure); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	updated, err := h.store.SupersedeFXExposureSnapshot(r.Context(), domain.SupersedeFXExposureParams{
		TenantID: tenantID, SnapshotID: snapshotID, NewSnapshotID: req.NewSnapshotID,
	})
	if err != nil {
		h.writeFXExposureErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// GetFXExposureSnapshotLatest handles GET /v1/treasury/fx/exposure-snapshot
// — the most recently calculated snapshot for a legal entity + currency
// pair.
func (h *Handler) GetFXExposureSnapshotLatest(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	legalEntityID := q.Get("legal_entity_id")
	exposureCurrency := q.Get("exposure_currency")
	functionalCurrency := q.Get("functional_currency")
	if legalEntityID == "" || exposureCurrency == "" || functionalCurrency == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id, exposure_currency and functional_currency are required")
		return
	}
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionViewPositions); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	snap, err := h.store.GetLatestFXExposure(r.Context(), tenantID, legalEntityID, exposureCurrency, functionalCurrency)
	if err != nil {
		h.writeFXExposureErr(w, err)
		return
	}
	if snap == nil {
		writeError(w, http.StatusNotFound, "fx_exposure_snapshot_not_found", "no fx exposure has ever been calculated for this legal entity and currency pair")
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

// GetFXExposureSnapshotAsOf handles
// GET /v1/treasury/fx/exposure-snapshot/as-of.
func (h *Handler) GetFXExposureSnapshotAsOf(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	legalEntityID := q.Get("legal_entity_id")
	exposureCurrency := q.Get("exposure_currency")
	functionalCurrency := q.Get("functional_currency")
	if legalEntityID == "" || exposureCurrency == "" || functionalCurrency == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id, exposure_currency and functional_currency are required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionViewPositions); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	asOf := time.Now().UTC()
	if raw := q.Get("at"); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_field", "at must be an RFC3339 timestamp")
			return
		}
		asOf = parsed
	}
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	snap, err := h.store.GetFXExposureAsOf(r.Context(), tenantID, legalEntityID, exposureCurrency, functionalCurrency, asOf)
	if err != nil {
		h.writeFXExposureErr(w, err)
		return
	}
	if snap == nil {
		writeError(w, http.StatusNotFound, "fx_exposure_snapshot_not_found", "no fx exposure snapshot existed as of the given time")
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

// GetFXCurrencyBreakdown handles
// GET /v1/treasury/fx/exposure-snapshot/currency-breakdown — the doc's
// own GetCurrencyBreakdown query for BNK-10: the latest snapshot for
// every exposure/functional currency pair a legal entity has ever
// calculated, mirroring BNK-08's identically-named query.
func (h *Handler) GetFXCurrencyBreakdown(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	legalEntityID := q.Get("legal_entity_id")
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id is required")
		return
	}
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionViewPositions); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	snaps, err := h.store.ListFXCurrencyBreakdown(r.Context(), tenantID, legalEntityID)
	if err != nil {
		h.writeFXExposureErr(w, err)
		return
	}
	if snaps == nil {
		snaps = []domain.FXExposureSnapshot{}
	}
	writeJSON(w, http.StatusOK, snaps)
}

// GetMaturityProfile handles
// GET /v1/treasury/fx/exposure-snapshot/maturity-profile — the doc's own
// GetMaturityProfile query: an honest projection of the latest
// snapshot's own Buckets, which already carry maturity-bucket data (see
// buildExposure) — not a new bucketing mechanism.
func (h *Handler) GetMaturityProfile(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	legalEntityID := q.Get("legal_entity_id")
	exposureCurrency := q.Get("exposure_currency")
	functionalCurrency := q.Get("functional_currency")
	if legalEntityID == "" || exposureCurrency == "" || functionalCurrency == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id, exposure_currency and functional_currency are required")
		return
	}
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionViewPositions); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	snap, err := h.store.GetLatestFXExposure(r.Context(), tenantID, legalEntityID, exposureCurrency, functionalCurrency)
	if err != nil {
		h.writeFXExposureErr(w, err)
		return
	}
	if snap == nil {
		writeError(w, http.StatusNotFound, "fx_exposure_snapshot_not_found", "no fx exposure has ever been calculated for this legal entity and currency pair")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"snapshot_id": snap.SnapshotID,
		"as_of":       snap.AsOfTimestamp,
		"buckets":     snap.Buckets,
	})
}

// GetSourceLineage handles
// GET /v1/treasury/fx/exposure-snapshot/{snapshotID}/lineage — the doc's
// own GetSourceLineage query: an honest projection of the evidence
// fields the snapshot already records (rate version/as-of, netting
// scope, calculation actor, correlation) — see the doc's own "Evidence &
// lineage" build requirement for BNK-10.
//
// Like every other FX exposure read it needs a principal with view
// permission in the snapshot's legal entity; before, a tenant header was
// enough.
func (h *Handler) GetSourceLineage(w http.ResponseWriter, r *http.Request) {
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	snapshotID := chi.URLParam(r, "snapshotID")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	snap, err := h.store.GetFXExposureSnapshot(r.Context(), tenantID, snapshotID)
	if err != nil {
		h.writeFXExposureErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, snap.LegalEntityID, actionViewPositions); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"snapshot_id":                snap.SnapshotID,
		"rate_used":                  snap.RateUsed,
		"rate_as_of":                 snap.RateAsOf,
		"rate_version":               snap.RateVersion,
		"netting_scope":              snap.NettingScope,
		"has_stale_component":        snap.HasStaleComponent,
		"source_population_hash":     snap.SourcePopulationHash,
		"source_population_count":    snap.SourcePopulationCount,
		"bank_balances":              snap.BankBalances,
		"calculated_by_principal_id": snap.CalculatedByPrincipalID,
		"correlation_id":             snap.CorrelationID,
		"created_at":                 snap.CreatedAt,
	})
}
