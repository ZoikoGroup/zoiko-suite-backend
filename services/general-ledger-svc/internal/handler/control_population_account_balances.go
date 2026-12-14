package handler

import (
	"net/http"
	"time"

	"zoiko.io/general-ledger-svc/internal/domain"
)

// populationAccountBalances (BR-02b) is each requested account's balance at a
// cut-off date, per currency. See the account-balances section of
// docs/architecture/control-population-contract.md.
const populationAccountBalances = "account-balances"

// accountBalancesParams is the complete parameter set. A balance is cumulative
// to as_of by definition, so there is no date_from, period_id or
// fiscal_period: anything else is a 400, never a silently different figure.
var accountBalancesParams = map[string]bool{
	"legal_entity_id": true,
	"account_codes":   true,
	"normal_balance":  true,
	"as_of":           true,
	"limit":           true,
	"cursor":          true,
}

func (h *Handler) getAccountBalances(w http.ResponseWriter, r *http.Request, principalID, tenantID string) {
	q := r.URL.Query()
	entity, limit, after, ok := parseCommonPopulationParams(w, q, accountBalancesParams)
	if !ok {
		return
	}
	codes, msg := parseAccountCodes(q.Get("account_codes"), q.Has("account_codes"))
	if msg != "" {
		writeError(w, http.StatusBadRequest, "invalid_field", msg)
		return
	}
	normalBalance := q.Get("normal_balance")
	if normalBalance != "DEBIT" && normalBalance != "CREDIT" {
		writeError(w, http.StatusBadRequest, "invalid_field", "normal_balance is required and must be DEBIT or CREDIT")
		return
	}
	asOf := q.Get("as_of")
	if d, err := time.Parse("2006-01-02", asOf); err != nil || d.Format("2006-01-02") != asOf {
		writeError(w, http.StatusBadRequest, "invalid_field", "as_of is required and must be a YYYY-MM-DD date")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, entity, actionControlPopulationRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	page, err := h.store.QueryAccountBalancesPopulation(r.Context(), tenantID, domain.AccountBalancesQuery{
		LegalEntityID: entity,
		AccountCodes:  codes,
		NormalBalance: normalBalance,
		AsOf:          asOf,
		Limit:         limit,
		AfterRecordID: after,
	})
	h.writeControlPopulationPage(w, page, err)
}
