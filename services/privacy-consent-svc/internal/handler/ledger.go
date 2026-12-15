package handler

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"zoiko.io/privacy-consent-svc/internal/domain"
	"zoiko.io/privacy-consent-svc/internal/store"
)

// ListLedger handles GET /privacy/consents/ledger: the tenant's consent ledger, one row
// per subject/purpose, for the Privacy & Consent console. It uses the same read grant
// as GET /privacy/consents and the verified tenant; filters are validated so a typo is
// a 400 and not an empty page that reads as "no consents".
func (h *Handler) ListLedger(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.beginRead(w, r, PrivacyConsentRead); !ok {
		return
	}
	q := r.URL.Query()
	f := domain.LedgerFilter{
		Status:         domain.ConsentStatus(strings.ToUpper(strings.TrimSpace(q.Get("status")))),
		PurposeID:      strings.TrimSpace(q.Get("purpose_id")),
		CaptureChannel: strings.TrimSpace(q.Get("capture_channel")),
	}
	switch f.Status {
	case "", domain.ConsentStatusGranted, domain.ConsentStatusDenied, domain.ConsentStatusWithdrawn,
		domain.ConsentStatusExpired, domain.ConsentStatusInvalidated:
	default:
		writeError(w, http.StatusBadRequest, "status must be GRANTED, DENIED, WITHDRAWN, EXPIRED or INVALIDATED")
		return
	}
	if len(f.PurposeID) > 64 || len(f.CaptureChannel) > 64 {
		writeError(w, http.StatusBadRequest, "purpose_id and capture_channel are too long")
		return
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			writeError(w, http.StatusBadRequest, "limit must be between 1 and 200")
			return
		}
		f.Limit = n
	}
	if c := q.Get("cursor"); c != "" {
		ts, id, err := store.DecodeLedgerCursor(c)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
		f.AfterCreatedAt, f.AfterReceiptID = &ts, id
	}
	page, err := h.store.ListLedger(r.Context(), f)
	if err != nil {
		h.storeFailure(w, "ListLedger", err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// LedgerSummary handles GET /privacy/consents/ledger/summary.
func (h *Handler) LedgerSummary(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.beginRead(w, r, PrivacyConsentRead); !ok {
		return
	}
	sum, err := h.store.SummariseLedger(r.Context(), time.Now().UTC())
	if err != nil {
		h.storeFailure(w, "SummariseLedger", err)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

// ListNoticeVersions handles GET /privacy/notices/versions for the console's Notices tab.
// Same read grant and tenant scope as the ledger; filters are validated.
func (h *Handler) ListNoticeVersions(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.beginRead(w, r, PrivacyConsentRead); !ok {
		return
	}
	q := r.URL.Query()
	f := domain.NoticeVersionFilter{
		Status:   domain.NoticeVersionStatus(strings.ToUpper(strings.TrimSpace(q.Get("status")))),
		Locale:   strings.TrimSpace(q.Get("locale")),
		Audience: strings.TrimSpace(q.Get("audience")),
	}
	switch f.Status {
	case "", domain.NoticeStatusDraft, domain.NoticeStatusApproved, domain.NoticeStatusPublished,
		domain.NoticeStatusSuperseded, domain.NoticeStatusWithdrawn:
	default:
		writeError(w, http.StatusBadRequest, "status must be DRAFT, APPROVED, PUBLISHED, SUPERSEDED or WITHDRAWN")
		return
	}
	if len(f.Locale) > 16 || len(f.Audience) > 64 {
		writeError(w, http.StatusBadRequest, "locale or audience is too long")
		return
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			writeError(w, http.StatusBadRequest, "limit must be between 1 and 200")
			return
		}
		f.Limit = n
	}
	if c := q.Get("cursor"); c != "" {
		ts, id, err := store.DecodeLedgerCursor(c)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
		f.AfterCreatedAt, f.AfterVersionID = &ts, id
	}
	page, err := h.store.ListNoticeVersions(r.Context(), f)
	if err != nil {
		h.storeFailure(w, "ListNoticeVersions", err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}
