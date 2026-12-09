package handler

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"zoiko.io/purchase-request-svc/internal/domain"
)

var validBudgetDecisions = map[string]bool{
	string(domain.BudgetNotChecked): true, string(domain.BudgetNotRequired): true,
	string(domain.BudgetAllowed): true, string(domain.BudgetBlocked): true,
}

func nonNegInt(w http.ResponseWriter, r *http.Request, name string) (int, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return 0, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		writeError(w, http.StatusBadRequest, "invalid_field", name+" must be a non-negative integer")
		return 0, false
	}
	return n, true
}

// readScope validates the common tenant/entity query parameters and authorizes
// the read, as the list route always has. It returns the verified tenant and the
// optional legal entity.
func (h *Handler) readScope(w http.ResponseWriter, r *http.Request) (tenantID, legalEntityID string, ok bool) {
	tenantID, ok = h.requireTenant(w, r)
	if !ok {
		return "", "", false
	}
	q := r.URL.Query()
	if claimed := q.Get("tenant_id"); claimed != "" && claimed != tenantID {
		writeError(w, http.StatusForbidden, "tenant_scope_mismatch", domain.ErrTenantScopeMismatch.Error())
		return "", "", false
	}
	// legal_entity_id is compared as `legal_entity_id::text = $n`, so a
	// malformed value would silently match nothing. Refused here instead.
	legalEntityID = q.Get("legal_entity_id")
	if legalEntityID != "" && !isUUID(legalEntityID) {
		writeError(w, http.StatusBadRequest, "invalid_field", "legal_entity_id must be a UUID")
		return "", "", false
	}
	scope := legalEntityID
	if scope == "" {
		scope = tenantID
	}
	if !h.authorizeRead(w, r, scope) {
		return "", "", false
	}
	return tenantID, legalEntityID, true
}

// includesPOState reports whether ?include= asks for po_state (comma-separated).
func includesPOState(include string) bool {
	for _, p := range strings.Split(include, ",") {
		if strings.EqualFold(strings.TrimSpace(p), "po_state") {
			return true
		}
	}
	return false
}

// ListRequests returns the caller's own tenant's register as a JSON array.
//
// The scope comes from the verified X-Tenant-Id header. It used to come from
// ?tenant_id=, which the store both filtered on AND set app.tenant_id from — so
// `?tenant_id=<any-uuid>` returned that tenant's entire register.
//
// Filters: status (comma-separated), budget_decision, requested_by, q. Paging is
// opt-in: with no limit every match is returned. include=po_state adds each
// row's purchase-order position (see attachPOState). The number of matches is always
// in the X-Total-Count header, so a paged client knows how many there are.
func (h *Handler) ListRequests(w http.ResponseWriter, r *http.Request) {
	tenantID, legalEntityID, ok := h.readScope(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	filter := domain.ListRequestsFilter{
		TenantID: tenantID, LegalEntityID: legalEntityID,
		RequestedBy: q.Get("requested_by"), Query: q.Get("q"),
	}
	for _, s := range strings.Split(q.Get("status"), ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		if !domain.ValidRequestStatus(s) {
			writeError(w, http.StatusBadRequest, "invalid_field", "status is not a recognised purchase request status")
			return
		}
		filter.Statuses = append(filter.Statuses, s)
	}
	if bd := strings.ToUpper(strings.TrimSpace(q.Get("budget_decision"))); bd != "" {
		if !validBudgetDecisions[bd] {
			writeError(w, http.StatusBadRequest, "invalid_field", "budget_decision must be NOT_CHECKED, NOT_REQUIRED, ALLOWED or BLOCKED")
			return
		}
		filter.BudgetDecision = bd
	}
	var okInt bool
	if filter.Limit, okInt = nonNegInt(w, r, "limit"); !okInt {
		return
	}
	if filter.Offset, okInt = nonNegInt(w, r, "offset"); !okInt {
		return
	}

	list, total, err := h.store.ListRequestsPage(r.Context(), filter)
	if err != nil {
		if errors.Is(err, domain.ErrInvalidIdentifier) {
			writeError(w, http.StatusBadRequest, "invalid_field", "tenant scope must be a UUID")
			return
		}
		h.writeStoreErr(w, "ListRequests", err)
		return
	}
	if list == nil {
		list = []domain.PurchaseRequest{}
	}
	w.Header().Set("X-Total-Count", strconv.Itoa(total))
	if includesPOState(q.Get("include")) {
		writeJSON(w, http.StatusOK, h.attachPOState(r, tenantID, list))
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// RequestsSummary serves GET /v1/purchase-requests/summary: counts for the
// Purchase Requests tiles. It authorizes like the list.
func (h *Handler) RequestsSummary(w http.ResponseWriter, r *http.Request) {
	tenantID, legalEntityID, ok := h.readScope(w, r)
	if !ok {
		return
	}
	days, ok := nonNegInt(w, r, "expiry_window_days")
	if !ok {
		return
	}
	sum, err := h.store.SummarizeRequests(r.Context(), tenantID, legalEntityID, h.cfg.ApprovalThreshold, days, time.Now())
	if err != nil {
		if errors.Is(err, domain.ErrInvalidIdentifier) {
			writeError(w, http.StatusBadRequest, "invalid_field", "tenant scope must be a UUID")
			return
		}
		h.writeStoreErr(w, "SummarizeRequests", err)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}
