package handler

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"go.uber.org/zap"

	"zoiko.io/purchase-request-svc/internal/domain"
	"zoiko.io/purchase-request-svc/internal/purchaseorder"
	"zoiko.io/purchase-request-svc/internal/spendcontrols"
)

// ValidateRequest serves POST /v1/purchase-requests/{id}/validate: a dry run of
// "could this draft be submitted now". It reads the draft, asks the budget
// authority what it WOULD decide, and reports how approval would be routed. It
// changes nothing: no status, no budget consumption, no event, no history row.
//
// Only a DRAFT is validated; anything later has already been decided and its
// recorded decision is on the request itself.
func (h *Handler) ValidateRequest(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	pr, ok := h.loadForRead(w, r)
	if !ok {
		return
	}
	if pr.Status != domain.RequestStatusDraft {
		h.writeDomainErr(w, "ValidateRequest", domain.ErrInvalidTransition)
		return
	}

	res := domain.ValidationResult{
		RequestID: pr.RequestID, Version: pr.Version, Status: pr.Status, EvaluatedAt: h.now(),
		Checks: []domain.ValidationCheck{}, Budget: []domain.BudgetPreview{},
		ControlledCats: append([]string{}, h.cfg.ControlledCategories...),
	}
	above := h.aboveThreshold(pr)
	res.Approval = domain.ApprovalPreview{
		ApprovalThreshold: h.cfg.ApprovalThreshold, AboveThreshold: above,
		IndependentApproverNeeded: above, MakerChecker: h.cfg.MakerChecker,
	}

	if len(pr.Lines) == 0 {
		res.Checks = append(res.Checks, domain.ValidationCheck{Code: "LINES", Status: domain.CheckFail, Detail: "at least one line is required"})
	} else {
		res.Checks = append(res.Checks, domain.ValidationCheck{Code: "LINES", Status: domain.CheckPass, Detail: fmt.Sprintf("%d line(s)", len(pr.Lines))})
	}
	if firstNonEmpty(pr.PreferredSupplierRef, firstLineSupplier(pr)) == "" {
		res.Checks = append(res.Checks, domain.ValidationCheck{Code: "SUPPLIER_REFERENCE", Status: domain.CheckWarn,
			Detail: "no supplier is named; one must be supplied when the approved request is converted to a purchase order"})
	} else {
		res.Checks = append(res.Checks, domain.ValidationCheck{Code: "SUPPLIER_REFERENCE", Status: domain.CheckPass})
	}

	res.Budget = h.previewBudget(r, principal, pr)
	budgetStatus, budgetDetail := summariseBudget(res.Budget)
	res.Checks = append(res.Checks, domain.ValidationCheck{Code: "BUDGET", Status: budgetStatus, Detail: budgetDetail})

	res.ReadyToSubmit = true
	for _, c := range res.Checks {
		if c.Status == domain.CheckFail || c.Status == domain.CheckUnavailable {
			res.ReadyToSubmit = false
		}
	}
	writeJSON(w, http.StatusOK, res)
}

// previewBudget asks the budget authority about each controlled category,
// grouped exactly as submit groups them. A category that is not controlled is
// not asked about; an authority that cannot answer is reported UNAVAILABLE and
// never as a pass.
func (h *Handler) previewBudget(r *http.Request, principal string, pr *domain.PurchaseRequest) []domain.BudgetPreview {
	byCat := map[string]float64{}
	order := []string{}
	for _, l := range pr.Lines {
		if !h.controlled(l.Category) {
			continue
		}
		key := strings.ToUpper(l.Category)
		if _, seen := byCat[key]; !seen {
			order = append(order, key)
		}
		byCat[key] += l.Amount
	}
	out := make([]domain.BudgetPreview, 0, len(order))
	for _, cat := range order {
		amount := domain.Round2(byCat[cat])
		bp := domain.BudgetPreview{Category: cat, Amount: amount, CurrencyCode: pr.CurrencyCode}
		if h.spend == nil {
			bp.Status, bp.Detail = domain.CheckUnavailable, "no budget service is configured"
			out = append(out, bp)
			continue
		}
		got, err := h.spend.Preview(r.Context(), spendcontrols.CheckInput{
			TenantID: pr.TenantID, PrincipalID: principal, LegalEntityID: pr.LegalEntityID,
			Category: cat, CurrencyCode: pr.CurrencyCode, Amount: amount,
			CorrelationID: r.Header.Get("X-Correlation-ID"), SourceReference: pr.RequestID,
		})
		var refused *spendcontrols.ErrRefused
		switch {
		case errors.As(err, &refused):
			bp.Status, bp.Detail = domain.CheckFail, "the budget policy refused to evaluate this request: "+refused.Code
		case err != nil:
			h.log.Warn("budget preview unavailable", zap.String("request_id", pr.RequestID), zap.String("category", cat), zap.Error(err))
			bp.Status, bp.Detail = domain.CheckUnavailable, "the budget service could not be reached"
		default:
			bp.Outcome, bp.Basis = got.Outcome, got.Basis
			bp.SpendPolicyID, bp.ThresholdAmount = got.SpendPolicyID, got.ThresholdAmount
			bp.PriorConsumption, bp.ProjectedTotal = got.PriorConsumption, got.ProjectedTotal
			if got.Outcome == "ALLOWED" {
				bp.Status = domain.CheckPass
			} else {
				bp.Status = domain.CheckFail
			}
		}
		out = append(out, bp)
	}
	return out
}

