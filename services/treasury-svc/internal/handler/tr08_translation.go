package handler

// Tracker TR-08 (SPEC_DEVIATIONS A15, B41; directive ZS-FIN-CTO-002 T11): a cash position counts every active account
// of the entity, translating other currencies into the reporting currency at REF-03's approved SPOT rate. Payment
// authorization never reads this: it keeps the payer account's native balance (composeBankBalancesCtx).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"

	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
)

// CashTranslationRates is REF-03's direct SPOT rate (internal/ref03 Rates.SpotRate, FX_RATE_SOURCE_MODE=registry).
type CashTranslationRates interface {
	SpotRate(ctx context.Context, tenantID, base, quote string) (*domain.TranslationRate, error)
}

// WithCashTranslationRates makes REF-03 the source cash positions translate at. Without it, every balance not in the
// reporting currency is excluded (RATE_SOURCE_DISABLED) and the position is partial.
func (h *Handler) WithCashTranslationRates(r CashTranslationRates) *Handler {
	h.cashRates = r
	return h
}

// composeTranslatedBankBalances is the bank-balance half of a cash position in the reporting currency: every ACTIVE
// account's latest balance, translated when it is in another currency.
//
//   - A balance whose currency has no usable rate is excluded from the total and listed with its reason.
//   - The total is the exact sum of balances and translated products, rounded once to the reporting currency's minor
//     units, half away from zero; each translated line is rounded for display, and the residual is the total minus
//     the displayed lines.
//   - An ACTIVE account with no balance makes the position partial (stale), as before.
func (h *Handler) composeTranslatedBankBalances(ctx context.Context, tenantID, legalEntityID, reporting string, asOf time.Time) (*domain.CashTranslation, []domain.CashPositionAccountLine, domain.Decimal, bool, error) {
	accts, err := h.store.ListBankAccounts(ctx, legalEntityID)
	if err != nil {
		return nil, nil, "0", false, &composeErr{http.StatusServiceUnavailable, "store_error", err}
	}
	var eligible []domain.BankAccount
	var ids []string
	foreign := map[string]bool{}
	for _, acct := range accts {
		if acct.AccountStatus != domain.BankAccountActive {
			continue
		}
		eligible = append(eligible, acct)
		ids = append(ids, acct.BankAccountID)
		if acct.CurrencyCode != reporting {
			foreign[acct.CurrencyCode] = true
		}
	}
	balances, err := h.store.GetLatestCashBalances(ctx, ids)
	if err != nil {
		return nil, nil, "0", false, &composeErr{http.StatusServiceUnavailable, "store_error",
			fmt.Errorf("bank balances cannot be read; cash position cannot be calculated reliably: %w", err)}
	}

	tr := &domain.CashTranslation{PolicyVersion: domain.CashTranslationPolicyVersion, Rates: map[string]domain.TranslationRate{},
		NativeBankTotals: map[string]domain.Decimal{}, Exclusions: []domain.TranslationExclusion{}}
	excluded := map[string][2]string{} // currency -> reason, detail
	if len(foreign) > 0 && h.cashRates == nil {
		// No approved source: nothing is translated, so no rounding is needed either.
		for c := range foreign {
			excluded[c] = [2]string{domain.TranslationRateSourceDisabled, "FX_RATE_SOURCE_MODE is not registry: no approved rate source"}
		}
	} else if len(foreign) > 0 {
		if h.currency == nil {
			return nil, nil, "0", false, &composeErr{http.StatusServiceUnavailable, "currency_registry_unavailable",
				errors.New("the reporting currency's minor units cannot be read; balances in other currencies cannot be translated")}
		}
		units, err := h.currency.MinorUnits(ctx, reporting, asOf)
		if err != nil {
			return nil, nil, "0", false, &composeErr{http.StatusServiceUnavailable, "currency_registry_unavailable",
				fmt.Errorf("the minor units of %s cannot be read: %w", reporting, err)}
		}
		if units > domain.MaxReportingMinorUnits {
			return nil, nil, "0", false, &composeErr{http.StatusUnprocessableEntity, "reporting_currency_too_precise",
				fmt.Errorf("%w: %s has %d", domain.ErrReportingCurrencyTooPrecise, reporting, units)}
		}
		tr.ReportingMinorUnits = units
		currencies := make([]string, 0, len(foreign))
		for c := range foreign {
			currencies = append(currencies, c)
		}
		sort.Strings(currencies)
		for _, c := range currencies {
			rate, err := h.cashRates.SpotRate(ctx, tenantID, c, reporting)
			switch {
			case err == nil:
				tr.Rates[c] = *rate
			case errors.Is(err, domain.ErrFXRateNotFound):
				excluded[c] = [2]string{domain.TranslationRateMissing, err.Error()}
			case errors.Is(err, domain.ErrTranslationRateInvalid):
				excluded[c] = [2]string{domain.TranslationRateInvalid, err.Error()}
			default:
				h.log.Warn("cash position: REF-03 rate could not be read; the currency is excluded", zap.String("currency", c), zap.Error(err))
				excluded[c] = [2]string{domain.TranslationRateUnavailable, err.Error()}
			}
		}
	}

	exact, shown := domain.Decimal("0"), domain.Decimal("0")
	var breakdown []domain.CashPositionAccountLine
	missing := false
	for _, acct := range eligible {
		bal := balances[acct.BankAccountID]
		if bal == nil {
			missing = true
			h.log.Warn("cash position: active account has no bank balance — position is partial",
				zap.String("legal_entity_id", legalEntityID), zap.String("bank_account_id", acct.BankAccountID))
			continue
		}
		c := acct.CurrencyCode
		if tr.NativeBankTotals[c], err = tr.NativeBankTotals[c].OrZero().Add(bal.AvailableBalance); err != nil {
			return nil, nil, "0", false, &composeErr{http.StatusInternalServerError, "invalid_amount", err}
		}
		line := domain.CashPositionAccountLine{BankAccountID: acct.BankAccountID, AccountName: acct.AccountName,
			Balance: bal.AvailableBalance, AsOfTimestamp: bal.AsOfTimestamp, Currency: c}
		value, display := bal.AvailableBalance, bal.AvailableBalance
		if c != reporting {
			if why, out := excluded[c]; out {
				tr.Exclusions = append(tr.Exclusions, domain.TranslationExclusion{BankAccountID: acct.BankAccountID, AccountName: acct.AccountName,
					Currency: c, NativeBalance: bal.AvailableBalance, AsOfTimestamp: bal.AsOfTimestamp, Reason: why[0], Detail: why[1]})
				continue
			}
			if value, err = tr.TranslateExact(c, reporting, bal.AvailableBalance); err != nil {
				return nil, nil, "0", false, &composeErr{http.StatusInternalServerError, "invalid_amount", err}
			}
			if display, err = value.Rounded(tr.ReportingMinorUnits); err != nil {
				return nil, nil, "0", false, &composeErr{http.StatusInternalServerError, "invalid_amount", err}
			}
			line.Translation = &domain.LineTranslation{TranslationRate: tr.Rates[c], TranslatedBalance: display}
		}
		if exact, err = exact.Add(value); err != nil {
			return nil, nil, "0", false, &composeErr{http.StatusInternalServerError, "invalid_amount", err}
		}
		if shown, err = shown.Add(display); err != nil {
			return nil, nil, "0", false, &composeErr{http.StatusInternalServerError, "invalid_amount", err}
		}
		breakdown = append(breakdown, line)
	}
	bankSum := exact
	if len(tr.Rates) > 0 {
		if bankSum, err = exact.Rounded(tr.ReportingMinorUnits); err != nil {
			return nil, nil, "0", false, &composeErr{http.StatusInternalServerError, "invalid_amount", err}
		}
		if tr.RoundingResidual, err = bankSum.Sub(shown); err != nil {
			return nil, nil, "0", false, &composeErr{http.StatusInternalServerError, "invalid_amount", err}
		}
	}
	stale := domain.CashPositionStale(missing, breakdown, time.Now())
	if stale {
		h.log.Warn("cash position: bank balance component is stale or partial", zap.String("legal_entity_id", legalEntityID))
	}
	if tr.Partial() {
		h.log.Warn("cash position: balances excluded because they could not be translated — position is partial",
			zap.String("legal_entity_id", legalEntityID), zap.Int("excluded", len(tr.Exclusions)))
	}
	return tr, breakdown, bankSum, stale, nil
}

