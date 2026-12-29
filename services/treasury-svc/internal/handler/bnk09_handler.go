// BNK-09 Treasury Transfer's real maker-checker flow, replacing the old
// InitiateTransfer wholesale — see internal/store/bnk09_store.go and
// internal/domain/bnk09.go for the schema/state machine this drives.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// validateCurrencyPrecision refuses amount if it uses more decimal places
// than currencyCode's real ISO 4217 minor-unit count allows (e.g. any
// fractional JPY amount, a 3rd decimal place on USD/GBP). It is a separate
// check from domain.ValidatePositiveMoney/ValidateMoney, which only guard
// this service's own NUMERIC(20,4) column capacity — a ceiling applied
// identically to every currency, not the actual per-currency rule.
//
// Fails closed: h.currency == nil (CURRENCY_REGISTRY_URL not configured) or
// currency-registry-svc unreachable/erroring both refuse the transfer rather
// than silently skip the check — an amount whose real precision could not be
// confirmed must not be accepted as correct.
// currencyPrecisionHolds is validateCurrencyPrecision for a transfer that
// already exists (TR-07): its amount is not a request field, so an excess is
// a precondition failure (412), not a bad request.
func (h *Handler) currencyPrecisionHolds(w http.ResponseWriter, r *http.Request, t *domain.TreasuryTransfer) bool {
	amount, err := t.Amount.Rat()
	if err != nil {
		writeError(w, http.StatusPreconditionFailed, "amount_exceeds_currency_precision", "the transfer amount is not a valid decimal")
		return false
	}
	if h.currency == nil {
		h.log.Error("currencyPrecisionHolds: no currency client configured (CURRENCY_REGISTRY_URL) — failing closed")
		writeError(w, http.StatusServiceUnavailable, "currency_registry_unavailable", "cannot verify currency decimal precision")
		return false
	}
	minorUnit, err := h.currency.MinorUnits(r.Context(), t.CurrencyCode, time.Now())
	if err != nil {
		h.log.Error("currencyPrecisionHolds: currency-registry-svc unavailable — failing closed", zap.String("currency_code", t.CurrencyCode), zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "currency_registry_unavailable", "cannot verify currency decimal precision")
		return false
	}
	if err := domain.ValidateCurrencyPrecision(amount, minorUnit); err != nil {
		writeError(w, http.StatusPreconditionFailed, "amount_exceeds_currency_precision",
			fmt.Sprintf("%s has %d decimal places; the transfer amount %s has more: cancel it and create a new one", t.CurrencyCode, minorUnit, t.Amount.MoneyText()))
		return false
	}
	return true
}

func (h *Handler) validateCurrencyPrecision(w http.ResponseWriter, r *http.Request, amount *big.Rat, currencyCode string) bool {
	if h.currency == nil {
		h.log.Error("validateCurrencyPrecision: no currency client configured (CURRENCY_REGISTRY_URL) — failing closed")
		writeError(w, http.StatusServiceUnavailable, "currency_registry_unavailable", "cannot verify currency decimal precision")
		return false
	}
	minorUnit, err := h.currency.MinorUnits(r.Context(), currencyCode, time.Now())
	if err != nil {
		h.log.Error("validateCurrencyPrecision: currency-registry-svc unavailable — failing closed", zap.String("currency_code", currencyCode), zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "currency_registry_unavailable", "cannot verify currency decimal precision")
		return false
	}
	if err := domain.ValidateCurrencyPrecision(amount, minorUnit); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_amount", err.Error())
		return false
	}
	return true
}

