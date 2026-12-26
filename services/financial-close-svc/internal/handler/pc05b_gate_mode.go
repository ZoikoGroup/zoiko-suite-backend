package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/domain"
)

// Close gate modes by legal entity and book (tracker PC-05b; CTO directive ZS-FIN-CTO-002 D4 option B; migration 000039;
// SPEC_DEVIATIONS B47).
//
//	POST /v1/close/gate-modes                       request a mode (Idempotency-Key) -> 202 PENDING_APPROVAL
//	POST /v1/close/gate-modes/{mode_id}/approve     a second person approves -> 200, the scope's next version
//	POST /v1/close/gate-modes/{mode_id}/reject      reason required -> 200 REJECTED
//	GET  /v1/close/gate-modes?legal_entity_id=      the entity's history
//	GET  /v1/close/gate-modes/effective?legal_entity_id=   the mode a close of the entity applies now, per gate
//
// The readiness check (checkReadiness) asks gateModesFor which mode each gate has for the period's legal entity.

const (
	actionCloseGateModeManage  = "CLOSE_GATE_MODE_MANAGE"
	actionCloseGateModeApprove = "CLOSE_GATE_MODE_APPROVE"
	actionCloseGateModeView    = "CLOSE_GATE_MODE_VIEW"
)

// SetCloseGateModes makes the close read its gate modes from close_gate_modes (tracker PC-05b). local is ENV=local;
// finCeiling and subCeiling are the deployment-wide settings that raise every entity to ENFORCE. Until this is called
// (tests of earlier behaviour) the deployment-wide settings decide alone, as before PC-05b.
func (h *Handler) SetCloseGateModes(local, finCeiling, subCeiling bool) *Handler {
	h.gateModes = &gateModeSettings{local: local, finCeiling: finCeiling, subCeiling: subCeiling}
	return h
}

// gateModeSettings is the deployment's part of the gate mode decision.
type gateModeSettings struct {
	local, finCeiling, subCeiling bool
}

// gateDecision is the mode one gate has for one close, and what decided it.
type gateDecision struct {
	mode, source string
}

// gateModesFor resolves both gates for a legal entity. An error (the modes cannot be read) refuses the close like any other
// dependency that cannot be checked: it is never read as OFF.
func (h *Handler) gateModesFor(ctx context.Context, legalEntityID string) (fin, sub gateDecision, err error) {
	legacy := func(on bool) gateDecision {
		if on {
			return gateDecision{domain.GateModeEnforce, "deployment_setting"}
		}
		return gateDecision{domain.GateModeOff, "deployment_setting"}
	}
	if h.gateModes == nil {
		return legacy(h.enforceCloseGate), legacy(!h.subledgerGateOff), nil
	}
	resolve := func(gate string, ceiling, localOn bool) (gateDecision, error) {
		rows, err := h.store.ApprovedCloseGateModes(ctx, legalEntityID, gate)
		if err != nil {
			return gateDecision{}, err
		}
		localDefault := domain.GateModeOff
		if localOn {
			localDefault = domain.GateModeEnforce
		}
		m, src := domain.EffectiveGateMode(rows, domain.GateModePolicy{Enforce: ceiling, Local: h.gateModes.local, LocalDefault: localDefault}, time.Now().UTC())
		return gateDecision{m, src}, nil
	}
	if fin, err = resolve(domain.GateFinancialControl, h.gateModes.finCeiling, h.enforceCloseGate); err != nil {
		return fin, sub, err
	}
	sub, err = resolve(domain.GateSubledgerControl, h.gateModes.subCeiling, !h.subledgerGateOff)
	return fin, sub, err
}

