package handler

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"zoiko.io/privacy-rights-svc/internal/domain"
	"zoiko.io/privacy-rights-svc/internal/store"
)

// ListRegister handles GET /privacy/rights-requests/register: the tenant's cases,
// filtered and paged, for the Privacy & Consent console. It is authorised with the
// same read grant as the other read routes and scoped to the verified tenant.
//
// Filters are validated against the known vocabularies so a typo is a 400 and not an
// empty page that looks like "no requests".
func (h *Handler) ListRegister(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.begin(w, r, readAction, false); !ok {
		return
	}
	q := r.URL.Query()
	f := domain.RegisterFilter{
		Status:       domain.RequestStatus(strings.ToUpper(strings.TrimSpace(q.Get("status")))),
		RightFamily:  domain.RightFamily(strings.ToUpper(strings.TrimSpace(q.Get("right_family")))),
		Jurisdiction: strings.TrimSpace(q.Get("jurisdiction")),
		OpenOnly:     q.Get("open") == "true",
	}
	switch f.Status {
	case "", domain.StatusReceived, domain.StatusIdentityVerified, domain.StatusInDiscovery, domain.StatusClosed:
	default:
		writeCoded(w, http.StatusBadRequest, domain.ErrCodeValidationFailed, "status must be RECEIVED, IDENTITY_VERIFIED, IN_DISCOVERY or CLOSED")
		return
	}
	if f.RightFamily != "" && !f.RightFamily.Valid() {
		writeCoded(w, http.StatusBadRequest, domain.ErrCodeValidationFailed, "unknown right_family")
		return
	}
	if len(f.Jurisdiction) > 16 {
		writeCoded(w, http.StatusBadRequest, domain.ErrCodeValidationFailed, "jurisdiction is too long")
		return
	}
	switch is := strings.ToUpper(strings.TrimSpace(q.Get("identity_state"))); is {
	case "", "VERIFIED", "UNVERIFIED":
		f.IdentityState = is
	default:
		writeCoded(w, http.StatusBadRequest, domain.ErrCodeValidationFailed, "identity_state must be VERIFIED or UNVERIFIED")
		return
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			writeCoded(w, http.StatusBadRequest, domain.ErrCodeValidationFailed, "limit must be between 1 and 200")
			return
		}
		f.Limit = n
	}
	if c := q.Get("cursor"); c != "" {
		ts, id, err := store.DecodeRegisterCursor(c)
		if err != nil {
			writeCoded(w, http.StatusBadRequest, domain.ErrCodeValidationFailed, "invalid cursor")
			return
		}
		f.AfterCreatedAt, f.AfterRequestID = &ts, id
	}
	page, err := h.store.ListRegister(r.Context(), f)
	if err != nil {
		h.writeStoreError(w, "ListRegister", err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// RegisterSummary handles GET /privacy/rights-requests/summary.
func (h *Handler) RegisterSummary(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.begin(w, r, readAction, false); !ok {
		return
	}
	sum, err := h.store.SummariseRegister(r.Context(), time.Now().UTC())
	if err != nil {
		h.writeStoreError(w, "SummariseRegister", err)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}