func (h *Handler) writeTransferErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrTransferNotFound):
		writeError(w, http.StatusNotFound, "transfer_not_found", err.Error())
	case errors.Is(err, domain.ErrInvalidTransferTransition):
		writeError(w, http.StatusConflict, "invalid_transition", err.Error())
	case errors.Is(err, domain.ErrTransferSelfApproval):
		writeError(w, http.StatusForbidden, "self_approval_forbidden", err.Error())
	case errors.Is(err, domain.ErrTransferSelfAuthorization):
		writeError(w, http.StatusForbidden, "self_authorization_forbidden", err.Error())
	case errors.Is(err, domain.ErrTransferAuthorizerIsApprover):
		writeError(w, http.StatusForbidden, "authorizer_is_approver", err.Error())
	case errors.Is(err, domain.ErrTransferAuthorizationNotIndependent):
		writeError(w, http.StatusConflict, "authorization_not_independent", err.Error())
	case errors.Is(err, domain.ErrCrossEntityTransferRequiresAuthorization):
		writeError(w, http.StatusConflict, "authorization_required", err.Error())
	case errors.Is(err, domain.ErrTransferHashMismatch):
		writeError(w, http.StatusConflict, "protected_fields_changed", err.Error())
	case errors.Is(err, domain.ErrAccountingPeriodNotOpen):
		writeError(w, http.StatusConflict, "accounting_period_not_open", err.Error())
	case errors.Is(err, domain.ErrAccountingPeriodUnavailable):
		writeError(w, http.StatusServiceUnavailable, "accounting_period_unavailable", err.Error())
	case errors.Is(err, domain.ErrPaymentAdapterUnavailable), errors.Is(err, domain.ErrGLServiceUnavailable), errors.Is(err, domain.ErrIntercompanyServiceUnavailable):
		writeError(w, http.StatusServiceUnavailable, "dependency_unavailable", err.Error())
	case errors.Is(err, domain.ErrPaymentRejected):
		writeError(w, http.StatusUnprocessableEntity, "payment_rejected", err.Error())
	case errors.Is(err, domain.ErrPaymentRefused):
		writeError(w, http.StatusUnprocessableEntity, "payment_refused", err.Error())
	case errors.Is(err, domain.ErrOnlyMakerMayModifyTransfer):
		writeError(w, http.StatusForbidden, "only_maker_may_modify", err.Error())
	case errors.Is(err, domain.ErrInvalidResolution):
		writeError(w, http.StatusBadRequest, "invalid_resolution", err.Error())
	case errors.Is(err, domain.ErrLiquidityUncertain):
		writeError(w, http.StatusPreconditionFailed, "liquidity_uncertain", err.Error())
	case errors.Is(err, domain.ErrCashSourceStale):
		writeError(w, http.StatusPreconditionFailed, "cash_source_stale", err.Error())
	case errors.Is(err, domain.ErrRestrictionsUnknown):
		writeError(w, http.StatusPreconditionFailed, "restrictions_unknown", err.Error())
	case errors.Is(err, domain.ErrTransferAwaitingSettlement):
		writeError(w, http.StatusConflict, "transfer_awaiting_settlement", err.Error())
	case errors.Is(err, domain.ErrPriorPaymentUnresolved):
		writeError(w, http.StatusConflict, "prior_payment_unresolved", err.Error())
	case errors.Is(err, domain.ErrPaymentGenerationSuperseded):
		writeError(w, http.StatusConflict, "payment_generation_superseded", err.Error())
	case errors.Is(err, domain.ErrInsufficientLiquidity):
		writeError(w, http.StatusPreconditionFailed, "insufficient_liquidity", err.Error())
	case errors.Is(err, domain.ErrMinimumBalanceBreach):
		writeError(w, http.StatusPreconditionFailed, "minimum_balance_breach", err.Error())
	case errors.Is(err, domain.ErrValueDatePassed):
		writeError(w, http.StatusConflict, "value_date_passed", err.Error())
	case errors.Is(err, domain.ErrChargeBearerRequired):
		writeError(w, http.StatusConflict, "charge_bearer_required", err.Error())
	case errors.Is(err, domain.ErrFeePolicyMissing):
		writeError(w, http.StatusConflict, "fee_policy_missing", err.Error())
	case errors.Is(err, domain.ErrFeePolicyAmbiguous):
		writeError(w, http.StatusConflict, "fee_policy_ambiguous", err.Error())
	case errors.Is(err, domain.ErrFeePolicyNotActive):
		writeError(w, http.StatusConflict, "fee_policy_not_active", err.Error())
	case errors.Is(err, domain.ErrFeeBeneficiaryCredit):
		writeError(w, http.StatusUnprocessableEntity, "fee_exceeds_principal", err.Error())
	case errors.Is(err, domain.ErrExecutorNotIndependent):
		writeError(w, http.StatusForbidden, "executor_not_independent", err.Error())
	case errors.Is(err, domain.ErrTransferTypeNotEnabled):
		writeError(w, http.StatusConflict, "transfer_type_not_enabled", err.Error())
	case errors.Is(err, domain.ErrTypeEnablementNotActive):
		writeError(w, http.StatusConflict, "transfer_type_revoked", err.Error())
	case errors.Is(err, domain.ErrTransferTypeAccountMismatch):
		writeError(w, http.StatusUnprocessableEntity, "transfer_type_account_mismatch", err.Error())
	case errors.Is(err, domain.ErrTransferTypeDisabled):
		writeError(w, http.StatusUnprocessableEntity, "transfer_type_disabled", err.Error())
	case errors.Is(err, domain.ErrTransferTypeInvalid):
		writeError(w, http.StatusBadRequest, "invalid_transfer_type", err.Error())
	case errors.Is(err, domain.ErrValueDateNotReached):
		writeError(w, http.StatusConflict, "value_date_not_reached", err.Error())
	case errors.Is(err, domain.ErrTransferTypeRequired):
		writeError(w, http.StatusConflict, "transfer_type_required", err.Error())
	case errors.Is(err, domain.ErrDispatchCutoffUnverified):
		writeError(w, http.StatusConflict, "cutoff_unverified", err.Error())
	// TR-15b4b (B54): the certified bank and rail calendar's answer. A refused date is never moved to another one.
	case errors.Is(err, domain.ErrRailDateRefused):
		writeError(w, http.StatusConflict, domain.RailRefusalCode(err), err.Error())
	case errors.Is(err, domain.ErrRailNotDueToday):
		writeError(w, http.StatusConflict, "execution_date_not_today", err.Error())
	case errors.Is(err, domain.ErrValueDateNotGuaranteed):
		writeError(w, http.StatusConflict, "value_date_not_guaranteed", err.Error())
	case errors.Is(err, domain.ErrRailCalendarNotBound):
		writeError(w, http.StatusConflict, "rail_calendar_not_bound", err.Error())
	case errors.Is(err, domain.ErrRailCalendarUnavailable):
		writeError(w, http.StatusServiceUnavailable, "rail_calendar_unavailable", err.Error())
	case errors.Is(err, domain.ErrBankValueDateRequired):
		writeError(w, http.StatusConflict, "bank_value_date_required", err.Error())
	case errors.Is(err, domain.ErrLegValueDatesDiffer):
		writeError(w, http.StatusConflict, "leg_value_dates_differ", err.Error())
	case errors.Is(err, domain.ErrCrossCurrencyTransfer):
		writeError(w, http.StatusUnprocessableEntity, "cross_currency_not_supported", err.Error())
	// TR-05b2 (B50): a transfer's journal or pair sent as treasury's workload. Nothing is forwarded instead; the
	// transfer stays where it is (its journal held, a close blocker) until someone acts and Execute runs again.
	case errors.Is(err, domain.ErrWorkloadIdentityRefused):
		writeError(w, http.StatusConflict, "workload_identity_refused", err.Error())
	case errors.Is(err, domain.ErrWorkloadIdentityUnavailable):
		writeError(w, http.StatusServiceUnavailable, "workload_identity_unavailable", err.Error())
	case errors.Is(err, domain.ErrTransferLedgerRefused):
		writeError(w, http.StatusUnprocessableEntity, "ledger_refused", err.Error())
	case errors.Is(err, domain.ErrTransferIntercompanyRefused):
		writeError(w, http.StatusUnprocessableEntity, "intercompany_refused", err.Error())
	case errors.Is(err, domain.ErrTransferLineageInvalid):
		writeError(w, http.StatusUnprocessableEntity, "transfer_lineage_invalid", err.Error())
	default:
		h.log.Error("treasury transfer operation failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "transfer_operation_failed", err.Error())
	}
}

// validTransferSubject (TR-15, A26) checks a create or amend request's
// value date and purpose and returns them normalized. A malformed or past
// value date (TR-15b4c: past in every time zone, at now) and a missing or
// over-long purpose are the request's fault: 400, never a transfer without
// them.
func validTransferSubject(w http.ResponseWriter, req domain.InitiateTransferRequest, now time.Time) (valueDate, purpose string, ok bool) {
	valueDate, purpose, err := domain.ValidateTransferSubject(req.ValueDate, req.Purpose, now)
	switch {
	case err == nil:
		return valueDate, purpose, true
	case errors.Is(err, domain.ErrValueDatePassed):
		writeError(w, http.StatusBadRequest, "value_date_passed", err.Error())
	case errors.Is(err, domain.ErrPurposeRequired):
		writeError(w, http.StatusBadRequest, "purpose_required", err.Error())
	default:
		writeError(w, http.StatusBadRequest, "invalid_value_date", err.Error())
	}
	return "", "", false
}

