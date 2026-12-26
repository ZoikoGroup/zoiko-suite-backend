package handler

import (
	"context"
	"errors"
	"net/http"
	"time"
	"zoiko.io/corporate-actions-svc/internal/containment"

	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// CapTableGateConfig configures gate G1 (design 3.4): ExecuteAction for the configured action types requires a CERTIFIED,
// non-stale cap-table certification for the action's legal entity and effective date.
//
// Enforce=false (the default, REQUIRE_CERTIFIED_CAP_TABLE unset) is shadow mode: the check runs and a would-block is logged
// and counted, and nothing is refused. Enforce=true refuses with 409 (required, stale, expired, or not CERTIFIED) or 503
// (the check could not be made: fail closed).
type CapTableGateConfig struct {
	Enforce     bool
	ActionTypes []string
	MaxAge      time.Duration
}

// WithCapTableGate turns the gate on (shadow or enforcing). Without it ExecuteAction is exactly as before.
func (h *Handler) WithCapTableGate(c CapTableGateConfig) *Handler {
	types := map[string]bool{}
	for _, t := range c.ActionTypes {
		types[t] = true
	}
	h.capGate = &capGate{enforce: c.Enforce, types: types, maxAge: c.MaxAge}
	return h
}

type capGate struct {
	enforce bool
	types   map[string]bool
	maxAge  time.Duration
}

// withCapTableGate attaches the gate request to the store call and returns it so the caller can read the shadow result.
func (h *Handler) withCapTableGate(ctx context.Context) (context.Context, *store.CapTableGateRequest) {
	if h.capGate == nil || len(h.capGate.types) == 0 {
		return ctx, nil
	}
	gr := &store.CapTableGateRequest{Enforce: h.capGate.enforce, ActionTypes: h.capGate.types, MaxAge: h.capGate.maxAge}
	// Directive 083 C7: the gate consults containment first (entity-level switch of the OWNERSHIP_SNAPSHOT_CERTIFICATION class,
	// or a tenant-wide switch); an existing certification cannot satisfy a gate while it applies, and an unknown state fails closed.
	guard := h.guard
	gr.Contain = func(ctx context.Context, legalEntityID string) error {
		return containmentUnusable(ctx, guard, legalEntityID)
	}
	return store.WithCapTableGate(ctx, gr), gr
}

// writeGateErr answers an ExecuteAction failure that came from the gate and reports whether it did.
func (h *Handler) writeGateErr(w http.ResponseWriter, err error) bool {
	var ref *store.CapTableGateRefusal
	if errors.As(err, &ref) {
		writeJSON(w, http.StatusConflict, map[string]interface{}{
			"error": "the legal entity has no usable certified cap table for this action's effective date", "code": ref.Code(),
			"reason_codes": ref.Usable.ReasonCodes, "certification_id": ref.Usable.CertificationID,
			"as_of": ref.Usable.AsOf, "holder_identity": "UNVERIFIED", "registry_acceptance": "NOT_CONNECTED",
		})
		return true
	}
	var cont *store.CapTableGateContained
	if errors.As(err, &cont) {
		var ce *containment.ContainedError
		if errors.As(cont.Err, &ce) {
			body := map[string]string{"error": "cap table certification cannot satisfy this gate while containment applies; it is refused until the switch is restored",
				"code": "containment_active", "reason_code": domain.GateCodeContained, "command_class": string(ce.Class)}
			if ce.Scope == containment.ScopeTenantWide {
				body["scope"], body["tenant_switch_id"] = containment.ScopeTenantWide, ce.SwitchID
			} else {
				body["scope"], body["switch_id"] = containment.ScopeEntity, ce.SwitchID
			}
			writeJSON(w, http.StatusLocked, body)
			return true
		}
		h.logger.Error("cap table gate could not read containment: failing closed", zap.Error(cont.Err))
		writeCoded(w, http.StatusServiceUnavailable, containment.ErrUnavailable.Code, containment.ErrUnavailable.Msg)
		return true
	}
	var un *store.CapTableGateUnavailable
	if errors.As(err, &un) {
		h.logger.Error("cap table gate could not be evaluated: failing closed", zap.Error(un.Err))
		writeCoded(w, http.StatusServiceUnavailable, domain.GateCodeUnavailable, "the cap table certification gate is unavailable")
		return true
	}
	return false
}

// logShadowGate records what the shadow gate found. It never changes the response.
func (h *Handler) logShadowGate(gr *store.CapTableGateRequest, a *domain.CorporateAction) {
	if gr == nil || gr.Enforce {
		return
	}
	switch {
	case gr.Result != nil && !gr.Result.Usable && len(gr.Result.ReasonCodes) > 0 && gr.Result.ReasonCodes[0] == domain.GateCodeContained:
		h.logger.Warn("cap_table_gate_shadow: would block under containment (shadow mode, action not blocked)",
			zap.String("action_id", a.ActionID), zap.String("action_type", string(a.ActionType)), zap.String("legal_entity_id", a.LegalEntityID))
	case gr.Err != nil:

		h.logger.Warn("cap_table_gate_shadow: could not be evaluated (shadow mode, action not blocked)",
			zap.String("action_id", a.ActionID), zap.String("action_type", string(a.ActionType)), zap.Error(gr.Err))
	case gr.Result != nil && !gr.Result.Usable:
		h.logger.Warn("cap_table_gate_shadow: would block (shadow mode, action not blocked)",
			zap.String("action_id", a.ActionID), zap.String("action_type", string(a.ActionType)),
			zap.String("legal_entity_id", a.LegalEntityID), zap.String("as_of", a.EffectiveDate),
			zap.Strings("reason_codes", gr.Result.ReasonCodes), zap.Int64("would_block_total", store.ShadowWouldBlockCount()))
	}
}
