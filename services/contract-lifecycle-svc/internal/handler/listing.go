package handler

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
)

var validStatuses = map[domain.ContractStatus]bool{
	domain.ContractStatusDraft: true, domain.ContractStatusReview: true,
	domain.ContractStatusApproved: true, domain.ContractStatusExecuted: true,
	domain.ContractStatusEffective: true, domain.ContractStatusTerminated: true,
	domain.ContractStatusExpired: true, domain.ContractStatusArchived: true,
}

var validSignatureStatuses = map[domain.SignatureStatus]bool{
	domain.SignatureStatusNotRequested: true, domain.SignatureStatusSent: true,
	domain.SignatureStatusPartiallySigned: true, domain.SignatureStatusCompleted: true,
	domain.SignatureStatusDeclined: true, domain.SignatureStatusExpired: true,
	domain.SignatureStatusPendingUnknown: true, domain.SignatureStatusVoided: true,
}

var validContractTypes = map[domain.ContractType]bool{
	domain.ContractTypeVendor: true, domain.ContractTypeEmployment: true,
	domain.ContractTypeNDA: true, domain.ContractTypeMSA: true,
	domain.ContractTypeSLA: true, domain.ContractTypePartnership: true,
	domain.ContractTypeOther: true,
}

// splitCSV splits a comma-separated query value, dropping blanks.
func splitCSV(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.ToUpper(strings.TrimSpace(p)); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// intParam reads a non-negative integer query parameter. ok is false (and a 400
// has been written) when the value is present but not a non-negative integer.
func intParam(w http.ResponseWriter, r *http.Request, name string) (int, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return 0, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		writeCoded(w, http.StatusBadRequest, "invalid_"+name, name+" must be a non-negative integer")
		return 0, false
	}
	return n, true
}

// parseContractFilter reads and validates the list filters. It writes a 400 and
// returns false on any invalid value rather than silently ignoring it.
func parseContractFilter(w http.ResponseWriter, r *http.Request) (domain.ContractFilter, bool) {
	q := r.URL.Query()
	f := domain.ContractFilter{
		LegalEntityID: q.Get("legal_entity_id"),
		Query:         q.Get("q"),
	}
	for _, s := range splitCSV(q.Get("status")) {
		st := domain.ContractStatus(s)
		if !validStatuses[st] {
			writeCoded(w, http.StatusBadRequest, "invalid_status", "unknown status: "+s)
			return f, false
		}
		f.Statuses = append(f.Statuses, st)
	}
	for _, s := range splitCSV(q.Get("signature_status")) {
		st := domain.SignatureStatus(s)
		if !validSignatureStatuses[st] {
			writeCoded(w, http.StatusBadRequest, "invalid_signature_status", "unknown signature_status: "+s)
			return f, false
		}
		f.SignatureStatus = append(f.SignatureStatus, st)
	}
	if t := strings.ToUpper(strings.TrimSpace(q.Get("contract_type"))); t != "" {
		ct := domain.ContractType(t)
		if !validContractTypes[ct] {
			writeCoded(w, http.StatusBadRequest, "invalid_contract_type", "unknown contract_type: "+t)
			return f, false
		}
		f.ContractType = ct
	}
	if j := q.Get("jurisdiction"); j != "" {
		nj, err := domain.NormalizeJurisdiction(j)
		if err != nil {
			writeCoded(w, http.StatusBadRequest, "invalid_jurisdiction", err.Error())
			return f, false
		}
		f.Jurisdiction = nj
	}
	var ok bool
	if f.RenewalWithinDays, ok = intParam(w, r, "renewal_within_days"); !ok {
		return f, false
	}
	if f.Limit, ok = intParam(w, r, "limit"); !ok {
		return f, false
	}
	if f.Offset, ok = intParam(w, r, "offset"); !ok {
		return f, false
	}
	if v := q.Get("has_open_deviations"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			writeCoded(w, http.StatusBadRequest, "invalid_has_open_deviations", "has_open_deviations must be true or false")
			return f, false
		}
		f.HasOpenDeviations = b
	}
	return f, true
}

// ListContracts serves GET /v1/contracts with filters and pagination. "total"
// is the number of contracts matching the filter, not the page size.
func (h *Handler) ListContracts(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	f, ok := parseContractFilter(w, r)
	if !ok {
		return
	}
	contracts, total, err := h.store.ListContracts(r.Context(), f)
	if err != nil {
		h.writeLifecycleErr(w, "failed to list contracts", err)
		return
	}
	if contracts == nil {
		contracts = []domain.Contract{}
	}
	limit := f.Limit
	if limit <= 0 {
		limit = domain.DefaultListLimit
	}
	if limit > domain.MaxListLimit {
		limit = domain.MaxListLimit
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"contracts": contracts,
		"total":     total,
		"limit":     limit,
		"offset":    f.Offset,
	})
}

// ContractSummary serves GET /v1/contracts/summary.
func (h *Handler) ContractSummary(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	days, ok := intParam(w, r, "renewal_window_days")
	if !ok {
		return
	}
	sum, err := h.store.SummarizeContracts(r.Context(), r.URL.Query().Get("legal_entity_id"), days, time.Now())
	if err != nil {
		h.writeLifecycleErr(w, "failed to summarise contracts", err)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}
