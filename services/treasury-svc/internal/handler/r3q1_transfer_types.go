package handler

// CTO directive ZS-FIN-CTO-003 Q1/Q2 (tracker TR-15b): governed transfer types and the treasury type register. See
// domain/r3q1_transfer_types.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// Register permissions (access-control-svc migration 000076): proposing is STANDARD, deciding and revoking HIGH.
const (
	actionManageTransferType  = "TREASURY_TRANSFER_TYPE_MANAGE"
	actionApproveTransferType = "TREASURY_TRANSFER_TYPE_APPROVE"
)

// requestedTransferType checks a create or amend request's type: empty is allowed while drafting (approval requires
// one); otherwise known, enableable and fitting the accounts. On failure it has written the answer.
func requestedTransferType(w http.ResponseWriter, raw string, crossEntity bool) (string, bool) {
	t := strings.ToUpper(strings.TrimSpace(raw))
	if t == "" {
		return "", true
	}
	if err := domain.ValidateTransferTypeForAccounts(t, crossEntity); err != nil {
		switch {
		case errors.Is(err, domain.ErrTransferTypeInvalid):
			writeError(w, http.StatusBadRequest, "invalid_transfer_type", err.Error())
		case errors.Is(err, domain.ErrTransferTypeDisabled):
			writeError(w, http.StatusUnprocessableEntity, "transfer_type_disabled", err.Error())
		default:
			writeError(w, http.StatusUnprocessableEntity, "transfer_type_account_mismatch", err.Error())
		}
		return "", false
	}
	return t, true
}

// TypeRegisterDispatchPolicy is the release check of a transfer's type (Q1/Q2) and fee policy (Q5) followed by the
// certified bank and rail calendar (Q4, TR-15b4b). Without a calendar, a transfer whose type is in order is still
// refused with cutoff_unverified.
type TypeRegisterDispatchPolicy struct {
	store TypeRegisterStore
	rails RailCalendar
}

// TypeRegisterStore is what the release check reads: the enablements and the fee policy an approval relied on.
type TypeRegisterStore interface {
	TransferTypeEnablementsActive(ctx context.Context, tenantID string, ids ...string) (bool, error)
	TransferFeePolicyValid(ctx context.Context, tenantID, policyID string, now time.Time) (bool, error)
}

// NewTypeRegisterDispatchPolicy builds the policy over the store and banking-connector-svc's rail calendar (nil: no
// calendar, nothing is released).
func NewTypeRegisterDispatchPolicy(store TypeRegisterStore, rails RailCalendar) *TypeRegisterDispatchPolicy {
	return &TypeRegisterDispatchPolicy{store: store, rails: rails}
}

func (p *TypeRegisterDispatchPolicy) CheckDispatch(ctx context.Context, t *domain.TreasuryTransfer, source *domain.BankAccount, correlationID string, now time.Time) (domain.RailCalendarEvidence, error) {
	none := domain.RailCalendarEvidence{}
	if err := domain.ValidateTransferTypeForAccounts(t.TransferType, t.IsCrossEntity); err != nil {
		return none, err
	}
	if t.SourceTypeEnablementID == "" || (t.TransferType == domain.TransferTypeIntercompanyFund && t.TargetTypeEnablementID == "") {
		return none, fmt.Errorf("%w: the transfer's approval recorded no enablement", domain.ErrTypeEnablementNotActive)
	}
	active, err := p.store.TransferTypeEnablementsActive(ctx, t.TenantID, t.SourceTypeEnablementID, t.TargetTypeEnablementID)
	if err != nil {
		return none, err
	}
	if !active {
		return none, fmt.Errorf("%w: an enablement this transfer was approved under has been revoked or replaced; it needs a new approval", domain.ErrTypeEnablementNotActive)
	}
	// ZS-FIN-CTO-003 Q5: the fee policy the approval bound is resolved again at release.
	if t.FeePolicyID == "" {
		return none, fmt.Errorf("%w: the transfer's approval recorded no fee policy", domain.ErrFeePolicyNotActive)
	}
	valid, err := p.store.TransferFeePolicyValid(ctx, t.TenantID, t.FeePolicyID, now)
	if err != nil {
		return none, err
	}
	if !valid {
		return none, fmt.Errorf("%w: it was revoked or has expired; the transfer needs a new approval", domain.ErrFeePolicyNotActive)
	}
	// ZS-FIN-CTO-003 Q4 (TR-15b4b): checked at approval and again now. The approval must have relied on a certified
	// calendar; the release is decided by the calendar in force now (a superseding profile included): due today in the
	// rail's time zone, before its cut-off, value date guaranteed.
	if p.rails == nil {
		return none, domain.ErrDispatchCutoffUnverified
	}
	if !t.ApprovalRail().Bound() {
		return none, domain.ErrRailCalendarNotBound
	}
	return checkRailCalendar(ctx, p.rails, t, source, correlationID, true, now)
}

