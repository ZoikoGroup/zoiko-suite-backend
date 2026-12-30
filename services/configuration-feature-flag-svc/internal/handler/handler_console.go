package handler

// Console reads (CFG-FE-1, 29 Dec 2026): list routes for everything the
// governed surface records, so an operator can see what exists instead of
// travelling by id. All are GETs that never write.
//
// Visibility is the caller's own tenant plus the environment-wide rows. The
// governed lists — change sets, emergency changes, attestations and drift —
// follow the single-record reads they extend (GET /v1/config/changes/{id}):
// tenant rows need CONFIGURATION_WRITE, environment-wide rows
// CONFIGURATION_GLOBAL_WRITE, and a caller holding neither is refused. The
// other lists (definitions, kill switches, release plans, retirements,
// overrides, summary) read like GET /v1/flags: no action grant, tenant-scoped
// by the verified header.

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/configuration-feature-flag-svc/internal/authz"
	"zoiko.io/configuration-feature-flag-svc/internal/domain"
	"zoiko.io/configuration-feature-flag-svc/internal/store"
	"zoiko.io/configuration-feature-flag-svc/internal/telemetry"
)

// ConsoleReader is the read side behind the console lists.
type ConsoleReader interface {
	ListDefinitions(ctx context.Context, f store.ConsoleFilter) ([]*store.DefinitionListItem, error)
	ListChanges(ctx context.Context, f store.ConsoleFilter) ([]*domain.ConfigChange, error)
	ListEmergencyChanges(ctx context.Context, f store.ConsoleFilter) ([]*domain.EmergencyChange, error)
	ListKillSwitches(ctx context.Context, f store.ConsoleFilter) ([]*domain.KillSwitch, error)
	ListReleasePlans(ctx context.Context, f store.ConsoleFilter) ([]*domain.ReleasePlan, error)
	ListFlagRetirements(ctx context.Context, f store.ConsoleFilter) ([]*domain.FlagRetirement, error)
	ListLayerOverrides(ctx context.Context, f store.ConsoleFilter) ([]*store.LayerOverride, error)
	ListAttestations(ctx context.Context, f store.ConsoleFilter) ([]*domain.RuntimeAttestation, error)
	ListDrift(ctx context.Context, f store.ConsoleFilter) ([]*domain.DriftEvent, error)
	Summary(ctx context.Context, callerTenantID string) (*store.ConsoleSummary, error)
}

// WithConsoleReads wires the console list routes. Without it they answer 503.
func (h *Handler) WithConsoleReads(reader ConsoleReader) *Handler {
	h.console = reader
	return h
}

func registerConsoleRoutes(r chi.Router, h *Handler) {
	r.Get("/v1/config/summary", h.consoleSummary)
	r.Get("/v1/config/definitions", h.consoleList(false, func(ctx context.Context, f store.ConsoleFilter) (any, error) {
		return h.console.ListDefinitions(ctx, f)
	}))
	r.Get("/v1/config/changes", h.consoleList(true, func(ctx context.Context, f store.ConsoleFilter) (any, error) {
		return h.console.ListChanges(ctx, f)
	}))
	r.Get("/v1/config/overrides", h.consoleList(false, func(ctx context.Context, f store.ConsoleFilter) (any, error) {
		return h.console.ListLayerOverrides(ctx, f)
	}))
	r.Get("/v1/emergency-changes", h.consoleList(true, func(ctx context.Context, f store.ConsoleFilter) (any, error) {
		return h.console.ListEmergencyChanges(ctx, f)
	}))
	r.Get("/v1/kill-switches", h.consoleList(false, func(ctx context.Context, f store.ConsoleFilter) (any, error) {
		return h.console.ListKillSwitches(ctx, f)
	}))
	r.Get("/v1/release-plans", h.consoleList(false, func(ctx context.Context, f store.ConsoleFilter) (any, error) {
		return h.console.ListReleasePlans(ctx, f)
	}))
	r.Get("/v1/flag-retirements", h.consoleList(false, func(ctx context.Context, f store.ConsoleFilter) (any, error) {
		return h.console.ListFlagRetirements(ctx, f)
	}))
	r.Get("/v1/runtime/attestations", h.consoleList(true, func(ctx context.Context, f store.ConsoleFilter) (any, error) {
		return h.console.ListAttestations(ctx, f)
	}))
	r.Get("/v1/runtime/drift", h.consoleList(true, func(ctx context.Context, f store.ConsoleFilter) (any, error) {
		return h.console.ListDrift(ctx, f)
	}))
}