// transferCurrencyMatchesAccounts (TR-15, A26) refuses a transfer whose
// currency is not the currency of both its accounts. BNK-09 lists a
// "requested FX/rate basis" among a transfer's inputs; this service has no
// FX quote or conversion step for a transfer, so a cross-currency movement
// would otherwise reach BNK-06 as a same-currency payment from an account
// that does not hold that currency. Exact comparison: the account's code is
// the one the bank holds it in.
func (h *Handler) transferCurrencyMatchesAccounts(w http.ResponseWriter, currencyCode string, src, tgt *domain.BankAccount) bool {
	if currencyCode != src.CurrencyCode || currencyCode != tgt.CurrencyCode {
		h.writeTransferErr(w, fmt.Errorf("%w (transfer %q, source account %q, target account %q)",
			domain.ErrCrossCurrencyTransfer, currencyCode, src.CurrencyCode, tgt.CurrencyCode))
		return false
	}
	return true
}

// transferAccounts loads a transfer's source and target bank accounts.
// Every BNK-09 command authorizes against the legal entities that own
// them, and a store failure is a 503, never a silent "not found".
func (h *Handler) transferAccounts(w http.ResponseWriter, r *http.Request, sourceID, targetID string) (src, tgt *domain.BankAccount, ok bool) {
	src, err := h.store.GetBankAccount(r.Context(), sourceID)
	if err != nil {
		h.log.Error("treasury transfer: source account read failed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_error", "cannot load the source bank account")
		return nil, nil, false
	}
	if src == nil {
		writeError(w, http.StatusNotFound, "source_account_not_found", "")
		return nil, nil, false
	}
	tgt, err = h.store.GetBankAccount(r.Context(), targetID)
	if err != nil {
		h.log.Error("treasury transfer: target account read failed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_error", "cannot load the target bank account")
		return nil, nil, false
	}
	if tgt == nil {
		writeError(w, http.StatusNotFound, "target_account_not_found", "")
		return nil, nil, false
	}
	return src, tgt, true
}

// authorizeTransferEntities checks action against the source account's
// legal entity and, when the movement crosses legal entities, the target's
// as well — the same pair CreateTreasuryTransfer has always checked. The
// accounts' own legal entities decide this, not the stored flag.
func (h *Handler) authorizeTransferEntities(w http.ResponseWriter, r *http.Request, principalID string, src, tgt *domain.BankAccount, action string) bool {
	if err := h.authz.CheckAllowed(r.Context(), principalID, src.LegalEntityID, action); err != nil {
		h.writeAuthzErr(w, err)
		return false
	}
	if tgt.LegalEntityID != src.LegalEntityID {
		if err := h.authz.CheckAllowed(r.Context(), principalID, tgt.LegalEntityID, action); err != nil {
			h.writeAuthzErr(w, err)
			return false
		}
	}
	return true
}

// loadAuthorizedTransfer is the common opening of every BNK-09 command and
// query on an existing transfer: the transfer, its two accounts, and the
// caller's permission for action in the legal entities they belong to.
func (h *Handler) loadAuthorizedTransfer(w http.ResponseWriter, r *http.Request, principalID, action string) (*domain.TreasuryTransfer, *domain.BankAccount, *domain.BankAccount, bool) {
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	transfer, err := h.store.GetTreasuryTransfer(r.Context(), tenantID, chi.URLParam(r, "transferID"))
	if err != nil {
		h.writeTransferErr(w, err)
		return nil, nil, nil, false
	}
	src, tgt, ok := h.transferAccounts(w, r, transfer.SourceBankAccountID, transfer.TargetBankAccountID)
	if !ok {
		return nil, nil, nil, false
	}
	if !h.authorizeTransferEntities(w, r, principalID, src, tgt, action) {
		return nil, nil, nil, false
	}
	return transfer, src, tgt, true
}

