package handler

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"zoiko.io/bank-reconciliation-svc/internal/store"
)

// CTO directive D7: legal holds on the idempotency archive, the archive's integrity check and the retention figures, behind
// BANKREC_IDEMPOTENCY_ADMIN (default off). These never delete anything: a hold only stops archival, and its release is recorded.
// All are tenant-scoped and need the BANKREC_IDEMPOTENCY_ADMIN permission on the named legal entity.
const actionIdempotencyAdmin = "BANKREC_IDEMPOTENCY_ADMIN"

// IdempotencyAdminStore is the store surface of the admin routes (PgStore implements it).
type IdempotencyAdminStore interface {
	PlaceLegalHold(ctx context.Context, tenantID, routeTemplate, reason, principalID string) (string, error)
	ReleaseLegalHold(ctx context.Context, tenantID, holdID, principalID string) error
	VerifyCommandArchive(ctx context.Context, tenantID string, limit int) ([]string, error)
	IdempotencyStats(ctx context.Context, tenantID string) (*store.IdempotencyStats, error)
}

// WithIdempotencyAdmin turns the routes on.
func (h *Handler) WithIdempotencyAdmin(s IdempotencyAdminStore) *Handler {
	h.idemAdmin = s
	return h
}

func registerIdempotencyAdminRoutes(r chi.Router, h *Handler) {
	r.Route("/v1/idempotency-admin", func(r chi.Router) {
		r.Post("/legal-holds", h.idempotent(h.PlaceIdempotencyHold))
		r.Post("/legal-holds/{hold_id}/release", h.idempotent(h.ReleaseIdempotencyHold))
		r.Get("/stats", h.GetIdempotencyStats)
		r.Get("/archive-verification", h.VerifyIdempotencyArchive)
	})
}

// adminGuard returns the tenant and principal after the feature, scope and permission checks.
func (h *Handler) adminGuard(w http.ResponseWriter, r *http.Request, legalEntityID string) (tenantID, principalID string, ok bool) {
	if h.idemAdmin == nil {
		writeError(w, http.StatusNotFound, "idempotency_admin_not_enabled", "the idempotency administration routes are not enabled")
		return "", "", false
	}
	if tenantID, ok = h.requireTenant(w, r); !ok {
		return "", "", false
	}
	if principalID, ok = h.requirePrincipal(w, r); !ok {
		return "", "", false
	}
	if strings.TrimSpace(legalEntityID) == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id is required")
		return "", "", false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionIdempotencyAdmin); err != nil {
		h.writeAuthzErr(w, err)
		return "", "", false
	}
	return tenantID, principalID, true
}

type placeHoldRequest struct {
	LegalEntityID string `json:"legal_entity_id"`
	RouteTemplate string `json:"route_template,omitempty"`
	Reason        string `json:"reason"`
}

// POST /v1/idempotency-admin/legal-holds: stop archival of the tenant's claims (all routes, or one route template).
func (h *Handler) PlaceIdempotencyHold(w http.ResponseWriter, r *http.Request) {
	var req placeHoldRequest
	if !decodeBody(w, r, &req) {
		return
	}
	tenantID, principalID, ok := h.adminGuard(w, r, req.LegalEntityID)
	if !ok {
		return
	}
	id, err := h.idemAdmin.PlaceLegalHold(r.Context(), tenantID, strings.TrimSpace(req.RouteTemplate), req.Reason, principalID)
	if err != nil {
		if errors.Is(err, store.ErrLegalHoldReasonRequired) {
			writeError(w, http.StatusBadRequest, "reason_required", err.Error())
			return
		}
		h.writeStoreErr(w, "PlaceIdempotencyHold", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"hold_id": id})
}

type releaseHoldRequest struct {
	LegalEntityID string `json:"legal_entity_id"`
}

// POST /v1/idempotency-admin/legal-holds/{hold_id}/release: records the release; the hold row stays as evidence.
func (h *Handler) ReleaseIdempotencyHold(w http.ResponseWriter, r *http.Request) {
	var req releaseHoldRequest
	if !decodeBody(w, r, &req) {
		return
	}
	tenantID, principalID, ok := h.adminGuard(w, r, req.LegalEntityID)
	if !ok {
		return
	}
	if err := h.idemAdmin.ReleaseLegalHold(r.Context(), tenantID, chi.URLParam(r, "hold_id"), principalID); err != nil {
		if errors.Is(err, store.ErrLegalHoldNotFound) {
			writeError(w, http.StatusNotFound, "legal_hold_not_found", err.Error())
			return
		}
		h.writeStoreErr(w, "ReleaseIdempotencyHold", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"hold_id": chi.URLParam(r, "hold_id"), "status": "RELEASED"})
}

type idempotencyStatsResponse struct {
	HotClaims          int64      `json:"hot_claims"`
	ArchivedClaims     int64      `json:"archived_claims"`
	OldestUnarchived   *time.Time `json:"oldest_unarchived_completed_at,omitempty"`
	UnfinishedClaims   int64      `json:"unfinished_claims"`
	ActiveLegalHolds   int64      `json:"active_legal_holds"`
	HotResultBytes     int64      `json:"hot_result_bytes"`
	ArchivedResultSize int64      `json:"archived_result_bytes"`
}

// GET /v1/idempotency-admin/stats?legal_entity_id=: claim counts, archive lag, unfinished claims (must stay zero), holds, storage.
func (h *Handler) GetIdempotencyStats(w http.ResponseWriter, r *http.Request) {
	tenantID, _, ok := h.adminGuard(w, r, r.URL.Query().Get("legal_entity_id"))
	if !ok {
		return
	}
	st, err := h.idemAdmin.IdempotencyStats(r.Context(), tenantID)
	if err != nil {
		h.writeStoreErr(w, "GetIdempotencyStats", err)
		return
	}
	writeJSON(w, http.StatusOK, idempotencyStatsResponse{st.HotClaims, st.ArchivedClaims, st.OldestUnarchived, st.UnfinishedClaims,
		st.ActiveLegalHolds, st.HotResultBytes, st.ArchivedResultSize})
}

// GET /v1/idempotency-admin/archive-verification?legal_entity_id=&limit=: the keys whose archived tombstone differs from the hot
// claim. An empty list is clean; a purge of hot claims may never be approved while it is not.
func (h *Handler) VerifyIdempotencyArchive(w http.ResponseWriter, r *http.Request) {
	tenantID, _, ok := h.adminGuard(w, r, r.URL.Query().Get("legal_entity_id"))
	if !ok {
		return
	}
	limit := 1000
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || n > 10000 {
			writeError(w, http.StatusBadRequest, "invalid_field", "limit must be 1 to 10000")
			return
		}
		limit = n
	}
	diffs, err := h.idemAdmin.VerifyCommandArchive(r.Context(), tenantID, limit)
	if err != nil {
		h.writeStoreErr(w, "VerifyIdempotencyArchive", err)
		return
	}
	if diffs == nil {
		diffs = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"clean": len(diffs) == 0, "differences": diffs, "checked_up_to": limit})
}
