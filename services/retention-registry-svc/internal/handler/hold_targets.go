package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"zoiko.io/retention-registry-svc/internal/domain"
)

// Targets, receipts and amendment of a hold (ZS-SVC-S-001 §5.5–5.7).
//
// Receipts and target registration use LEGAL_HOLD_MANAGE. A dedicated receipt action
// for connector principals is a role-design question left open; until then a
// principal that can manage holds can record a receipt, so grant it narrowly.

func (h *Handler) writeTargetErr(w http.ResponseWriter, what string, err error) {
	switch {
	case errors.Is(err, domain.ErrTargetNotFound):
		writeError(w, http.StatusNotFound, "hold target not found")
	case errors.Is(err, domain.ErrTargetExists), errors.Is(err, domain.ErrReceiptStale):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrAmendNoChange):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		h.writeHoldErr(w, what, err)
	}
}

type addTargetRequest struct {
	TargetType string `json:"target_type"`
	TargetRef  string `json:"target_ref"`
}

// AddHoldTarget handles POST /v1/legal-holds/{id}/targets.
func (h *Handler) AddHoldTarget(w http.ResponseWriter, r *http.Request) {
	var req addTargetRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.TargetType, req.TargetRef = strings.TrimSpace(req.TargetType), strings.TrimSpace(req.TargetRef)
	if req.TargetType == "" || req.TargetRef == "" || len(req.TargetType) > 64 || len(req.TargetRef) > 256 {
		writeError(w, http.StatusBadRequest, "target_type (max 64) and target_ref (max 256) are required")
		return
	}
	existing, tenantID, principalID, ok := h.loadHoldForCommand(w, r, LegalHoldManage)
	if !ok {
		return
	}
	correlationID := correlationFrom(r)
	t, err := h.store.AddHoldTarget(r.Context(), domain.AddTargetInput{
		HoldID: existing.LegalHoldID, CallerTenantID: tenantID, Actor: principalID,
		TargetType: req.TargetType, TargetRef: req.TargetRef,
	}, correlationID, holdOutbox("legal_hold.target_added", existing, principalID, correlationID))
	if err != nil {
		h.writeTargetErr(w, "failed to add hold target", err)
		return
	}
	writeJSON(w, http.StatusCreated, t)
}

// ListHoldTargets handles GET /v1/legal-holds/{id}/targets: targets plus coverage.
func (h *Handler) ListHoldTargets(w http.ResponseWriter, r *http.Request) {
	existing, tenantID, _, ok := h.loadHoldForCommand(w, r, LegalHoldRead)
	if !ok {
		return
	}
	cov, err := h.store.ListHoldTargets(r.Context(), existing.LegalHoldID, tenantID)
	if err != nil {
		h.writeTargetErr(w, "failed to list hold targets", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"coverage": cov,
		// Central enforcement is reported on its own axis and is not derived from receipts.
		"central_enforcement": map[string]any{"blocks_disposition": existing.BlocksDisposition, "hold_status": existing.HoldStatus},
	})
}

type receiptRequest struct {
	Outcome               string  `json:"outcome"`
	ScopeRevision         *int    `json:"scope_revision"`
	ConnectorVersion      string  `json:"connector_version"`
	ProtectedVersionCount *int    `json:"protected_version_count"`
	CheckpointAt          *string `json:"last_checkpoint_at"`
	FailureReason         string  `json:"failure_reason"`
}