// accountUsableForTransfer is BNK-01's "unverified or suspended account
// blocks protected outbound use" and BNK-09's "inactive account blocks
// completion": the account must be ACTIVE and its ownership verified.
// Checked when a transfer is created or amended, and again immediately
// before the payment attempt is sent, since either fact can change after
// approval. Fails closed on a store error.
func (h *Handler) accountUsableForTransfer(w http.ResponseWriter, r *http.Request, acct *domain.BankAccount, role string) bool {
	if acct.AccountStatus != domain.BankAccountActive {
		writeError(w, http.StatusPreconditionFailed, role+"_account_not_active",
			role+" bank account is "+acct.AccountStatus+", not ACTIVE")
		return false
	}
	verified, err := h.store.IsOwnershipVerified(r.Context(), acct.TenantID, acct.BankAccountID)
	if err != nil {
		h.log.Error("failed to check "+role+" account ownership verification — failing closed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "ownership_check_failed", "cannot verify "+role+" account ownership before transfer")
		return false
	}
	if !verified {
		writeError(w, http.StatusPreconditionFailed, role+"_account_unverified", role+" bank account ownership has not been verified")
		return false
	}
	return true
}

// CreateTreasuryTransfer handles POST /v1/treasury/transfers — BNK-09's
// maker entry point. Reuses InitiateTransferRequest's shape (unchanged on
// the wire) and the same dual-legal-entity authorization and
// fail-closed liquidity-threshold checks the old InitiateTransfer had,
// but writes a PENDING_APPROVAL treasury_transfers row instead of moving
// money directly — the real movement now happens in ExecuteTreasuryTransfer,
// only after a checker has approved.
func (h *Handler) CreateTreasuryTransfer(w http.ResponseWriter, r *http.Request) {
	var req domain.InitiateTransferRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	// Exact decimal, column-scale validation: an amount NUMERIC(20,4)
	// would round is refused here, not silently changed before it reaches
	// the hash, the threshold check, BNK-06, or the ledger.
	amountRat, err := domain.ValidatePositiveMoney(req.Amount)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_amount", err.Error())
		return
	}
	// Currency-specific precision, separate from the column-scale check
	// above: a value that fits NUMERIC(20,4) can still have more decimal
	// places than req.CurrencyCode actually allows (e.g. a fractional JPY
	// amount, or a 3rd decimal place on USD/GBP).
	if !h.validateCurrencyPrecision(w, r, amountRat, req.CurrencyCode) {
		return
	}
	correlationID := r.Header.Get("X-Correlation-ID")
	if req.CorrelationID != "" {
		correlationID = req.CorrelationID
	}
	if correlationID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "correlation_id")
		return
	}
	valueDate, purpose, ok := validTransferSubject(w, req, h.now())
	if !ok {
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	srcAcct, tgtAcct, ok := h.transferAccounts(w, r, req.SourceBankAccountID, req.TargetBankAccountID)
	if !ok {
		return
	}
	if !h.authorizeTransferEntities(w, r, principalID, srcAcct, tgtAcct, actionInitiateTransfer) {
		return
	}
	isCrossEntity := tgtAcct.LegalEntityID != srcAcct.LegalEntityID
	transferType, ok := requestedTransferType(w, req.TransferType, isCrossEntity)
	if !ok {
		return
	}
	chargeBearer, ok := requestedChargeBearer(w, req.ChargeBearer)
	if !ok {
		return
	}

	// BNK-01's own negative path ("unverified account used for payment")
	// — a treasury transfer is exactly the protected outbound use
	// IsOwnershipVerified exists to gate. Fail closed on either check.
	if !h.accountUsableForTransfer(w, r, srcAcct, "source") || !h.accountUsableForTransfer(w, r, tgtAcct, "target") {
		return
	}
	if !h.transferCurrencyMatchesAccounts(w, req.CurrencyCode, srcAcct, tgtAcct) {
		return
	}

	// TR-02: liquidity — the latest balance on file against this transfer,
	// the account's other transfers in flight and the entity's minimum — is
	// decided by the store, in the transaction that creates the transfer
	// (see store.checkTransferLiquidity). A draft is not checked until it
	// is submitted.
	transfer, created, err := h.store.CreateTreasuryTransfer(r.Context(), domain.CreateTreasuryTransferParams{
		TenantID: srcAcct.TenantID, SourceBankAccountID: req.SourceBankAccountID, TargetBankAccountID: req.TargetBankAccountID,
		Amount: req.Amount, CurrencyCode: req.CurrencyCode, IsCrossEntity: isCrossEntity,
		CorrelationID: correlationID, MakerPrincipalID: principalID, SaveAsDraft: req.SaveAsDraft,
		ValueDate: valueDate, Purpose: purpose, TransferType: transferType, ChargeBearer: chargeBearer,
	})
	if err != nil {
		h.writeTransferErr(w, err)
		return
	}
	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	writeJSON(w, status, transfer)
}

// GetTreasuryTransfer and the other BNK-09 reads below need a principal
// with the treasury view permission in the transfer's legal entities —
// the same TREASURY_POSITIONS_VIEW every other treasury read checks.
// Before, they needed only a tenant header.
func (h *Handler) GetTreasuryTransfer(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	transfer, _, _, ok := h.loadAuthorizedTransfer(w, r, principalID, actionViewPositions)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, transfer)
}

// GetTreasuryTransferFingerprint handles
// GET /v1/treasury/transfers/{transferID}/fingerprint — Wave 11b's
// service-to-service read payment-initiation-adapter-svc calls to
// independently re-derive and compare domain.TransferFingerprint,
// instead of trusting the fingerprint SubmitTreasuryPayment sent it.
// Unlike GetTreasuryTransfer it has no principal-level permission check:
// it is a service-to-service read, tenant isolation is enforced by RLS via
// the request's tenant context, and it returns only an opaque hash and
// status of a transfer whose ID the caller already holds.
func (h *Handler) GetTreasuryTransferFingerprint(w http.ResponseWriter, r *http.Request) {
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	// TR-06: payment-initiation-adapter-svc asks by the attempt's
	// authorization id, the payment key ("<transfer_id>" or
	// "<transfer_id>:<generation>"). A generation the transfer has moved
	// past is refused: its approval no longer stands.
	transferID, generation, ok := domain.ParseTransferPaymentKey(chi.URLParam(r, "transferID"))
	if !ok {
		h.writeTransferErr(w, domain.ErrTransferNotFound)
		return
	}
	transfer, err := h.store.GetTreasuryTransfer(r.Context(), tenantID, transferID)
	if err != nil {
		h.writeTransferErr(w, err)
		return
	}
	if generation != max(1, transfer.PaymentGeneration) {
		h.writeTransferErr(w, domain.ErrPaymentGenerationSuperseded)
		return
	}
	// The protected subject goes with the fingerprint (tracker PY-01): payment-initiation-adapter-svc
	// binds the attempt to exactly these fields. They are the ones the fingerprint is computed from,
	// read in the same request, so they are the approved ones whenever the fingerprint matches.
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"transfer_id":            transfer.TransferID,
		"status":                 transfer.Status,
		"fingerprint":            domain.TransferFingerprint(transfer),
		"source_bank_account_id": transfer.SourceBankAccountID,
		"target_bank_account_id": transfer.TargetBankAccountID,
		"amount":                 transfer.Amount.MoneyText(),
		"currency_code":          transfer.CurrencyCode,
		// TR-15: the value date (YYYY-MM-DD; empty for a transfer created
		// before TR-15) is the date BNK-06 must execute on, and the purpose
		// is part of what was approved.
		"value_date": transfer.ValueDate,
		"purpose":    transfer.Purpose,
		// XC-16: BNK-06 accepts a payment only from the status this
		// transfer is sent from: AUTHORIZED when cross-entity (its second
		// control), APPROVED otherwise. Always present, never omitted.
		"is_cross_entity": transfer.IsCrossEntity,
	})
}

