package handler

// BR-02c: reconciling items (ZS-CONTROL-001 §10/§14/§20). Every command is
// authorized against the legal entity of the run or item it acts on (never a
// caller-supplied entity), and every read requires BANKREC_READ.

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

const (
	actionReconcilingDeclare = "BANKREC_RECONCILING_ITEM_DECLARE"
	actionReconcilingDecide  = "BANKREC_RECONCILING_ITEM_APPROVE"
)

// POST /v1/reconciliation-runs/{run_id}/reconciling-items
func (h *Handler) DeclareReconcilingItem(w http.ResponseWriter, r *http.Request) {
	var req domain.DeclareReconcilingItemRequest
	if !decodeBody(w, r, &req) {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if strings.TrimSpace(req.BookRecordID) == "" || strings.TrimSpace(req.CorrelationID) == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "book_record_id and correlation_id are required")
		return
	}
	run, err := h.store.GetRun(r.Context(), tenantID, chi.URLParam(r, "run_id"))
	if err != nil {
		h.writeReconcilingErr(w, "DeclareReconcilingItem/GetRun", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionReconcilingDeclare); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	item, created, err := h.store.DeclareReconcilingItem(r.Context(), tenantID, run.RunID, principalID, req)
	if err != nil {
		h.writeReconcilingErr(w, "DeclareReconcilingItem", err)
		return
	}
	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	writeJSON(w, status, item)
}

// POST /v1/reconciling-items/{id}/approve
func (h *Handler) ApproveReconcilingItem(w http.ResponseWriter, r *http.Request) {
	h.decideReconcilingItem(w, r, true)
}

// POST /v1/reconciling-items/{id}/reject (reason required)
func (h *Handler) RejectReconcilingItem(w http.ResponseWriter, r *http.Request) {
	h.decideReconcilingItem(w, r, false)
}

func (h *Handler) decideReconcilingItem(w http.ResponseWriter, r *http.Request, approve bool) {
	var req domain.DecideReconcilingItemRequest
	if r.ContentLength != 0 && !decodeBody(w, r, &req) {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !approve && strings.TrimSpace(req.Reason) == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "reason is required to reject a reconciling item")
		return
	}
	existing, err := h.store.GetReconcilingItem(r.Context(), tenantID, chi.URLParam(r, "id"))
	if err != nil {
		h.writeReconcilingErr(w, "DecideReconcilingItem/Get", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionReconcilingDecide); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	item, err := h.store.DecideReconcilingItem(r.Context(), tenantID, existing.ReconcilingItemID, principalID, approve, req.Reason)
	if err != nil {
		h.writeReconcilingErr(w, "DecideReconcilingItem", err)
		return
	}
	setETag(w, int64(item.Version))
	writeJSON(w, http.StatusOK, item)
}

// GET /v1/reconciling-items/{id}
func (h *Handler) GetReconcilingItem(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	item, err := h.store.GetReconcilingItem(r.Context(), tenantID, chi.URLParam(r, "id"))
	if err != nil {
		h.writeReconcilingErr(w, "GetReconcilingItem", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, item.LegalEntityID, actionRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	setETag(w, int64(item.Version))
	writeJSON(w, http.StatusOK, item)
}

// GET /v1/reconciliation-runs/{run_id}/reconciling-items
func (h *Handler) ListRunReconcilingItems(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	run, err := h.store.GetRun(r.Context(), tenantID, chi.URLParam(r, "run_id"))
	if err != nil {
		h.writeReconcilingErr(w, "ListRunReconcilingItems/GetRun", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	h.listReconcilingItems(w, r, tenantID, domain.ReconcilingItemFilter{RunID: run.RunID})
}

// GET /v1/reconciling-items?legal_entity_id=&bank_account_id=&status=&limit=
// The outstanding items of a bank account, with their derived aging.
func (h *Handler) ListBankAccountReconcilingItems(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	legalEntityID, bankAccountID := q.Get("legal_entity_id"), q.Get("bank_account_id")
	if legalEntityID == "" || bankAccountID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id and bank_account_id are required")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	f := domain.ReconcilingItemFilter{LegalEntityID: legalEntityID, BankAccountID: bankAccountID}
	switch st := domain.ReconcilingItemStatus(q.Get("status")); st {
	case "", domain.ReconcilingItemPendingApproval, domain.ReconcilingItemApproved,
		domain.ReconcilingItemRejected, domain.ReconcilingItemCleared:
		f.Status = st
	default:
		writeError(w, http.StatusBadRequest, "invalid_field", "status must be PENDING_APPROVAL, APPROVED, REJECTED or CLEARED")
		return
	}
	h.listReconcilingItems(w, r, tenantID, f)
}

func (h *Handler) listReconcilingItems(w http.ResponseWriter, r *http.Request, tenantID string, f domain.ReconcilingItemFilter) {
	limit, err := parseLimit(r.URL.Query().Get("limit"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_field", err.Error())
		return
	}
	f.Limit = limit
	items, err := h.store.ListReconcilingItems(r.Context(), tenantID, f)
	if err != nil {
		h.writeReconcilingErr(w, "ListReconcilingItems", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"reconciling_items": items})
}

func (h *Handler) writeReconcilingErr(w http.ResponseWriter, op string, err error) {
	switch {
	case errors.Is(err, domain.ErrRunNotFound):
		writeError(w, http.StatusNotFound, "run_not_found", "")
	case errors.Is(err, domain.ErrReconcilingItemNotFound):
		writeError(w, http.StatusNotFound, "reconciling_item_not_found", "")
	case errors.Is(err, domain.ErrReconcilingItemInvalid):
		writeError(w, http.StatusBadRequest, "invalid_reconciling_item", err.Error())
	case errors.Is(err, domain.ErrReconcilingItemNotUnresolved):
		writeError(w, http.StatusUnprocessableEntity, "not_an_unresolved_book_item", err.Error())
	case errors.Is(err, domain.ErrReconcilingItemExists):
		writeError(w, http.StatusConflict, "reconciling_item_exists", err.Error())
	case errors.Is(err, domain.ErrReconcilingItemJournalInUse):
		writeError(w, http.StatusConflict, "journal_already_accounted_for", err.Error())
	case errors.Is(err, domain.ErrReconcilingItemSelfApproval):
		writeError(w, http.StatusConflict, "self_approval_forbidden", err.Error())
	case errors.Is(err, domain.ErrReconcilingItemInvalidTransition):
		writeError(w, http.StatusConflict, "reconciling_item_invalid_transition", err.Error())
	case errors.Is(err, domain.ErrReconcilingItemRunClosed):
		writeError(w, http.StatusConflict, "run_closed", err.Error())
	case errors.Is(err, domain.ErrRunPopulationNotFrozen):
		writeError(w, http.StatusConflict, "population_not_frozen", err.Error())
	case errors.Is(err, domain.ErrBookPopulationRequired):
		writeError(w, http.StatusConflict, "book_population_required", err.Error())
	default:
		h.writeStoreErr(w, op, err)
	}
}
