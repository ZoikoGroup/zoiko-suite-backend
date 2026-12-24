package handler

// TR-05c3 (CTO directives ZS-FIN-CTO-002 T8, ZS-FIN-CTO-003 Q18; SPEC_DEVIATIONS B49): a transfer's legs and their bank
// evidence, the person's link of a confirmed inbound credit as the credit leg, and what keeps an entity's close blocked.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// TransferLegStore is the leg evidence store (the PgStore).
type TransferLegStore interface {
	LinkTransferCreditEvidence(ctx context.Context, p domain.LinkCreditEvidenceParams) (*domain.TransferLegs, bool, error)
	TransferLegs(ctx context.Context, tenantID, transferID string) (*domain.TransferLegs, error)
	ListTreasuryCloseBlockers(ctx context.Context, tenantID, legalEntityID string, through time.Time) ([]domain.TreasuryCloseBlocker, error)
}

// WithTransferLegs sets the leg evidence store. Without one, these endpoints answer 503.
func (h *Handler) WithTransferLegs(s TransferLegStore) *Handler {
	h.transferLegs = s
	return h
}

func (h *Handler) transferLegsReady(w http.ResponseWriter) bool {
	if h.transferLegs == nil {
		writeError(w, http.StatusServiceUnavailable, "transfer_legs_unavailable", "transfer leg evidence is not configured")
		return false
	}
	return true
}

// GetTransferLegs handles GET /v1/treasury/transfers/{transferID}/legs: the debit and credit legs' bank evidence, the
// value date the journal can be posted on (only when both legs carry the same one) and the accounting exception when
// they differ.
func (h *Handler) GetTransferLegs(w http.ResponseWriter, r *http.Request) {
	if !h.transferLegsReady(w) {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	transfer, _, _, ok := h.loadAuthorizedTransfer(w, r, principalID, actionViewPositions)
	if !ok {
		return
	}
	out, err := h.transferLegs.TransferLegs(r.Context(), transfer.TenantID, transfer.TransferID)
	if err != nil {
		h.writeTransferLegErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// LinkTransferCreditEvidence handles POST /v1/treasury/transfers/{transferID}/legs/credit {settlement_id}: a person
// links the confirmed inbound credit (banking-connector-svc D5, classified TRANSFER) that evidences the transfer's
// receipt. 201 when linked, 200 when that credit was already the leg's.
func (h *Handler) LinkTransferCreditEvidence(w http.ResponseWriter, r *http.Request) {
	if !h.transferLegsReady(w) {
		return
	}
	var req struct {
		SettlementID string `json:"settlement_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	req.SettlementID = strings.TrimSpace(req.SettlementID)
	if req.SettlementID == "" || len(req.SettlementID) > 255 {
		writeError(w, http.StatusBadRequest, "missing_field", "settlement_id (Banking's confirmed inbound settlement) is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	transfer, _, _, ok := h.loadAuthorizedTransfer(w, r, principalID, actionResolveTransfer)
	if !ok {
		return
	}
	out, replay, err := h.transferLegs.LinkTransferCreditEvidence(r.Context(), domain.LinkCreditEvidenceParams{
		TenantID: svcmiddleware.TenantFromContext(r.Context()), TransferID: transfer.TransferID,
		SettlementID: req.SettlementID, ActorPrincipalID: principalID,
	})
	if err != nil {
		h.writeTransferLegErr(w, err)
		return
	}
	status := http.StatusCreated
	if replay {
		status = http.StatusOK
	}
	writeJSON(w, status, out)
}

// ListTreasuryCloseBlockers handles GET /v1/treasury/close-blockers?legal_entity_id=&through=YYYY-MM-DD: the settled
// cross-entity transfers, either of whose entities is the one asked about, that keep its books from closing through
// that day (domain.ClassifyCloseBlocker). An empty list is the only "nothing blocks".
func (h *Handler) ListTreasuryCloseBlockers(w http.ResponseWriter, r *http.Request) {
	if !h.transferLegsReady(w) {
		return
	}
	q := r.URL.Query()
	legalEntityID := strings.TrimSpace(q.Get("legal_entity_id"))
	if legalEntityID == "" || q.Get("through") == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id and through (YYYY-MM-DD) are required")
		return
	}
	through, err := domain.ParseThroughDate(q.Get("through"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_through", err.Error())
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionViewPositions); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	out, err := h.transferLegs.ListTreasuryCloseBlockers(r.Context(), svcmiddleware.TenantFromContext(r.Context()), legalEntityID, through)
	if err != nil {
		h.writeTransferLegErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"legal_entity_id": legalEntityID, "through": through.Format(time.DateOnly), "blockers": out})
}

func (h *Handler) writeTransferLegErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrInboundCreditNotFound):
		writeError(w, http.StatusNotFound, "inbound_credit_not_found", err.Error())
	case errors.Is(err, domain.ErrInboundCreditMismatch):
		writeError(w, http.StatusUnprocessableEntity, "inbound_credit_mismatch", err.Error())
	case errors.Is(err, domain.ErrInboundCreditLinked):
		writeError(w, http.StatusConflict, "inbound_credit_linked", err.Error())
	case errors.Is(err, domain.ErrInboundCreditReversed):
		writeError(w, http.StatusConflict, "inbound_credit_reversed", err.Error())
	case errors.Is(err, domain.ErrLegEvidenceConflict):
		writeError(w, http.StatusConflict, "leg_evidence_conflict", err.Error())
	case errors.Is(err, domain.ErrCreditLegNotSent):
		writeError(w, http.StatusConflict, "transfer_not_sent", err.Error())
	case errors.Is(err, domain.ErrCreditLinkerNotIndependent):
		writeError(w, http.StatusForbidden, "linker_not_independent", err.Error())
	default:
		h.writeTransferErr(w, err)
	}
}