// ApproveTreasuryTransfer handles POST /v1/treasury/transfers/{id}/approve
// — the checker step. Self-approval and protected-field-hash mismatch are
// both real, store-enforced rejections (domain.ErrTransferSelfApproval,
// domain.ErrTransferHashMismatch), not just an app-layer suggestion.
func (h *Handler) ApproveTreasuryTransfer(w http.ResponseWriter, r *http.Request) {
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	transferID := chi.URLParam(r, "transferID")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	transfer, src, _, ok := h.loadAuthorizedTransfer(w, r, principalID, actionApproveTransfer)
	if !ok {
		return
	}
	// ZS-FIN-CTO-003 Q4 (TR-15b4b): a pending transfer is approved only for a value date the paying bank's certified rail
	// can execute on and guarantees; the profile that answered is bound into the approval. The store's own refusals that
	// need no outbound call come first (any other status is refused there as an invalid transition). TR-15b4c: a date
	// past in every time zone is refused without asking; past in the rail's own is the calendar's refusal.
	now := h.now()
	var rail domain.RailCalendarEvidence
	if transfer.Status == domain.TransferPendingApproval {
		if transfer.MakerPrincipalID == principalID {
			h.writeTransferErr(w, domain.ErrTransferSelfApproval)
			return
		}
		if domain.ValueDatePassedEverywhere(transfer.ValueDate, now) {
			h.writeTransferErr(w, domain.ErrValueDatePassed)
			return
		}
		ev, err := checkRailCalendar(r.Context(), h.rails, transfer, src, r.Header.Get("X-Correlation-ID"), false, now)
		if err != nil {
			h.writeTransferErr(w, err)
			return
		}
		rail = ev
	}
	updated, err := h.store.ApproveTreasuryTransfer(r.Context(), domain.ApproveTreasuryTransferParams{
		TenantID: tenantID, TransferID: transferID, CheckerPrincipalID: principalID, Rail: rail, At: now,
	})
	if err != nil {
		h.writeTransferErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// AuthorizeTreasuryTransfer handles POST /v1/treasury/transfers/{id}/authorize
// — the doc's own additional dual-control step, required only for
// cross-entity transfers (see domain.CanAuthorizeTransfer). Self-check
// and CAS enforcement mirror ApproveTreasuryTransfer exactly.
func (h *Handler) AuthorizeTreasuryTransfer(w http.ResponseWriter, r *http.Request) {
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	transferID := chi.URLParam(r, "transferID")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, _, _, ok := h.loadAuthorizedTransfer(w, r, principalID, actionAuthorizeTransfer); !ok {
		return
	}
	updated, err := h.store.AuthorizeTreasuryTransfer(r.Context(), domain.AuthorizeTreasuryTransferParams{
		TenantID: tenantID, TransferID: transferID, AuthorizerPrincipalID: principalID,
	})
	if err != nil {
		h.writeTransferErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// RejectTreasuryTransfer is the checker's other answer to a pending
// transfer, so it needs the same permission as approving it. Before, it
// had no permission check at all.
func (h *Handler) RejectTreasuryTransfer(w http.ResponseWriter, r *http.Request) {
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	transferID := chi.URLParam(r, "transferID")
	var req struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, _, _, ok := h.loadAuthorizedTransfer(w, r, principalID, actionApproveTransfer); !ok {
		return
	}
	updated, err := h.store.RejectTreasuryTransfer(r.Context(), domain.RejectTreasuryTransferParams{
		TenantID: tenantID, TransferID: transferID, CheckerPrincipalID: principalID, Reason: req.Reason,
	})
	if err != nil {
		h.writeTransferErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// ListTransfers handles GET /v1/treasury/transfers — the doc's own
// ListTransfers query, scoped to one legal entity (the transfers whose
// source account it owns) the caller may view; status is an optional
// filter. legal_entity_id is required: permission is granted per legal
// entity, so a tenant-wide list has nothing to be authorized against.
func (h *Handler) ListTransfers(w http.ResponseWriter, r *http.Request) {
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	q := r.URL.Query()
	if q.Get("legal_entity_id") == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, q.Get("legal_entity_id"), actionViewPositions); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	limit := 0
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	offset := 0
	if v := q.Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			offset = n
		}
	}
	transfers, err := h.store.ListTransfers(r.Context(), domain.ListTransfersParams{
		TenantID: tenantID, LegalEntityID: q.Get("legal_entity_id"), Status: q.Get("status"),
		Limit: limit, Offset: offset,
	})
	if err != nil {
		h.log.Error("ListTransfers: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "cannot list transfers")
		return
	}
	writeJSON(w, http.StatusOK, transfers)
}

// GetTransferApproval handles GET /v1/treasury/transfers/{id}/approval —
// the doc's own GetTransferApproval query. No separate approval entity
// exists in this schema (maker/checker/status ARE the approval record on
// TreasuryTransfer itself), so this is an honest projection of the
// existing fields rather than a fabricated sub-entity.
func (h *Handler) GetTransferApproval(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	transfer, _, _, ok := h.loadAuthorizedTransfer(w, r, principalID, actionViewPositions)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"transfer_id":             transfer.TransferID,
		"status":                  transfer.Status,
		"maker_principal_id":      transfer.MakerPrincipalID,
		"checker_principal_id":    transfer.CheckerPrincipalID,
		"approved":                transfer.CheckerPrincipalID != "",
		"authorizer_principal_id": transfer.AuthorizerPrincipalID,
		"authorized":              transfer.AuthorizerPrincipalID != "",
		"is_cross_entity":         transfer.IsCrossEntity,
		"reject_reason":           transfer.RejectReason,
		// TR-15b4b: the certified rail calendar profile the approval relied on (absent before 000039).
		"rail_calendar": railEvidenceOrNil(transfer.ApprovalRail()),
	})
}

// GetTransferExecution handles GET /v1/treasury/transfers/{id}/execution
// — the doc's own GetTransferExecution query, projecting the same
// execution-lineage fields ExecuteTreasuryTransfer's saga already writes.
func (h *Handler) GetTransferExecution(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	transfer, _, _, ok := h.loadAuthorizedTransfer(w, r, principalID, actionViewPositions)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"transfer_id":           transfer.TransferID,
		"status":                transfer.Status,
		"payment_attempt_id":    transfer.PaymentAttemptID,
		"source_journal_id":     transfer.SourceJournalID,
		"intercompany_entry_id": transfer.IntercompanyEntryID,
		"return_reason":         transfer.ReturnReason,
		"resolution_note":       transfer.ResolutionNote,
		"settled_at":            transfer.SettledAt,
		"accounting_basis":      transfer.AccountingBasis,
		"awaiting_settlement":   domain.AwaitingSettlement(transfer),
		// TR-15b4b: the certified rail calendar profile in force when the payment was released.
		"rail_calendar": railEvidenceOrNil(transfer.DispatchRail()),
	})
}

