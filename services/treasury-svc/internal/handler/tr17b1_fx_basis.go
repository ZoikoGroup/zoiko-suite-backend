package handler

// TR-17b1 (SPEC_DEVIATIONS B56): an FX exposure is measured against the legal entity's functional currency from REF-01
// and translated into the reporting currency the caller asks for; it lists what it covers and what it was translated
// at. ZS-SVC-E-001 BNK-10: business input "reporting currency", server-resolved "functional currency; monetary/non-
// monetary classification where relevant; approved spot/forward/reference rates". Decision request T15a, T15b
// (coverage list only), T15e, T15f (label only).

import (
	"context"
	"errors"
	"net/http"

	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
)

// EntityFunctionalCurrencies is REF-01 (internal/ref01): a legal entity's functional currency.
// domain.ErrLegalEntityNotInRegistry when the registry has no such entity in the tenant; any other error means it could
// not be asked.
type EntityFunctionalCurrencies interface {
	FunctionalCurrency(ctx context.Context, tenantID, legalEntityID string) (*domain.EntityFunctionalCurrency, error)
}

// WithEntityFunctionalCurrencies wires REF-01. Without it every FX exposure calculation answers 503.
func (h *Handler) WithEntityFunctionalCurrencies(e EntityFunctionalCurrencies) *Handler {
	h.entityCurrencies = e
	return h
}

// fxReportingCurrency reads a BNK-10 request's reporting currency, answering 400 itself when the request lacks its
// scope. reporting_currency is the currency figures are translated into; functional_currency, its name before TR-17b1,
// is still accepted and means the same. Sent together they must agree: one request cannot ask for two. Reads of stored
// snapshots use this alone, so a snapshot stored before TR-17b1 under any currency text can still be read.
func fxReportingCurrency(w http.ResponseWriter, legalEntityID, exposure, reporting, formerName string) (string, bool) {
	if reporting == "" {
		reporting = formerName
	} else if formerName != "" && formerName != reporting {
		writeError(w, http.StatusBadRequest, "conflicting_fields",
			"reporting_currency and functional_currency (its former name) were both sent with different values")
		return "", false
	}
	if legalEntityID == "" || exposure == "" || reporting == "" {
		writeError(w, http.StatusBadRequest, "missing_fields",
			"legal_entity_id, exposure_currency and reporting_currency (or its former name functional_currency) are required")
		return "", false
	}
	return reporting, true
}

// fxCurrencies is fxReportingCurrency for a calculation: both currencies must also be ISO 4217 codes, so "eur" cannot
// pass as a currency other than the functional "EUR".
func fxCurrencies(w http.ResponseWriter, legalEntityID, exposure, reporting, formerName string) (string, bool) {
	reporting, ok := fxReportingCurrency(w, legalEntityID, exposure, reporting, formerName)
	if !ok {
		return "", false
	}
	if !domain.ValidCurrencyCode(exposure) || !domain.ValidCurrencyCode(reporting) {
		writeError(w, http.StatusBadRequest, "invalid_currency", "exposure_currency and reporting_currency must be ISO 4217 codes: three capital letters")
		return "", false
	}
	return reporting, true
}

// resolveFXFunctionalCurrency asks REF-01 for the legal entity's functional currency, answering the request itself when
// it cannot be used: 422 legal_entity_not_found, 503 functional_currency_unavailable (fail closed: never the caller's
// claim in its place), 422 not_a_foreign_currency when the exposure currency is the functional currency.
func (h *Handler) resolveFXFunctionalCurrency(w http.ResponseWriter, r *http.Request, tenantID, legalEntityID, exposureCurrency string) (*domain.EntityFunctionalCurrency, bool) {
	if h.entityCurrencies == nil {
		writeError(w, http.StatusServiceUnavailable, "functional_currency_unavailable", "the legal entity registry (REF-01) is not configured, so the functional currency cannot be resolved")
		return nil, false
	}
	fc, err := h.entityCurrencies.FunctionalCurrency(r.Context(), tenantID, legalEntityID)
	switch {
	case errors.Is(err, domain.ErrLegalEntityNotInRegistry):
		writeError(w, http.StatusUnprocessableEntity, "legal_entity_not_found", err.Error())
		return nil, false
	case err != nil:
		h.log.Error("FX exposure: REF-01 functional currency unavailable", zap.String("legal_entity_id", legalEntityID), zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "functional_currency_unavailable", "the legal entity's functional currency cannot be read from the registry (REF-01)")
		return nil, false
	case fc == nil || !domain.ValidCurrencyCode(fc.Currency):
		writeError(w, http.StatusServiceUnavailable, "functional_currency_unavailable", "the registry (REF-01) answered no usable functional currency")
		return nil, false
	}
	if fc.Currency == exposureCurrency {
		writeError(w, http.StatusUnprocessableEntity, "not_a_foreign_currency", string(domain.ErrNotAForeignCurrency)+" ("+fc.Currency+", REF-01)")
		return nil, false
	}
	return fc, true
}

// fxRateBasis is what exposure in exposureCurrency is translated into reportingCurrency at.
func (h *Handler) fxRateBasis(exposureCurrency, reportingCurrency string) string {
	switch {
	case exposureCurrency == reportingCurrency:
		return domain.FXRateBasisIdentity
	case h.fxRates != nil:
		return domain.FXRateBasisREF03Spot
	default:
		return domain.FXRateBasisTreasuryRecorded
	}
}