// consoleFilter reads the shared query parameters. ok=false means a 400 was
// written.
func (h *Handler) consoleFilter(w http.ResponseWriter, r *http.Request, tenant string) (store.ConsoleFilter, bool) {
	q := r.URL.Query()
	f := store.ConsoleFilter{
		CallerTenantID: tenant, IncludeTenant: true, IncludeGlobal: true,
		Status: strings.TrimSpace(q.Get("status")), Environment: strings.TrimSpace(q.Get("environment")),
		Key: strings.TrimSpace(q.Get("key")), Query: strings.TrimSpace(q.Get("q")),
		ActiveOnly: q.Get("active") == "true",
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			writeError(w, r, http.StatusBadRequest, "invalid_limit", "limit must be an integer from 1 to 500")
			return f, false
		}
		f.Limit = n
	}
	return f, true
}

// consoleVisibility decides which halves of the caller's view a governed list
// may return. ok=false means a 403 or 503 was written.
func (h *Handler) consoleVisibility(w http.ResponseWriter, r *http.Request, principal string, f *store.ConsoleFilter) bool {
	allowed := func(action string) (bool, error) {
		err := h.authz.CheckAllowed(r.Context(), principal, h.authzPlatformScopeID, action)
		switch {
		case err == nil:
			h.metrics.AuthZDecisions.WithLabelValues(action, telemetry.AuthZGranted).Inc()
			return true, nil
		case errors.Is(err, authz.ErrDenied):
			h.metrics.AuthZDecisions.WithLabelValues(action, telemetry.AuthZDenied).Inc()
			return false, nil
		default:
			h.metrics.AuthZDecisions.WithLabelValues(action, telemetry.AuthZUnavailable).Inc()
			return false, err
		}
	}
	tenantOK, err := allowed(telemetry.ActionConfigWrite)
	if err == nil {
		f.IncludeGlobal, err = allowed(telemetry.ActionConfigGlobalWrite)
	}
	if err != nil {
		h.log.Error("console read: authorization unavailable — failing closed", zap.Error(err))
		writeError(w, r, http.StatusServiceUnavailable, "authz_unavailable", "")
		return false
	}
	f.IncludeTenant = tenantOK
	if !f.IncludeTenant && !f.IncludeGlobal {
		writeError(w, r, http.StatusForbidden, "authorization_denied",
			"the caller holds no grant for "+telemetry.ActionConfigWrite+" or "+telemetry.ActionConfigGlobalWrite)
		return false
	}
	return true
}

func (h *Handler) consoleList(governed bool, read func(context.Context, store.ConsoleFilter) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.console == nil {
			writeError(w, r, http.StatusServiceUnavailable, "store_unavailable", "console reads are not wired")
			return
		}
		tenant, ok := h.requireTenant(w, r)
		if !ok {
			return
		}
		f, ok := h.consoleFilter(w, r, tenant)
		if !ok {
			return
		}
		if governed {
			principal, ok := h.requirePrincipal(w, r)
			if !ok {
				return
			}
			if !h.consoleVisibility(w, r, principal, &f) {
				return
			}
		}
		out, err := read(r.Context(), f)
		if err != nil {
			h.log.Error("console read failed", zap.String("path", r.URL.Path), zap.Error(err))
			writeError(w, r, http.StatusServiceUnavailable, "store_unavailable", "")
			return
		}
		writeJSON(w, http.StatusOK, out)
	}
}

func (h *Handler) consoleSummary(w http.ResponseWriter, r *http.Request) {
	if h.console == nil {
		writeError(w, r, http.StatusServiceUnavailable, "store_unavailable", "console reads are not wired")
		return
	}
	tenant, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	out, err := h.console.Summary(r.Context(), tenant)
	if err != nil {
		h.log.Error("console summary failed", zap.Error(err))
		writeError(w, r, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	writeJSON(w, http.StatusOK, out)
}