// GetTransferAvailableActions handles
// GET /v1/treasury/transfers/{id}/available-actions — the doc's own
// GetAvailableActions query, mirroring BNK-01's own implementation
// pattern: a direct, mechanical read of which of this aggregate's own
// existing transition guards currently pass, not new business logic.
func (h *Handler) GetTransferAvailableActions(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	transfer, _, _, ok := h.loadAuthorizedTransfer(w, r, principalID, actionViewPositions)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{
		"can_amend":               domain.CanAmendTransfer(transfer.Status),
		"can_submit_for_approval": domain.CanSubmitTransferForApproval(transfer.Status),
		"can_approve":             domain.CanApproveTransfer(transfer.Status),
		"can_authorize":           domain.CanAuthorizeTransfer(transfer.Status, transfer.IsCrossEntity),
		"can_reject":              domain.CanRejectTransfer(transfer.Status),
		"can_execute":             domain.CanExecuteTransfer(transfer.Status) && !domain.AuthorizationNotIndependent(transfer),
		"can_cancel":              domain.CanCancelBeforeSubmission(transfer.Status),
		"can_mark_returned":       domain.CanMarkTransferReturned(transfer.Status),
		"can_resolve":             domain.CanResolveTransfer(transfer.Status),
		// T8: sent to the bank, not yet settled. Execute changes nothing
		// until BNK-07 reports the settlement.
		"awaiting_settlement": domain.AwaitingSettlement(transfer),
	})
}

// ExecuteTreasuryTransfer handles POST /v1/treasury/transfers/{id}/execute
// — the resumable saga driver. It is safe to call repeatedly (a retry
// after a timeout, a crash mid-saga, or an explicit resume): each branch
// below only performs the one step the transfer's CURRENT status still
// needs, and every external call it makes is itself idempotent
// (payment-initiation-adapter-svc on transferID, general-ledger-svc on
// source_event_id=transferID, intercompany-accounting-svc on
// source_journal_id), so re-entering a step that already partially
// succeeded never double-executes its real-world consequence.
func (h *Handler) ExecuteTreasuryTransfer(w http.ResponseWriter, r *http.Request) {
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	transferID := chi.URLParam(r, "transferID")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	correlationID := r.Header.Get("X-Correlation-ID")
	now := h.now() // TR-15b4c: one instant for the zone bounds, the calendar and the execution date

	transfer, srcAcct, tgtAcct, ok := h.loadAuthorizedTransfer(w, r, principalID, actionExecuteTransfer)
	if !ok {
		return
	}
	if transfer.Status == domain.TransferCompleted {
		writeJSON(w, http.StatusOK, transfer)
		return
	}
	if !domain.CanExecuteTransfer(transfer.Status) {
		h.writeTransferErr(w, domain.ErrInvalidTransferTransition)
		return
	}
	var err error

	// The accounts' legal entities, not the stored flag, decide whether
	// this movement crosses entities. A transfer whose flag disagrees with
	// them would run the wrong saga — a cross-entity movement completed as
	// same-entity skips the ledger and intercompany steps entirely — so it
	// is refused, not executed.
	if (srcAcct.LegalEntityID != tgtAcct.LegalEntityID) != transfer.IsCrossEntity {
		h.log.Error("treasury transfer cross-entity classification disagrees with its accounts",
			zap.String("transfer_id", transfer.TransferID), zap.Bool("is_cross_entity", transfer.IsCrossEntity))
		writeError(w, http.StatusConflict, "cross_entity_classification_mismatch",
			"the transfer's cross-entity classification does not match its accounts' legal entities")
		return
	}

	// A cross-entity transfer sitting APPROVED must go through
	// AuthorizeTreasuryTransfer first — see domain.CanAuthorizeTransfer's
	// own doc comment. Same-entity transfers are unaffected: they were
	// never gated by this and still submit straight from APPROVED.
	if transfer.Status == domain.TransferApproved && transfer.IsCrossEntity {
		h.writeTransferErr(w, domain.ErrCrossEntityTransferRequiresAuthorization)
		return
	}
	// T14: an authorization by the transfer's own approver (possible before
	// migration 000028) is not independent, so the payment does not leave.
	if domain.AuthorizationNotIndependent(transfer) {
		h.writeTransferErr(w, domain.ErrTransferAuthorizationNotIndependent)
		return
	}

	if transfer.Status == domain.TransferApproved || transfer.Status == domain.TransferAuthorized {
		// TR-15 (A26): the subject approval bound must still be the one
		// being sent (§2 invariant 21). Amend is DRAFT-only, so a change
		// after approval can only be a write that bypassed the service.
		if err := h.store.VerifyTransferSubject(transfer); err != nil {
			h.writeTransferErr(w, err)
			return
		}
		// A value date that has passed is not moved forward silently: the
		// approval was for that date. The maker cancels the transfer and
		// raises a new one. TR-15b4c: passed in every time zone here, without
		// asking; passed in the rail's own zone is the calendar's refusal.
		if domain.ValueDatePassedEverywhere(transfer.ValueDate, now) {
			h.writeTransferErr(w, domain.ErrValueDatePassed)
			return
		}
		// ZS-FIN-CTO-003 P0 containment: not before the value date, not untyped, not without a certified calendar.
		// Checked before anything else is asked, so a refused transfer makes no outbound call.
		// ZS-FIN-CTO-003 Q3: released by someone other than its maker, approver and authorizer.
		if !domain.ExecutorIndependent(transfer, principalID) {
			h.writeTransferErr(w, domain.ErrExecutorNotIndependent)
			return
		}
		rail, err := h.checkDispatch(r.Context(), transfer, srcAcct, correlationID, now)
		if err != nil {
			h.writeTransferErr(w, err)
			return
		}
		if !h.transferCurrencyMatchesAccounts(w, transfer.CurrencyCode, srcAcct, tgtAcct) {
			return
		}
		// An account suspended, closed or left unverified after approval
		// blocks the payment from leaving. After submission it does not:
		// the money has moved, and the ledger steps must still record it.
		if !h.accountUsableForTransfer(w, r, srcAcct, "source") || !h.accountUsableForTransfer(w, r, tgtAcct, "target") {
			return
		}
		// TR-02: liquidity is decided again before the payment leaves. The
		// balance on file and the account's other transfers may have
		// changed since this one was approved; after submission they no
		// longer matter, the money has moved.
		if err := h.store.CheckTransferLiquidity(r.Context(), tenantID, transfer.TransferID); err != nil {
			h.writeTransferErr(w, err)
			return
		}
		// Wave 11b: computed from the transfer's live APPROVED/AUTHORIZED
		// state (still the status at this point — MarkTransferSubmitted
		// hasn't run yet), so it matches what GetTreasuryTransferFingerprint
		// will independently re-derive when payment-initiation-adapter-svc
		// verifies it.
		fingerprint := domain.TransferFingerprint(transfer)
		// TR-07: the amount must still fit its currency's minor units when
		// the payment leaves. Create and amend check it, but a transfer
		// created before that check (318e8f6e), or a currency whose minor
		// units changed since, would otherwise reach BNK-06, which refuses
		// it. Fails closed like create.
		if !h.currencyPrecisionHolds(w, r, transfer) {
			return
		}
		// TR-06: a resubmission's payment is not sent while BNK-07 has
		// not resolved the previous one (ZS-SVC-E-001 §2 invariant 16).
		// Only BNK-07's report clears it, so reading it here is enough.
		if transfer.PriorPaymentOpen {
			h.writeTransferErr(w, domain.ErrPriorPaymentUnresolved)
			return
		}
		attemptID, err := h.transferClients.SubmitTreasuryPayment(r.Context(), tenantID, principalID, correlationID,
			srcAcct.LegalEntityID, domain.TransferPaymentKey(transfer.TransferID, transfer.PaymentGeneration), transfer.SourceBankAccountID, transfer.TargetBankAccountID, fingerprint, transfer.Amount, transfer.CurrencyCode,
			transferExecutionDate(transfer, now))
		if err != nil {
			h.writeTransferErr(w, err)
			return
		}
		transfer, err = h.store.MarkTransferSubmitted(r.Context(), tenantID, transferID, attemptID, principalID, rail)
		if err != nil {
			h.writeTransferErr(w, err)
			return
		}
	}

	if transfer.Status == domain.TransferSubmitted {
		if !transfer.IsCrossEntity {
			// TR-05: submitted is not settled. The transfer completes only
			// once payment-status-svc (BNK-07) reports the payment settled
			// (events.PaymentStatusConsumer); until then it stays
			// SUBMITTED. If the settlement was already reported, it
			// completes here.
			transfer, err = h.store.CompleteSettledTransfer(r.Context(), tenantID, transferID)
			if err != nil {
				h.writeTransferErr(w, err)
				return
			}
			writeJSON(w, http.StatusOK, transfer)
			return
		}
	}

	transfer, err = h.advanceCrossEntity(r.Context(), tenantID, principalID, correlationID, transfer, srcAcct, tgtAcct)
	if err != nil {
		h.writeTransferErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, transfer)
}