// summariseBudget folds the per-category previews into the single BUDGET check.
// FAIL outranks UNAVAILABLE, which outranks PASS.
func summariseBudget(b []domain.BudgetPreview) (domain.CheckStatus, string) {
	if len(b) == 0 {
		return domain.CheckNotRequired, "no controlled category on this requisition"
	}
	status := domain.CheckPass
	var failed, unavailable []string
	for _, p := range b {
		switch p.Status {
		case domain.CheckFail:
			failed = append(failed, p.Category)
		case domain.CheckUnavailable:
			unavailable = append(unavailable, p.Category)
		}
	}
	switch {
	case len(failed) > 0:
		return domain.CheckFail, "would be refused: " + strings.Join(failed, ", ")
	case len(unavailable) > 0:
		return domain.CheckUnavailable, "could not be checked: " + strings.Join(unavailable, ", ")
	}
	return status, ""
}

// ── purchase-order state for the register ────────────────────────────────────

// requestWithPO is a requisition plus where its purchase order stands.
type requestWithPO struct {
	domain.PurchaseRequest
	PO domain.POState `json:"po_state"`
}

// attachPOState adds po_state to each row of a page, with one call to
// purchase-order-svc, which owns purchase orders. Only requisitions that can
// have an order (APPROVED, CONVERTED) are looked up; the rest are NOT_ISSUED.
// A source that cannot answer yields UNAVAILABLE (or RESTRICTED when the caller
// may not read purchase orders), never NOT_ISSUED.
func (h *Handler) attachPOState(r *http.Request, tenantID string, list []domain.PurchaseRequest) []requestWithPO {
	out := make([]requestWithPO, len(list))
	var ids []string
	for i, pr := range list {
		out[i] = requestWithPO{PurchaseRequest: pr, PO: domain.POState{State: domain.POStateNotIssued}}
		if pr.Status == domain.RequestStatusApproved || pr.Status == domain.RequestStatusConverted {
			ids = append(ids, pr.RequestID)
		}
	}
	if len(ids) == 0 {
		return out
	}
	mark := func(state string) {
		for i := range out {
			if out[i].Status == domain.RequestStatusApproved || out[i].Status == domain.RequestStatusConverted {
				out[i].PO = domain.POState{State: state}
			}
		}
	}
	if h.po == nil {
		mark(domain.POStateUnavailable)
		return out
	}
	states, err := h.po.StatesByRequest(r.Context(), purchaseorder.StatesInput{
		TenantID: tenantID, PrincipalID: r.Header.Get("X-Principal-Id"), RequestIDs: ids,
	})
	switch {
	case errors.Is(err, purchaseorder.ErrForbidden):
		mark(domain.POStateRestricted)
	case err != nil:
		h.log.Warn("purchase order state unavailable", zap.Error(err))
		mark(domain.POStateUnavailable)
	default:
		for i := range out {
			if st, ok := states[out[i].RequestID]; ok {
				id, no := st.PurchaseOrderID, st.PONumber
				out[i].PO = domain.POState{State: st.Status, PurchaseOrderID: &id, PONumber: &no}
			}
		}
	}
	return out
}