func (h *Handler) RequestCloseGateMode(w http.ResponseWriter, r *http.Request) {
	idempotencyKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	var req domain.RequestGateModeRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	req.LegalEntityID, req.BookID = strings.TrimSpace(req.LegalEntityID), strings.TrimSpace(req.BookID)
	req.Gate, req.Mode = strings.ToUpper(strings.TrimSpace(req.Gate)), strings.ToUpper(strings.TrimSpace(req.Mode))
	req.Reason, req.ChangeControlRef = strings.TrimSpace(req.Reason), strings.TrimSpace(req.ChangeControlRef)
	if req.LegalEntityID == "" || req.Reason == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id and reason are required")
		return
	}
	if !domain.ValidGate(req.Gate) || !domain.ValidGateMode(req.Mode) || len(req.BookID) > 64 {
		writeError(w, http.StatusBadRequest, "invalid_gate_mode", string(domain.ErrGateModeInvalid))
		return
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if req.Mode == domain.GateModeEnforce && req.ProvisionalUntil != nil {
		writeError(w, http.StatusBadRequest, "invalid_gate_mode", string(domain.ErrGateModeProvisionalOnEnforce))
		return
	}
	if req.ProvisionalUntil != nil && !req.ProvisionalUntil.After(now) {
		writeError(w, http.StatusUnprocessableEntity, "provisional_required", string(domain.ErrGateModeProvisionalNeeded))
		return
	}
	if req.Mode != domain.GateModeEnforce && req.ProvisionalUntil == nil && (h.gateModes == nil || !h.gateModes.local) {
		writeError(w, http.StatusUnprocessableEntity, "provisional_required", string(domain.ErrGateModeProvisionalNeeded))
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionCloseGateModeManage); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	m := &domain.GateModeSetting{
		ModeID: uuid.NewString(), LegalEntityID: req.LegalEntityID, BookID: req.BookID, Gate: req.Gate, Mode: req.Mode,
		Reason: req.Reason, ProvisionalUntil: req.ProvisionalUntil, RequestedByPrincipalID: principalID, RequestedAt: now,
	}
	if req.ChangeControlRef != "" {
		m.ChangeControlRef = &req.ChangeControlRef
	}
	var provisional string
	if req.ProvisionalUntil != nil {
		provisional = req.ProvisionalUntil.UTC().Format(time.RFC3339Nano)
	}
	requestHash := requestFingerprint(struct {
		LegalEntityID, BookID, Gate, Mode, Reason, ProvisionalUntil, ChangeControlRef string
	}{req.LegalEntityID, req.BookID, req.Gate, req.Mode, req.Reason, provisional, req.ChangeControlRef})
	if _, err := h.store.RequestCloseGateMode(correlated(r, ""), m, idempotencyKey, requestHash); err != nil {
		h.writeGateModeErr(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, m)
}

func (h *Handler) ApproveCloseGateMode(w http.ResponseWriter, r *http.Request) {
	h.decideCloseGateMode(w, r, true)
}

func (h *Handler) RejectCloseGateMode(w http.ResponseWriter, r *http.Request) {
	h.decideCloseGateMode(w, r, false)
}

func (h *Handler) decideCloseGateMode(w http.ResponseWriter, r *http.Request, approve bool) {
	modeID := chi.URLParam(r, "mode_id")
	idempotencyKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	var req domain.DecideScheduleAmendmentRequest
	if !decodeOptionalJSON(w, r, &req) {
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if !approve && req.Reason == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "reason is required to reject")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	cur, err := h.store.GetCloseGateMode(r.Context(), modeID)
	if err != nil {
		h.writeGateModeErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, cur.LegalEntityID, actionCloseGateModeApprove); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	requestHash := requestFingerprint(struct {
		ModeID, Reason string
		Approve        bool
	}{modeID, req.Reason, approve})
	now := time.Now().UTC()
	var m domain.GateModeSetting
	if approve {
		_, err = h.store.ApproveCloseGateMode(correlated(r, ""), modeID, principalID, req.Reason, now, &m, idempotencyKey, requestHash)
	} else {
		_, err = h.store.RejectCloseGateMode(correlated(r, ""), modeID, principalID, req.Reason, now, &m, idempotencyKey, requestHash)
	}
	if err != nil {
		h.writeGateModeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (h *Handler) ListCloseGateModes(w http.ResponseWriter, r *http.Request) {
	legalEntityID, ok := h.gateModeViewer(w, r)
	if !ok {
		return
	}
	list, err := h.store.ListCloseGateModes(r.Context(), legalEntityID)
	if err != nil {
		h.writeGateModeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// GetEffectiveCloseGateModes answers the mode a close of the entity applies now, per gate, and what decided it.
func (h *Handler) GetEffectiveCloseGateModes(w http.ResponseWriter, r *http.Request) {
	legalEntityID, ok := h.gateModeViewer(w, r)
	if !ok {
		return
	}
	fin, sub, err := h.gateModesFor(r.Context(), legalEntityID)
	if err != nil {
		h.writeGateModeErr(w, err)
		return
	}
	gates := relianceGateModes(fin, sub)
	// Tracker TR-05c4: the treasury transfer gate, when it exists.
	trs, wired, err := h.treasuryGateModeFor(r.Context(), legalEntityID)
	if err != nil {
		h.writeGateModeErr(w, err)
		return
	}
	if wired {
		gates = append(gates, domain.RelianceGateMode{Gate: domain.GateTreasuryTransfer, Mode: trs.mode, Source: trs.source})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"legal_entity_id": legalEntityID,
		"gates":           gates,
	})
}

func (h *Handler) gateModeViewer(w http.ResponseWriter, r *http.Request) (string, bool) {
	legalEntityID := strings.TrimSpace(r.URL.Query().Get("legal_entity_id"))
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id is required")
		return "", false
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return "", false
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return "", false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionCloseGateModeView); err != nil {
		h.writeAuthzErr(w, err)
		return "", false
	}
	return legalEntityID, true
}

func relianceGateModes(fin, sub gateDecision) []domain.RelianceGateMode {
	return []domain.RelianceGateMode{
		{Gate: domain.GateFinancialControl, Mode: fin.mode, Source: fin.source},
		{Gate: domain.GateSubledgerControl, Mode: sub.mode, Source: sub.source},
	}
}

func (h *Handler) writeGateModeErr(w http.ResponseWriter, err error) {
	if writeClaimErr(w, err) {
		return
	}
	switch {
	case errors.Is(err, domain.ErrSelfApproval):
		writeSelfApproval(w)
	case errors.Is(err, domain.ErrGateModeNotFound):
		writeError(w, http.StatusNotFound, "close_gate_mode_not_found", string(domain.ErrGateModeNotFound))
	case errors.Is(err, domain.ErrGateModeNotPending):
		writeError(w, http.StatusConflict, "close_gate_mode_not_pending", string(domain.ErrGateModeNotPending))
	case errors.Is(err, domain.ErrGateModePending):
		writeError(w, http.StatusConflict, "close_gate_mode_pending", string(domain.ErrGateModePending))
	case errors.Is(err, domain.ErrGateModeStale):
		writeError(w, http.StatusConflict, "close_gate_mode_stale", string(domain.ErrGateModeStale))
	case errors.Is(err, domain.ErrGateModeNeedsChangeControl):
		writeError(w, http.StatusUnprocessableEntity, "change_control_required", string(domain.ErrGateModeNeedsChangeControl))
	case errors.Is(err, domain.ErrIdentityMissing), errors.Is(err, domain.ErrTenantScopeMissing):
		writeError(w, http.StatusUnauthorized, "tenant_scope_missing", string(domain.ErrTenantScopeMissing))
	default:
		h.log.Error("close gate mode store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
	}
}