// advanceCrossEntity runs what is left of a submitted cross-entity transfer's accounting: the journal, then the
// intercompany pair, then COMPLETED. Execute and the posting resumer (TR-05b3) share it, so both take exactly the same
// steps; each step it repeats is idempotent downstream (general-ledger-svc on the transfer id, intercompany-accounting-svc
// on the journal) and fenced here by the transfer's status. A transfer in any other status is returned as it is.
func (h *Handler) advanceCrossEntity(ctx context.Context, tenantID, principalID, correlationID string, transfer *domain.TreasuryTransfer, srcAcct, tgtAcct *domain.BankAccount) (*domain.TreasuryTransfer, error) {
	var err error
	transferID := transfer.TransferID
	if transfer.Status == domain.TransferSubmitted && transfer.IsCrossEntity {
		// T8 containment (ZS-FIN-CTO-002): BNK-06's SUBMITTED is instruction
		// evidence, not execution. No journal and no intercompany pairing is
		// recorded until BNK-07 reports the payment settled; until then the
		// transfer is returned as it is, like a same-entity transfer awaiting
		// settlement. A later Execute (or the resumer, once it settles) posts it.
		if domain.AwaitingSettlement(transfer) {
			return transfer, nil
		}
		// Cross-entity: post the journal before pairing intercompany.
		journalID, err := h.postTransferJournal(ctx, tenantID, principalID, correlationID, srcAcct.LegalEntityID, transfer)
		if err != nil {
			return nil, err
		}
		transfer, err = h.store.MarkTransferLedgerPosted(ctx, tenantID, transferID, journalID, principalID)
		if err != nil {
			return nil, err
		}
	}

	if transfer.Status == domain.TransferLedgerPosted {
		// A journal posted at submission, before T8 containment, is not
		// paired until the payment settles either.
		if domain.AwaitingSettlement(transfer) {
			return transfer, nil
		}
		entryID, err := h.transferClients.PairTreasuryTransferIntercompany(ctx, tenantID, principalID, correlationID,
			srcAcct.LegalEntityID, tgtAcct.LegalEntityID, transfer.SourceJournalID, transfer.Amount, transfer.CurrencyCode)
		if err != nil {
			return nil, err
		}
		transfer, err = h.store.MarkTransferIntercompanyPaired(ctx, tenantID, transferID, entryID, principalID)
		if err != nil {
			return nil, err
		}
	}

	if transfer.Status == domain.TransferIntercompanyPaired {
		// TR-05: as above — COMPLETED only with BNK-07's settlement.
		transfer, err = h.store.CompleteSettledTransfer(ctx, tenantID, transferID)
		if err != nil {
			return nil, err
		}
	}
	return transfer, nil
}