// translatedFlows reads a pending-flow figure in every counted currency and translates their exact sum once. A
// currency excluded for want of a rate is excluded here too: the position is partial either way.
func (h *Handler) translatedFlows(ctx context.Context, tr *domain.CashTranslation, tenantID, legalEntityID, reporting string) (ap, payroll, tax domain.Decimal, err error) {
	apBy, payBy, taxBy := map[string]domain.Decimal{}, map[string]domain.Decimal{}, map[string]domain.Decimal{}
	for _, c := range tr.Currencies(reporting) {
		a, err := h.clients.GetPendingAPCommitments(ctx, tenantID, legalEntityID, c)
		if err != nil {
			return "", "", "", &composeErr{http.StatusServiceUnavailable, "upstream_dependency_unavailable",
				fmt.Errorf("accounts-payable-svc is unreachable; cash position cannot be calculated reliably: %w", err)}
		}
		p, t, err := h.clients.GetOutstandingObligations(ctx, tenantID, legalEntityID, c)
		if err != nil {
			return "", "", "", &composeErr{http.StatusServiceUnavailable, "upstream_dependency_unavailable",
				fmt.Errorf("obligations-svc is unreachable; cash position cannot be calculated reliably: %w", err)}
		}
		apBy[c], payBy[c], taxBy[c] = a, p, t
	}
	for _, f := range []struct {
		by  map[string]domain.Decimal
		out *domain.Decimal
	}{{apBy, &ap}, {payBy, &payroll}, {taxBy, &tax}} {
		if *f.out, err = tr.TranslateSum(f.by, reporting); err != nil {
			return "", "", "", &composeErr{http.StatusInternalServerError, "invalid_amount", err}
		}
	}
	return ap, payroll, tax, nil
}