func (h *Handler) writeTypeEnablementErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrTypeEnablementNotFound):
		writeError(w, http.StatusNotFound, "type_enablement_not_found", err.Error())
	case errors.Is(err, domain.ErrTypeEnablementNotPending):
		writeError(w, http.StatusConflict, "type_enablement_decided", err.Error())
	case errors.Is(err, domain.ErrTypeEnablementNotActive):
		writeError(w, http.StatusConflict, "type_enablement_not_active", err.Error())
	case errors.Is(err, domain.ErrTypeEnablementPending):
		writeError(w, http.StatusConflict, "type_enablement_pending", err.Error())
	case errors.Is(err, domain.ErrTypeEnablementSelfApproval):
		writeError(w, http.StatusForbidden, "self_approval_forbidden", err.Error())
	case errors.Is(err, domain.ErrTypeEnablementInvalid), errors.Is(err, domain.ErrTransferTypeInvalid):
		writeError(w, http.StatusBadRequest, "invalid_type_enablement", err.Error())
	case errors.Is(err, domain.ErrTransferTypeDisabled):
		writeError(w, http.StatusUnprocessableEntity, "transfer_type_disabled", err.Error())
	default:
		h.log.Error("transfer type register operation failed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_error", err.Error())
	}
}

// ListTypeEnablements handles GET /v1/treasury/transfer-types/enablements?legal_entity_id=.
func (h *Handler) ListTypeEnablements(w http.ResponseWriter, r *http.Request) {
	entity := strings.TrimSpace(r.URL.Query().Get("legal_entity_id"))
	if entity == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, entity, actionViewPositions); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	list, err := h.store.ListTypeEnablements(r.Context(), svcmiddleware.TenantFromContext(r.Context()), entity)
	if err != nil {
		h.writeTypeEnablementErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// ProposeTypeEnablement handles POST /v1/treasury/transfer-types/enablements (Idempotency-Key required).
func (h *Handler) ProposeTypeEnablement(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LegalEntityID string `json:"legal_entity_id"`
		TransferType  string `json:"transfer_type"`
		EvidenceRef   string `json:"evidence_ref"`
		Reason        string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	p, err := domain.ProposeTypeEnablementParams{TenantID: svcmiddleware.TenantFromContext(r.Context()), LegalEntityID: req.LegalEntityID,
		TransferType: req.TransferType, EvidenceRef: req.EvidenceRef, Reason: req.Reason, ProposedBy: principalID,
		RequestKey: r.Header.Get("Idempotency-Key")}.Validate()
	if err != nil {
		h.writeTypeEnablementErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, p.LegalEntityID, actionManageTransferType); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	e, created, err := h.store.ProposeTypeEnablement(r.Context(), p)
	if err != nil {
		h.writeTypeEnablementErr(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, e)
}

// ApproveTypeEnablement, RejectTypeEnablement and RevokeTypeEnablement handle
// POST /v1/treasury/transfer-types/enablements/{enablementID}/approve|reject|revoke.
func (h *Handler) ApproveTypeEnablement(w http.ResponseWriter, r *http.Request) {
	h.decideTypeEnablement(w, r, true)
}
func (h *Handler) RejectTypeEnablement(w http.ResponseWriter, r *http.Request) {
	h.decideTypeEnablement(w, r, false)
}

func (h *Handler) decideTypeEnablement(w http.ResponseWriter, r *http.Request, approve bool) {
	var req struct {
		Note string `json:"note"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if !approve && strings.TrimSpace(req.Note) == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "note (the reason for rejecting) is required")
		return
	}
	e, principalID, ok := h.loadTypeEnablementForDecision(w, r)
	if !ok {
		return
	}
	out, err := h.store.DecideTypeEnablement(r.Context(), domain.DecideTypeEnablementParams{TenantID: e.TenantID, EnablementID: e.EnablementID,
		DeciderID: principalID, Note: strings.TrimSpace(req.Note), Approve: approve})
	if err != nil {
		h.writeTypeEnablementErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) RevokeTypeEnablement(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Reason) == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "reason is required")
		return
	}
	e, principalID, ok := h.loadTypeEnablementForDecision(w, r)
	if !ok {
		return
	}
	out, err := h.store.RevokeTypeEnablement(r.Context(), domain.RevokeTypeEnablementParams{TenantID: e.TenantID, EnablementID: e.EnablementID,
		RevokedBy: principalID, Reason: strings.TrimSpace(req.Reason)})
	if err != nil {
		h.writeTypeEnablementErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// loadTypeEnablementForDecision reads the enablement and authorizes the approve permission in its legal entity.
func (h *Handler) loadTypeEnablementForDecision(w http.ResponseWriter, r *http.Request) (*domain.TransferTypeEnablement, string, bool) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return nil, "", false
	}
	e, err := h.store.GetTypeEnablement(r.Context(), svcmiddleware.TenantFromContext(r.Context()), chi.URLParam(r, "enablementID"))
	if err != nil {
		h.writeTypeEnablementErr(w, err)
		return nil, "", false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, e.LegalEntityID, actionApproveTransferType); err != nil {
		h.writeAuthzErr(w, err)
		return nil, "", false
	}
	return e, principalID, true
}