// AmendTreasuryTransfer handles POST /v1/treasury/transfers/{id}/amend —
// the maker's own DRAFT-only correction path. Reuses
// InitiateTransferRequest's shape (source/target account, amount,
// currency) since it's the same protected-field set CreateTreasuryTransfer
// itself accepts, and puts the amended accounts through the same checks
// CreateTreasuryTransfer does: permission in their legal entities, ACTIVE,
// ownership verified, and a cross-entity flag re-derived from them. Before,
// an amended account kept the original flag, so a same-entity draft could
// be pointed at another entity's account and then executed as same-entity,
// skipping the authorize step, the ledger posting and intercompany pairing.
func (h *Handler) AmendTreasuryTransfer(w http.ResponseWriter, r *http.Request) {
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	transferID := chi.URLParam(r, "transferID")
	var req domain.InitiateTransferRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	amendAmountRat, err := domain.ValidatePositiveMoney(req.Amount)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_amount", err.Error())
		return
	}
	if !h.validateCurrencyPrecision(w, r, amendAmountRat, req.CurrencyCode) {
		return
	}
	valueDate, purpose, ok := validTransferSubject(w, req, h.now())
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, _, _, ok := h.loadAuthorizedTransfer(w, r, principalID, actionModifyTransfer); !ok {
		return
	}
	srcAcct, tgtAcct, ok := h.transferAccounts(w, r, req.SourceBankAccountID, req.TargetBankAccountID)
	if !ok {
		return
	}
	if !h.authorizeTransferEntities(w, r, principalID, srcAcct, tgtAcct, actionInitiateTransfer) {
		return
	}
	if !h.accountUsableForTransfer(w, r, srcAcct, "source") || !h.accountUsableForTransfer(w, r, tgtAcct, "target") {
		return
	}
	if !h.transferCurrencyMatchesAccounts(w, req.CurrencyCode, srcAcct, tgtAcct) {
		return
	}
	amendType, ok := requestedTransferType(w, req.TransferType, srcAcct.LegalEntityID != tgtAcct.LegalEntityID)
	if !ok {
		return
	}
	amendBearer, ok := requestedChargeBearer(w, req.ChargeBearer)
	if !ok {
		return
	}
	updated, err := h.store.AmendTreasuryTransfer(r.Context(), domain.AmendTreasuryTransferParams{
		TenantID: tenantID, TransferID: transferID, SourceBankAccountID: req.SourceBankAccountID,
		TargetBankAccountID: req.TargetBankAccountID, Amount: req.Amount, CurrencyCode: req.CurrencyCode,
		IsCrossEntity:    srcAcct.LegalEntityID != tgtAcct.LegalEntityID,
		ActorPrincipalID: principalID,
		ValueDate:        valueDate, Purpose: purpose, TransferType: amendType, ChargeBearer: amendBearer,
	})
	if err != nil {
		h.writeTransferErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// SubmitTransferForApproval handles
// POST /v1/treasury/transfers/{id}/submit-for-approval — the maker's own
// DRAFT->PENDING_APPROVAL command. Distinct from ExecuteTreasuryTransfer's
// internal MarkTransferSubmitted (BNK-06 accepting the payment attempt,
// much later in the lifecycle) despite the similar name — the doc itself
// names both SubmitTransfer and the Submitted/Pending state as distinct
// concepts from CreateTreasuryTransfer/ApproveTreasuryTransfer.
func (h *Handler) SubmitTransferForApproval(w http.ResponseWriter, r *http.Request) {
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	transferID := chi.URLParam(r, "transferID")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, _, _, ok := h.loadAuthorizedTransfer(w, r, principalID, actionModifyTransfer); !ok {
		return
	}
	updated, err := h.store.SubmitTransferForApproval(r.Context(), domain.SubmitTransferForApprovalParams{
		TenantID: tenantID, TransferID: transferID, ActorPrincipalID: principalID,
	})
	if err != nil {
		h.writeTransferErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// CancelBeforeSubmission handles POST /v1/treasury/transfers/{id}/cancel —
// the doc's own command name. Only the maker may cancel their own
// transfer, and only before the bank has ever seen it.
func (h *Handler) CancelBeforeSubmission(w http.ResponseWriter, r *http.Request) {
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	transferID := chi.URLParam(r, "transferID")
	var req struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, _, _, ok := h.loadAuthorizedTransfer(w, r, principalID, actionModifyTransfer); !ok {
		return
	}
	updated, err := h.store.CancelBeforeSubmission(r.Context(), domain.CancelBeforeSubmissionParams{
		TenantID: tenantID, TransferID: transferID, Reason: req.Reason, ActorPrincipalID: principalID,
	})
	if err != nil {
		h.writeTransferErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// MarkTransferReturned handles
// POST /v1/treasury/transfers/{id}/mark-returned — an operator action (not
// maker-restricted) recording that the bank returned an already-submitted
// transfer unexecuted. This is the real trigger for the doc's
// TreasuryTransferReturned event; nothing in this codebase polls for
// returns automatically yet, so this is the explicit, evidenced entry
// point until such a consumer exists.
func (h *Handler) MarkTransferReturned(w http.ResponseWriter, r *http.Request) {
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	transferID := chi.URLParam(r, "transferID")
	var req struct {
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Reason == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "reason is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, _, _, ok := h.loadAuthorizedTransfer(w, r, principalID, actionResolveTransfer); !ok {
		return
	}
	updated, err := h.store.MarkTransferReturned(r.Context(), domain.MarkTransferReturnedParams{
		TenantID: tenantID, TransferID: transferID, Reason: req.Reason, ActorPrincipalID: principalID,
	})
	if err != nil {
		h.writeTransferErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// ResolveTreasuryTransfer handles
// POST /v1/treasury/transfers/{id}/resolve — the doc's own command name.
// resolution is "RESUBMIT" (back to PENDING_APPROVAL for a fresh
// maker-checker cycle) or "CANCEL" (terminal).
func (h *Handler) ResolveTreasuryTransfer(w http.ResponseWriter, r *http.Request) {
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	transferID := chi.URLParam(r, "transferID")
	var req struct {
		Resolution string `json:"resolution"`
		Note       string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, _, _, ok := h.loadAuthorizedTransfer(w, r, principalID, actionResolveTransfer); !ok {
		return
	}
	updated, err := h.store.ResolveTreasuryTransfer(r.Context(), domain.ResolveTreasuryTransferParams{
		TenantID: tenantID, TransferID: transferID, Resolution: req.Resolution, Note: req.Note, ActorPrincipalID: principalID,
	})
	if err != nil {
		h.writeTransferErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// transferExecutionDate (TR-15, A26) is the date BNK-06 is asked to
// execute the payment on: the approved value date, or today (UTC) for a
// transfer created before TR-15, which never had one and executed on
// submission. ExecuteTreasuryTransfer has already refused a passed date.
func transferExecutionDate(t *domain.TreasuryTransfer, now time.Time) time.Time {
	if d, err := time.Parse(time.DateOnly, t.ValueDate); err == nil {
		return d
	}
	return now.UTC()
}
