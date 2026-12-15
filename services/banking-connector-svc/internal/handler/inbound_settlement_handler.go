package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/banking-connector-svc/internal/domain"
	"zoiko.io/banking-connector-svc/internal/middleware"
	"zoiko.io/banking-connector-svc/internal/store"
)

// D5: inbound settlement confirmation. Banking alone confirms inbound money; receipt, posting and match consume the fact.
const (
	BANKING_INBOUND_SETTLEMENT_CONFIRM = "BANKING_INBOUND_SETTLEMENT_CONFIRM"
	BANKING_INBOUND_SETTLEMENT_REVERSE = "BANKING_INBOUND_SETTLEMENT_REVERSE"
	BANKING_INBOUND_SETTLEMENT_READ    = "BANKING_INBOUND_SETTLEMENT_READ"
)

// TransactionEntityResolver resolves the legal entity that owns a canonical transaction.
type TransactionEntityResolver interface {
	TransactionLegalEntity(ctx context.Context, tenantID, transactionID string) (string, error)
}

// InboundSettlementHandler serves the D5 routes.
type InboundSettlementHandler struct {
	*Handler
	settlements store.InboundSettlementStore
	txns        TransactionEntityResolver
}

// RegisterInboundSettlementRoutes mounts the D5 routes.
func RegisterInboundSettlementRoutes(r chi.Router, h *Handler, st store.InboundSettlementStore, txns TransactionEntityResolver) {
	ih := &InboundSettlementHandler{Handler: h, settlements: st, txns: txns}
	r.Post("/v1/banking/inbound-settlements", ih.Confirm)
	r.Get("/v1/banking/inbound-settlements/{id}", ih.Get)
	r.Post("/v1/banking/inbound-settlements/{id}/reverse", ih.Reverse)
}

func (h *InboundSettlementHandler) writeSettlementErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrTransactionNotFound):
		writeError(w, http.StatusNotFound, "canonical transaction not found")
	case errors.Is(err, domain.ErrSettlementNotFound):
		writeError(w, http.StatusNotFound, "inbound settlement not found")
	case errors.Is(err, domain.ErrSettlementNotFinal), errors.Is(err, domain.ErrSettlementConflict), errors.Is(err, domain.ErrSettlementNotReversible):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrSettlementNotACredit), errors.Is(err, domain.ErrSettlementClassification), errors.Is(err, domain.ErrSettlementInvalid):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, domain.ErrSettlementSelfReversal):
		writeError(w, http.StatusForbidden, err.Error())
	default:
		h.logger.Error("inbound settlement operation failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "inbound settlement operation failed")
	}
}

type confirmSettlementBody struct {
	TransactionID     string `json:"transaction_id"`
	Classification    string `json:"classification"`
	CustomerReference string `json:"customer_reference"`
	ProviderAlias     string `json:"provider_alias"`
	Reason            string `json:"reason"`
}

// Confirm — POST /v1/banking/inbound-settlements. 201 when confirmed now; 200 with the stored record on a retry.
func (h *InboundSettlementHandler) Confirm(w http.ResponseWriter, r *http.Request) {
	var req confirmSettlementBody
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID := middleware.GetTenantID(r.Context())
	if req.TransactionID == "" {
		writeError(w, http.StatusBadRequest, "transaction_id is required")
		return
	}
	legalEntityID, err := h.txns.TransactionLegalEntity(r.Context(), tenantID, req.TransactionID)
	if err != nil {
		h.writeSettlementErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, BANKING_INBOUND_SETTLEMENT_CONFIRM); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	s, created, err := h.settlements.ConfirmInboundSettlement(r.Context(), domain.ConfirmInboundSettlementParams{
		TenantID: tenantID, TransactionID: req.TransactionID, Classification: req.Classification, CustomerReference: req.CustomerReference,
		ProviderAlias: req.ProviderAlias, Reason: req.Reason, ActorPrincipalID: principalID, CorrelationID: r.Header.Get("X-Correlation-ID"),
	})
	if err != nil {
		h.writeSettlementErr(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, s)
}

// Get — GET /v1/banking/inbound-settlements/{id}.
func (h *InboundSettlementHandler) Get(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, id := middleware.GetTenantID(r.Context()), chi.URLParam(r, "id")
	legalEntityID, err := h.settlements.InboundSettlementLegalEntity(r.Context(), tenantID, id)
	if err != nil {
		h.writeSettlementErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, BANKING_INBOUND_SETTLEMENT_READ); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	s, err := h.settlements.GetInboundSettlement(r.Context(), tenantID, id)
	if err != nil {
		h.writeSettlementErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s)
}

type reverseSettlementBody struct {
	Reason            string `json:"reason"`
	EvidenceReference string `json:"evidence_reference"`
}

// Reverse — POST /v1/banking/inbound-settlements/{id}/reverse: the linked compensating record. 201 now; 200 on a retry.
func (h *InboundSettlementHandler) Reverse(w http.ResponseWriter, r *http.Request) {
	var req reverseSettlementBody
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, id := middleware.GetTenantID(r.Context()), chi.URLParam(r, "id")
	legalEntityID, err := h.settlements.InboundSettlementLegalEntity(r.Context(), tenantID, id)
	if err != nil {
		h.writeSettlementErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, BANKING_INBOUND_SETTLEMENT_REVERSE); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	rev, created, err := h.settlements.ReverseInboundSettlement(r.Context(), domain.ReverseInboundSettlementParams{
		TenantID: tenantID, SettlementID: id, Reason: req.Reason, EvidenceReference: req.EvidenceReference,
		ActorPrincipalID: principalID, CorrelationID: r.Header.Get("X-Correlation-ID"),
	})
	if err != nil {
		h.writeSettlementErr(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, rev)
}
