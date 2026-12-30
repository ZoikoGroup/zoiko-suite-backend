package handler

// Restricted cash (tracker TR-09, treasury A14/B37; CTO directive
// ZS-FIN-CTO-002 T12): the bank account's restriction register. A change
// (restriction, amendment, release, attestation) is proposed by one
// principal and approved or rejected by another; nothing takes effect until
// it is approved, except that a proposed new restriction already counts
// against liquidity (see store.restrictedAmountSQL).

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

const (
	// actionReadRestrictedCash is the one canonical restricted-cash read
	// (BNK-01 restricted.cash.read; directive T12). The register shows
	// pledges, reasons and evidence references.
	actionReadRestrictedCash = "TREASURY_RESTRICTED_CASH_READ"
	// actionManageRestriction proposes a change; actionApproveRestriction
	// decides one. Separate so that a role can hold one without the other.
	actionManageRestriction  = "TREASURY_RESTRICTION_MANAGE"
	actionApproveRestriction = "TREASURY_RESTRICTION_APPROVE"
)

func (h *Handler) writeRestrictionErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrBankAccountNotFound):
		writeError(w, http.StatusNotFound, "bank_account_not_found", "")
	case errors.Is(err, domain.ErrRestrictionInvalid):
		writeError(w, http.StatusBadRequest, "invalid_restriction", err.Error())
	case errors.Is(err, domain.ErrRestrictionRequestNotFound):
		writeError(w, http.StatusNotFound, "restriction_request_not_found", err.Error())
	case errors.Is(err, domain.ErrRestrictionRequestNotPending):
		writeError(w, http.StatusConflict, "restriction_request_decided", err.Error())
	case errors.Is(err, domain.ErrRestrictionTargetInvalid):
		writeError(w, http.StatusConflict, "restriction_target_invalid", err.Error())
	case errors.Is(err, domain.ErrRestrictionChangePending):
		writeError(w, http.StatusConflict, "restriction_change_pending", err.Error())
	case errors.Is(err, domain.ErrRestrictionDuplicate):
		writeError(w, http.StatusConflict, "restriction_duplicate", err.Error())
	case errors.Is(err, domain.ErrRestrictionSelfApproval):
		writeError(w, http.StatusForbidden, "self_approval_forbidden", err.Error())
	case errors.Is(err, domain.ErrRestrictionKeyReused):
		writeError(w, http.StatusUnprocessableEntity, "idempotency_key_reused", err.Error())
	case errors.Is(err, domain.ErrRestrictionReasonRequired):
		writeError(w, http.StatusBadRequest, "reason_required", err.Error())
	default:
		h.log.Error("restriction operation failed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_error", "the restriction register is unavailable")
	}
}

type proposeRestrictionRequest struct {
	Action          string         `json:"action"`
	TargetRequestID string         `json:"target_request_id"`
	RestrictionType string         `json:"restriction_type"`
	CurrencyCode    string         `json:"currency_code"`
	Amount          domain.Decimal `json:"amount"`
	ExcludedByBank  *bool          `json:"excluded_by_bank"`
	EffectiveFrom   string         `json:"effective_from"`
	EffectiveTo     string         `json:"effective_to"`
	EvidenceRef     string         `json:"evidence_ref"`
	Reason          string         `json:"reason"`
}

