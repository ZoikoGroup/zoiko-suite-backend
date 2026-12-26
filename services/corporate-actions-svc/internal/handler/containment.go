package handler

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"zoiko.io/corporate-actions-svc/internal/authz"
	"zoiko.io/corporate-actions-svc/internal/containment"
)

// WithContainment wires Round 2 Q13 emergency containment. The store is both the guard the contained commands
// (acknowledge, acknowledgement-reviews, resolve of a share filing) consult and the backend of /v1/containment-switches. Without it every contained
// command is refused 503 containment_unavailable: a missing configuration is never read as "not contained".
func (h *Handler) WithContainment(s *containment.Store) *Handler {
	h.contain = &containment.API{
		Backend: s,
		Authorize: func(ctx context.Context, principalID, legalEntityID, action string) error {
			err := h.authz.CheckAllowed(ctx, principalID, legalEntityID, action)
			if errors.Is(err, authz.ErrAuthorizationDenied) {
				return containment.ErrDenied
			}
			return err
		},
	}
	// L21 tenant-wide containment: same store, own routes and actions. The scope passed to authorization is the tenant id.
	h.tenantContain = &containment.TenantAPI{
		Backend: s,
		Authorize: func(ctx context.Context, principalID, tenantID, action string) error {
			err := h.authz.CheckAllowed(ctx, principalID, tenantID, action)
			if errors.Is(err, authz.ErrAuthorizationDenied) {
				return containment.ErrDenied
			}
			return err
		},
	}
	h.guard = s
	return h
}

// WithContainmentGuard replaces the guard only (tests).
func (h *Handler) WithContainmentGuard(g containment.Guard) *Handler {
	h.guard = g
	return h
}

// RegisterContainmentRoutes mounts /v1/containment-switches and /v1/tenant-containment.
func RegisterContainmentRoutes(r chi.Router, h *Handler) {
	containment.Routes(r, h.contain)
	containment.TenantRoutes(r, h.tenantContain)
}

// contained refuses the command (423 containment_active, or 503 containment_unavailable when the switch table cannot be
// read) and reports whether it did. Called after authorization and before any of the command's own checks.
func (h *Handler) contained(w http.ResponseWriter, r *http.Request, legalEntityID string, class containment.CommandClass) bool {
	return containment.Refuse(w, r.Context(), h.guard, legalEntityID, class)
}