// RecordTargetReceipt handles POST /v1/legal-holds/{id}/targets/{target_id}/receipt.
func (h *Handler) RecordTargetReceipt(w http.ResponseWriter, r *http.Request) {
	var req receiptRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.ScopeRevision == nil {
		writeError(w, http.StatusBadRequest, "scope_revision is required: a receipt must name the scope it confirms")
		return
	}
	in := domain.ReceiptInput{Outcome: req.Outcome, ScopeRevision: *req.ScopeRevision,
		ConnectorVersion: strings.TrimSpace(req.ConnectorVersion), ProtectedVersionCount: req.ProtectedVersionCount,
		FailureReason: strings.TrimSpace(req.FailureReason)}
	switch req.Outcome {
	case domain.ReceiptAck:
		if in.ConnectorVersion == "" || req.ProtectedVersionCount == nil || *req.ProtectedVersionCount < 0 {
			writeError(w, http.StatusBadRequest, "an ACK needs connector_version and a non-negative protected_version_count")
			return
		}
	case domain.ReceiptFailed:
		if in.FailureReason == "" {
			writeError(w, http.StatusBadRequest, "a FAILED receipt needs failure_reason")
			return
		}
	default:
		writeError(w, http.StatusBadRequest, "outcome must be ACK or FAILED")
		return
	}
	if req.CheckpointAt != nil {
		t, err := time.Parse(time.RFC3339, *req.CheckpointAt)
		if err != nil {
			writeError(w, http.StatusBadRequest, "last_checkpoint_at must be RFC3339")
			return
		}
		in.CheckpointAt = &t
	}
	existing, tenantID, principalID, ok := h.loadHoldForCommand(w, r, LegalHoldManage)
	if !ok {
		return
	}
	in.HoldID, in.TargetID, in.CallerTenantID, in.Actor = existing.LegalHoldID, chi.URLParam(r, "target_id"), tenantID, principalID
	correlationID := correlationFrom(r)
	t, err := h.store.RecordTargetReceipt(r.Context(), in, correlationID,
		holdOutbox("legal_hold.receipt_recorded", existing, principalID, correlationID))
	if err != nil {
		h.writeTargetErr(w, "failed to record receipt", err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

type amendRequest struct {
	ExpectedRevision  *int      `json:"expected_revision"`
	Reason            string    `json:"reason"`
	ScopeDescription  *string   `json:"scope_description"`
	CustodiansObjects *[]string `json:"custodians_objects"`
	Authority         *string   `json:"authority"`
	Title             *string   `json:"title"`
	MatterRef         *string   `json:"matter_ref"`
	OwnerPrincipalID  *string   `json:"owner_principal_id"`
	ReviewCadenceDays *int      `json:"review_cadence_days"`
}

// AmendLegalHold handles POST /v1/legal-holds/{id}/amend. It cannot change the
// enforcement scope (record class, tenant, entity): those fields are not accepted,
// so amending never interrupts protection.
func (h *Handler) AmendLegalHold(w http.ResponseWriter, r *http.Request) {
	var req amendRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body (enforcement scope fields cannot be amended)")
		return
	}
	if req.ExpectedRevision == nil {
		writeError(w, http.StatusBadRequest, "expected_revision is required")
		return
	}
	if req.ReviewCadenceDays != nil && (*req.ReviewCadenceDays < 1 || *req.ReviewCadenceDays > 3650) {
		writeError(w, http.StatusBadRequest, "review_cadence_days must be between 1 and 3650")
		return
	}
	for _, p := range []*string{req.ScopeDescription, req.Authority} {
		if p != nil && strings.TrimSpace(*p) == "" {
			writeError(w, http.StatusBadRequest, "scope_description and authority cannot be blank")
			return
		}
	}
	existing, tenantID, principalID, ok := h.loadHoldForCommand(w, r, LegalHoldManage)
	if !ok {
		return
	}
	correlationID := correlationFrom(r)
	updated, err := h.store.AmendLegalHold(r.Context(), domain.AmendInput{
		ID: existing.LegalHoldID, CallerTenantID: tenantID, Actor: principalID,
		ExpectedRevision: *req.ExpectedRevision, Reason: req.Reason,
		ScopeDescription: req.ScopeDescription, CustodiansObjects: req.CustodiansObjects, Authority: req.Authority,
		Title: req.Title, MatterRef: req.MatterRef, OwnerPrincipalID: req.OwnerPrincipalID, ReviewCadenceDays: req.ReviewCadenceDays,
	}, correlationID, holdOutbox("legal_hold.amended", existing, principalID, correlationID))
	if err != nil {
		h.writeTargetErr(w, "failed to amend legal hold", err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}