// restrictionRequestHash is the hash of what a proposal asks for, after
// normalisation, so a retry under the same Idempotency-Key is recognised
// and a different request under it is refused.
func restrictionRequestHash(p domain.ProposeRestrictionParams) string {
	b, _ := json.Marshal([]any{p.BankAccountID, p.Action, p.TargetRequestID, p.RestrictionType, p.CurrencyCode,
		string(p.Amount), p.ExcludedByBank, p.EffectiveFrom, p.EffectiveTo, p.EvidenceRef, p.Reason})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ProposeRestriction handles
// POST /v1/treasury/accounts/{accountID}/restriction-requests. Needs an
// Idempotency-Key: a retry answers the first request (200), a first
// request 201.
func (h *Handler) ProposeRestriction(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 255 {
		writeError(w, http.StatusBadRequest, "idempotency_key_required", "an Idempotency-Key header (at most 255 characters) is required")
		return
	}
	var req proposeRestrictionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	accountID := chi.URLParam(r, "accountID")
	acct, ok := h.fetchAccountForAuth(w, r, accountID)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, acct.LegalEntityID, actionManageRestriction); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	p := domain.ProposeRestrictionParams{
		TenantID: svcmiddleware.TenantFromContext(r.Context()), BankAccountID: accountID, ProposedBy: principalID,
		Action: req.Action, TargetRequestID: req.TargetRequestID,
		RestrictionType: req.RestrictionType, CurrencyCode: req.CurrencyCode, Amount: req.Amount, ExcludedByBank: req.ExcludedByBank,
		EffectiveFrom: req.EffectiveFrom, EffectiveTo: req.EffectiveTo, EvidenceRef: req.EvidenceRef, Reason: req.Reason,
		RequestKey: key,
	}
	if err := domain.ValidateRestrictionProposal(&p); err != nil {
		h.writeRestrictionErr(w, err)
		return
	}
	if p.Action == domain.RestrictionActionRestrict {
		if !strings.EqualFold(p.CurrencyCode, strings.TrimSpace(acct.CurrencyCode)) {
			writeError(w, http.StatusBadRequest, "invalid_restriction", "a restriction is in the account's currency ("+acct.CurrencyCode+")")
			return
		}
		amount, err := p.Amount.Rat()
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_amount", err.Error())
			return
		}
		if !h.validateCurrencyPrecision(w, r, amount, p.CurrencyCode) {
			return
		}
	}
	p.RequestHash = restrictionRequestHash(p)
	created, replayed, err := h.store.ProposeRestriction(r.Context(), p)
	if err != nil {
		h.writeRestrictionErr(w, err)
		return
	}
	if replayed {
		writeJSON(w, http.StatusOK, created)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

type decideRestrictionRequest struct {
	Reason string `json:"reason"`
}

// ApproveRestriction handles
// POST /v1/treasury/accounts/{accountID}/restriction-requests/{requestID}/approve.
func (h *Handler) ApproveRestriction(w http.ResponseWriter, r *http.Request) {
	h.decideRestriction(w, r, true)
}

// RejectRestriction handles
// POST /v1/treasury/accounts/{accountID}/restriction-requests/{requestID}/reject.
// A reason is required. The proposer may reject (withdraw) their own request.
func (h *Handler) RejectRestriction(w http.ResponseWriter, r *http.Request) {
	h.decideRestriction(w, r, false)
}

func (h *Handler) decideRestriction(w http.ResponseWriter, r *http.Request, approve bool) {
	var req decideRestrictionRequest
	// The body is optional for an approval.
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	accountID := chi.URLParam(r, "accountID")
	acct, ok := h.fetchAccountForAuth(w, r, accountID)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, acct.LegalEntityID, actionApproveRestriction); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	out, err := h.store.DecideRestriction(r.Context(), domain.DecideRestrictionParams{
		TenantID: svcmiddleware.TenantFromContext(r.Context()), BankAccountID: accountID,
		RequestID: chi.URLParam(r, "requestID"), DeciderID: principalID, Reason: req.Reason, Approve: approve,
	})
	if err != nil {
		h.writeRestrictionErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// GetAccountRestrictions handles
// GET /v1/treasury/accounts/{accountID}/restrictions: the register, the
// account's restriction status (KNOWN/UNKNOWN) and what is deducted today.
func (h *Handler) GetAccountRestrictions(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	accountID := chi.URLParam(r, "accountID")
	acct, ok := h.fetchAccountForAuth(w, r, accountID)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, acct.LegalEntityID, actionReadRestrictedCash); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	out, err := h.store.GetAccountRestrictions(r.Context(), svcmiddleware.TenantFromContext(r.Context()), accountID, time.Now())
	if err != nil {
		h.writeRestrictionErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
