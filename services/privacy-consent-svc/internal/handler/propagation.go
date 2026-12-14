package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"zoiko.io/privacy-consent-svc/internal/domain"
)

// PrivacyPropagationRecord gates declaring a withdrawal's downstream targets and
// reporting their confirmations. It is its own action, not PRIVACY_CONSENT_WITHDRAW:
// the principal that withdraws is not the one that should vouch for a downstream system,
// and a downstream service's own principal needs to report without being able to withdraw.
const PrivacyPropagationRecord = "PRIVACY_PROPAGATION_RECORD"

func (h *Handler) writePropagationErr(w http.ResponseWriter, op string, err error) {
	switch {
	case errors.Is(err, domain.ErrConsentReceiptNotFound):
		writeError(w, http.StatusNotFound, "consent receipt not found")
	case errors.Is(err, domain.ErrPropagationTargetNotFound):
		writeError(w, http.StatusNotFound, "propagation target not found")
	case errors.Is(err, domain.ErrNotWithdrawn), errors.Is(err, domain.ErrPropagationTargetExists),
		errors.Is(err, domain.ErrAlreadyAcknowledged):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrConfirmationStale):
		writeError(w, http.StatusConflict, err.Error())
	default:
		h.storeFailure(w, op, err)
	}
}

// AddPropagationTarget handles POST /privacy/consents/{consentReceiptID}/propagation-targets.
func (h *Handler) AddPropagationTarget(w http.ResponseWriter, r *http.Request) {
	receiptID := chi.URLParam(r, "consentReceiptID")
	cc, ok := h.begin(w, r, PrivacyPropagationRecord)
	if !ok {
		return
	}
	var req domain.AddPropagationTargetRequest
	if err := json.Unmarshal(cc.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.TargetSystemID = strings.TrimSpace(req.TargetSystemID)
	if req.TargetSystemID == "" || len(req.TargetSystemID) > 128 {
		writeError(w, http.StatusBadRequest, "target_system_id is required (max 128)")
		return
	}
	if !h.ownedReceipt(w, r, "AddPropagationTarget", receiptID, cc.Tenant) {
		return
	}
	payload, existing, err := h.execute(r, cc, "AddPropagationTarget", http.StatusCreated, func(ctx context.Context) (any, error) {
		return h.store.AddPropagationTarget(ctx, receiptID, req.TargetSystemID, cc.Principal)
	})
	if err != nil {
		h.writePropagationErr(w, "AddPropagationTarget", err)
		return
	}
	h.finish(w, cc, existing, http.StatusCreated, payload)
}

// RecordPropagationConfirmation handles
// POST /privacy/consents/{consentReceiptID}/propagation-targets/{targetSystemID}/confirmation.
func (h *Handler) RecordPropagationConfirmation(w http.ResponseWriter, r *http.Request) {
	receiptID := chi.URLParam(r, "consentReceiptID")
	systemID := chi.URLParam(r, "targetSystemID")
	cc, ok := h.begin(w, r, PrivacyPropagationRecord)
	if !ok {
		return
	}
	var req domain.PropagationConfirmationRequest
	if err := json.Unmarshal(cc.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.ErrorReason = strings.TrimSpace(req.ErrorReason)
	switch req.Outcome {
	case domain.ConfirmAck:
	case domain.ConfirmFailed:
		if req.ErrorReason == "" {
			writeError(w, http.StatusBadRequest, "a FAILED report needs error_reason")
			return
		}
	default:
		writeError(w, http.StatusBadRequest, "outcome must be ACK or FAILED")
		return
	}
	if req.ConsentReceiptID == "" {
		writeError(w, http.StatusBadRequest, "consent_receipt_id is required: a confirmation must name the consent it applies to")
		return
	}
	if req.ObservedEffectAt != nil && req.ObservedEffectAt.After(time.Now().UTC().Add(time.Minute)) {
		writeError(w, http.StatusBadRequest, "observed_effect_at cannot be in the future")
		return
	}
	if !h.ownedReceipt(w, r, "RecordPropagationConfirmation", receiptID, cc.Tenant) {
		return
	}
	payload, existing, err := h.execute(r, cc, "RecordPropagationConfirmation", http.StatusOK, func(ctx context.Context) (any, error) {
		return h.store.RecordPropagationConfirmation(ctx, receiptID, systemID, req, cc.Principal)
	})
	if err != nil {
		h.writePropagationErr(w, "RecordPropagationConfirmation", err)
		return
	}
	h.finish(w, cc, existing, http.StatusOK, payload)
}

// GetPropagation handles GET /privacy/consents/{consentReceiptID}/propagation.
func (h *Handler) GetPropagation(w http.ResponseWriter, r *http.Request) {
	receiptID := chi.URLParam(r, "consentReceiptID")
	_, tenant, ok := h.beginRead(w, r, PrivacyConsentRead)
	if !ok {
		return
	}
	if !h.ownedReceipt(w, r, "GetPropagation", receiptID, tenant) {
		return
	}
	view, err := h.store.GetPropagation(r.Context(), receiptID)
	if err != nil {
		h.writePropagationErr(w, "GetPropagation", err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// GetConsentHistory handles GET /privacy/consents/{consentReceiptID}/history.
func (h *Handler) GetConsentHistory(w http.ResponseWriter, r *http.Request) {
	receiptID := chi.URLParam(r, "consentReceiptID")
	_, tenant, ok := h.beginRead(w, r, PrivacyConsentRead)
	if !ok {
		return
	}
	if !h.ownedReceipt(w, r, "GetConsentHistory", receiptID, tenant) {
		return
	}
	hist, err := h.store.GetConsentHistory(r.Context(), receiptID)
	if err != nil {
		h.writePropagationErr(w, "GetConsentHistory", err)
		return
	}
	writeJSON(w, http.StatusOK, hist)
}
