// Package handler exposes the REST API for tenant-entity-registry-svc via chi.
//
// All mutating endpoints:
//  1. Extract the IdentityContextEnvelope JWT from Authorization header.
//  2. Extract X-Correlation-ID for propagation and evidence.
//  3. Delegate to the registry.Service — which calls AuthorizationClient first.
//  4. Map service errors to HTTP status codes.
//
// Read-only endpoints do not require the Authorization header (the service
// itself still validates entity existence but does not call AuthZ for reads).
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/identity-envelope/apicontract"
	"zoiko.io/tenant-entity-registry-svc/internal/domain"
	"zoiko.io/tenant-entity-registry-svc/internal/registry"
)

// Service is the set of registry operations the HTTP layer consumes.
//
// Exported, and taken by New, so a handler can be built against a stub. New
// used to take the concrete *registry.Service while this interface stayed
// unexported, which meant the only way to reach a handler from a test was to
// construct a real Service over a real store — and so none of the routes
// registered below had a single test. The concrete *registry.Service satisfies
// this unchanged, so production wiring is unaffected.
type Service interface {
	// AuthorizeTenantRead admits a read of the tenant's administration records.
	AuthorizeTenantRead(ctx context.Context) error
	// AuthorizeEntityRead admits a read of the entity directory and records.
	AuthorizeEntityRead(ctx context.Context) error
	// AuthorizeMasterDataRead admits a read of reference and master data.
	AuthorizeMasterDataRead(ctx context.Context) error

	// Tenant
	ProvisionTenant(ctx context.Context, req domain.ProvisionTenantRequest, correlationID string) (*domain.Tenant, error)
	GetTenant(ctx context.Context, tenantID string) (*domain.Tenant, error)
	TransitionTenantLifecycle(ctx context.Context, tenantID string, req domain.TransitionTenantLifecycleRequest) error

	// Entity
	CreateEntity(ctx context.Context, req domain.CreateEntityRequest) (*domain.LegalEntity, error)
	GetEntity(ctx context.Context, legalEntityID string) (*domain.LegalEntity, error)
	ListEntities(ctx context.Context, tenantID string, limit int, cursor string) ([]*domain.LegalEntity, string, error)
	CreateWorkspace(ctx context.Context, req domain.CreateWorkspaceRequest) (*domain.Workspace, error)
	GetWorkspace(ctx context.Context, workspaceID string) (*domain.Workspace, error)
	ListWorkspaces(ctx context.Context, tenantID string, limit int, cursor string) ([]*domain.Workspace, string, error)
	UpdateWorkspace(ctx context.Context, workspaceID string, req domain.UpdateWorkspaceRequest) (*domain.Workspace, error)
	TransitionWorkspaceStatus(ctx context.Context, workspaceID string, req domain.TransitionWorkspaceStatusRequest) error
	UpdateEntity(ctx context.Context, legalEntityID string, req domain.UpdateEntityRequest) (*domain.LegalEntity, error)
	GetEntityStatus(ctx context.Context, legalEntityID string) (*domain.EntityStatusResponse, error)
	TransitionEntityStatus(ctx context.Context, legalEntityID string, req domain.TransitionEntityStatusRequest) error

	// Hierarchy
	CreateHierarchy(ctx context.Context, req domain.CreateHierarchyRequest) (*domain.EntityHierarchy, error)
	EndDateHierarchy(ctx context.Context, hierarchyID string, endDate time.Time, correlationID string) error
	ListHierarchies(ctx context.Context, legalEntityID string, limit int, cursor string) ([]*domain.EntityHierarchy, string, error)
	GetHierarchyByID(ctx context.Context, hierarchyID string) (*domain.EntityHierarchy, error)

	// Jurisdiction assignment
	AssignJurisdiction(ctx context.Context, legalEntityID string, req domain.AssignJurisdictionRequest) (*domain.EntityJurisdictionAssignment, error)
	ListJurisdictions(ctx context.Context, legalEntityID string, limit int, cursor string) ([]*domain.EntityJurisdictionAssignment, string, error)
	EndDateJurisdictionAssignment(ctx context.Context, assignmentID string, endDate time.Time, correlationID string) error
	GetJurisdictionAssignmentByID(ctx context.Context, assignmentID string) (*domain.EntityJurisdictionAssignment, error)

	// Residency policy
	CreateResidencyPolicy(ctx context.Context, req domain.CreateResidencyPolicyRequest) (*domain.DataResidencyPolicy, error)
	GetResidencyPolicy(ctx context.Context, policyID string) (*domain.DataResidencyPolicy, error)

	// ResidencyRegion — read-only (IaC-managed)
	GetResidencyRegion(ctx context.Context, regionID string) (*domain.ResidencyRegion, error)
	ListResidencyRegions(ctx context.Context, limit int, cursor string) ([]*domain.ResidencyRegion, string, error)

	// ResolveTenantRegion is the real tenant->region lookup consumed by
	// the Global Traffic & Residency Manager's ingress layer.
	ResolveTenantRegion(ctx context.Context, tenantID string) (*domain.ResolvedTenantRegion, error)

	// TaxIdentityBundle
	CreateTaxIdentityBundle(ctx context.Context, legalEntityID string, req domain.CreateTaxIdentityBundleRequest) (*domain.TaxIdentityBundle, error)
	GetTaxIdentityBundle(ctx context.Context, bundleID string) (*domain.TaxIdentityBundle, error)
	ListTaxIdentityBundles(ctx context.Context, legalEntityID string, limit int, cursor string) ([]*domain.TaxIdentityBundle, string, error)
	TransitionTaxIdentityBundleStatus(ctx context.Context, bundleID string, req domain.TransitionTaxIdentityBundleStatusRequest) error

	// TER-FE-1: Registry Summary for console header KPIs
	GetRegistrySummary(ctx context.Context, tenantID string) (*domain.RegistrySummary, error)

	// ORG-02/ORG-03 named commands and read surfaces — see org_handler.go.
	ORGService

	// ORG-04 ownership and control relationships — see ownership.go.
	OwnershipService
}

// Handler holds all HTTP handler methods.
type Handler struct {
	svc Service
	log *zap.Logger
}

// New constructs a Handler.
func New(s Service, log *zap.Logger) *Handler {
	return &Handler{svc: s, log: log}
}

// hostTenantGuard is §8 NP3 for the whole /v1 surface: a request arriving on a
// hostname bound to tenant A that claims tenant B (X-Tenant-Id) is refused
// before any handler runs.
//
// It used to run only inside ExecuteTenantCommand and ChangeDefaultLocale, so
// on the other 44 routes — GET /v1/tenants/{B}, every entity read and write —
// a request on A's host claiming B was served in full (found live on 28 Sep
// 2026). Those two handlers keep their own check, which compares the PATH
// tenant; this compares the verified request tenant. A request with no tenant
// (ResolveTenantByHost, provisioning bootstrap) or on an unbound host passes.
func (h *Handler) hostTenantGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if claimed := domain.TenantFromContext(r.Context()); claimed != "" {
			if err := h.svc.VerifyHostTenant(r.Context(), r.Host, claimed); err != nil {
				h.writeErr(w, r, err)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// RegisterRoutes mounts all endpoints under a chi Router.
// Route convention: /v1/<resource> — URI-versioned per API-first doctrine.
//
// mws run inside /v1 AFTER the NP3 host guard — cmd/server passes the
// Idempotency-Key middleware here so a replay is never answered for a request
// the guard would refuse.
func RegisterRoutes(r chi.Router, h *Handler, mws ...func(http.Handler) http.Handler) {
	r.Route("/v1", func(r chi.Router) {
		// §8 NP3 on every route, before any handler reads data.
		r.Use(h.hostTenantGuard)
		r.Use(mws...)

		// ORG-02/ORG-03 surfaces, registered inside this same /v1 group so
		// chi's static-before-parameter matching applies across all of them.
		registerORGRoutes(r, h)
		registerOwnershipRoutes(r, h)
		registerPartyRoutes(r, h)

		// ── Tenants ─────────────────────────────────────────────────────────
		r.Post("/tenants", h.ProvisionTenant)
		r.Get("/tenants/{tenantID}", h.GetTenant)
		r.Post("/tenants/{tenantID}/lifecycle", h.TransitionTenantLifecycle)
		// Real tenant->region lookup for GTRM (design doc Q2) — replaces
		// the Phase 1 routing demo's caller-supplied header stand-in.
		r.Get("/tenants/{tenantID}/residency-region", h.ResolveTenantRegion)

		// ── Entities ─────────────────────────────────────────────────────────
		r.With(h.entityReadGate).Get("/tenants/{tenantID}/entities", h.ListEntities)
		r.Get("/tenants/{tenantID}/workspaces", h.ListWorkspaces)
		r.Post("/workspaces", h.CreateWorkspace)
		r.Get("/workspaces/{workspaceID}", h.GetWorkspace)
		r.Patch("/workspaces/{workspaceID}", h.UpdateWorkspace)
		r.Post("/workspaces/{workspaceID}/status", h.TransitionWorkspaceStatus)
		r.Post("/entities", h.CreateEntity)
		r.With(h.entityReadGate).Get("/entities/{entityID}", h.GetEntity)
		r.Patch("/entities/{entityID}", h.UpdateEntity)
		// Status probe — renamed GET /v1/entities/{entityID}/status per approved answers.
		r.With(h.entityReadGate).Get("/entities/{entityID}/status", h.GetEntityStatus)
		r.Post("/entities/{entityID}/status", h.TransitionEntityStatus)

		// ── Hierarchies ──────────────────────────────────────────────────────
		r.Post("/entity-hierarchies", h.CreateHierarchy)
		r.With(h.entityReadGate).Get("/entities/{entityID}/hierarchies", h.ListHierarchies)
		r.Delete("/entity-hierarchies/{hierarchyID}", h.EndDateHierarchy)

		// ── Jurisdiction assignments ─────────────────────────────────────────
		r.Post("/entities/{entityID}/jurisdictions", h.AssignJurisdiction)
		r.With(h.entityReadGate).Get("/entities/{entityID}/jurisdictions", h.ListJurisdictions)
		r.Delete("/entity-jurisdictions/{assignmentID}", h.EndDateJurisdictionAssignment)

		// ── Data Residency Policies ──────────────────────────────────────────
		r.Post("/residency-policies", h.CreateResidencyPolicy)
		r.With(h.masterDataReadGate).Get("/residency-policies/{policyID}", h.GetResidencyPolicy)

		// ── Residency Regions — read-only (IaC-managed, per Q1 resolution) ───
		r.With(h.masterDataReadGate).Get("/residency-regions", h.ListResidencyRegions)
		r.With(h.masterDataReadGate).Get("/residency-regions/{regionID}", h.GetResidencyRegion)

		// ── TaxIdentityBundles ───────────────────────────────────────────────
		r.Post("/entities/{entityID}/tax-identity-bundles", h.CreateTaxIdentityBundle)
		r.With(h.entityReadGate).Get("/entities/{entityID}/tax-identity-bundles", h.ListTaxIdentityBundles)
		r.With(h.entityReadGate).Get("/tax-identity-bundles/{bundleID}", h.GetTaxIdentityBundle)
		r.Post("/tax-identity-bundles/{bundleID}/status", h.TransitionTaxIdentityBundleStatus)
	})
}

// ── Tenant handlers ─────────────────────────────────────────────────────────

func (h *Handler) ProvisionTenant(w http.ResponseWriter, r *http.Request) {
	var req domain.ProvisionTenantRequest
	if !decode(w, r, &req) {
		return
	}
	t, err := h.svc.ProvisionTenant(r.Context(), req, correlationID(r))
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	// A repeated onboarding key returns the tenant it already created:
	// 200, not 201, because nothing was created by THIS request.
	if t.IdempotentReplay {
		writeJSON(w, http.StatusOK, t)
		return
	}
	writeJSON(w, http.StatusCreated, t)
}

func (h *Handler) GetTenant(w http.ResponseWriter, r *http.Request) {
	if !h.tenantRead(w, r) {
		return
	}
	t, err := h.svc.GetTenant(r.Context(), chi.URLParam(r, "tenantID"))
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeJSONWithETag(w, http.StatusOK, t, t.RecordVersion)
}

// ResolveTenantRegion handles GET /v1/tenants/{tenantID}/residency-region
// — the real lookup for GTRM's ingress layer (design doc Q2). 404 if the
// tenant doesn't exist; 409 if it exists but its residency policy has no
// region assigned yet (registry.ErrRegionUnresolved) — a real, expected
// state, not treated as "not found."
func (h *Handler) ResolveTenantRegion(w http.ResponseWriter, r *http.Request) {
	if !h.tenantRead(w, r) {
		return
	}
	region, err := h.svc.ResolveTenantRegion(r.Context(), chi.URLParam(r, "tenantID"))
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, region)
}

func (h *Handler) TransitionTenantLifecycle(w http.ResponseWriter, r *http.Request) {
	var req domain.TransitionTenantLifecycleRequest
	if !decode(w, r, &req) {
		return
	}
	// Check If-Match for mutations of existing aggregates
	tenantID := chi.URLParam(r, "tenantID")
	t, err := h.svc.GetTenant(r.Context(), tenantID)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	if !h.requireIfMatch(w, r, t.RecordVersion) {
		return
	}
	if err := h.svc.TransitionTenantLifecycle(r.Context(), tenantID, req); err != nil {
		h.writeErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ── Entity handlers ──────────────────────────────────────────────────────────

func (h *Handler) CreateEntity(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateEntityRequest
	if !decode(w, r, &req) {
		return
	}
	// The envelope's correlation id when the body names none, so the
	// event this write emits can be traced back to the request.
	if req.CorrelationID == "" {
		req.CorrelationID = correlationID(r)
	}
	e, err := h.svc.CreateEntity(r.Context(), req)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, e)
}

func (h *Handler) GetEntity(w http.ResponseWriter, r *http.Request) {
	e, err := h.svc.GetEntity(r.Context(), chi.URLParam(r, "entityID"))
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeJSONWithETag(w, http.StatusOK, e, e.RecordVersion)
}

func (h *Handler) ListEntities(w http.ResponseWriter, r *http.Request) {
	limit, cursor := parseLimitCursor(r)
	entities, next, err := h.svc.ListEntities(r.Context(), chi.URLParam(r, "tenantID"), limit, cursor)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writePaginated(w, entities, next)
}

func (h *Handler) CreateWorkspace(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateWorkspaceRequest
	if !decode(w, r, &req) {
		return
	}
	// The envelope's correlation id when the body names none, so the
	// event this write emits can be traced back to the request.
	if req.CorrelationID == "" {
		req.CorrelationID = correlationID(r)
	}
	ws, err := h.svc.CreateWorkspace(r.Context(), req)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, ws)
}

func (h *Handler) GetWorkspace(w http.ResponseWriter, r *http.Request) {
	if !h.tenantRead(w, r) {
		return
	}
	ws, err := h.svc.GetWorkspace(r.Context(), chi.URLParam(r, "workspaceID"))
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeJSONWithETag(w, http.StatusOK, ws, ws.RecordVersion)
}

func (h *Handler) ListWorkspaces(w http.ResponseWriter, r *http.Request) {
	if !h.tenantRead(w, r) {
		return
	}
	limit, cursor := parseLimitCursor(r)
	workspaces, next, err := h.svc.ListWorkspaces(r.Context(), chi.URLParam(r, "tenantID"), limit, cursor)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writePaginated(w, workspaces, next)
}

// UpdateWorkspace — PATCH /v1/workspaces/{workspaceID}
//
// The correlation id is taken from the header rather than the body. It is a
// mandatory envelope field the gateway propagates, so the header is its
// authoritative source; accepting the body's value would let a caller detach
// its own write from the trace an operator follows.
func (h *Handler) UpdateWorkspace(w http.ResponseWriter, r *http.Request) {
	var req domain.UpdateWorkspaceRequest
	if !decode(w, r, &req) {
		return
	}
	// Check If-Match for mutations of existing aggregates
	workspaceID := chi.URLParam(r, "workspaceID")
	ws, err := h.svc.GetWorkspace(r.Context(), workspaceID)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	if !h.requireIfMatch(w, r, ws.RecordVersion) {
		return
	}
	req.CorrelationID = correlationID(r)
	ws, err = h.svc.UpdateWorkspace(r.Context(), workspaceID, req)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeJSONWithETag(w, http.StatusOK, ws, ws.RecordVersion)
}

// TransitionWorkspaceStatus — POST /v1/workspaces/{workspaceID}/status
// Archives or restores a workspace and publishes workspace.status.changed.
func (h *Handler) TransitionWorkspaceStatus(w http.ResponseWriter, r *http.Request) {
	var req domain.TransitionWorkspaceStatusRequest
	if !decode(w, r, &req) {
		return
	}
	// Check If-Match for mutations of existing aggregates
	workspaceID := chi.URLParam(r, "workspaceID")
	ws, err := h.svc.GetWorkspace(r.Context(), workspaceID)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	if !h.requireIfMatch(w, r, ws.RecordVersion) {
		return
	}
	req.CorrelationID = correlationID(r)
	if err := h.svc.TransitionWorkspaceStatus(r.Context(), workspaceID, req); err != nil {
		h.writeErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) UpdateEntity(w http.ResponseWriter, r *http.Request) {
	var req domain.UpdateEntityRequest
	if !decode(w, r, &req) {
		return
	}
	// Check If-Match for mutations of existing aggregates
	entityID := chi.URLParam(r, "entityID")
	e, err := h.svc.GetEntity(r.Context(), entityID)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	if !h.requireIfMatch(w, r, e.RecordVersion) {
		return
	}
	// The envelope's correlation id when the body names none, so the
	// event this write emits can be traced back to the request.
	if req.CorrelationID == "" {
		req.CorrelationID = correlationID(r)
	}
	e, err = h.svc.UpdateEntity(r.Context(), entityID, req)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeJSONWithETag(w, http.StatusOK, e, e.RecordVersion)
}

// GetEntityStatus — GET /v1/entities/{entityID}/status
// Lightweight status probe. Renamed per approved answers; no full entity payload returned.
func (h *Handler) GetEntityStatus(w http.ResponseWriter, r *http.Request) {
	resp, err := h.svc.GetEntityStatus(r.Context(), chi.URLParam(r, "entityID"))
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// TransitionEntityStatus — POST /v1/entities/{entityID}/status
// Applies a state-machine transition and publishes entity.status.changed.
func (h *Handler) TransitionEntityStatus(w http.ResponseWriter, r *http.Request) {
	var req domain.TransitionEntityStatusRequest
	if !decode(w, r, &req) {
		return
	}
	// Check If-Match for mutations of existing aggregates
	entityID := chi.URLParam(r, "entityID")
	e, err := h.svc.GetEntity(r.Context(), entityID)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	if !h.requireIfMatch(w, r, e.RecordVersion) {
		return
	}
	req.CorrelationID = correlationID(r)
	if err := h.svc.TransitionEntityStatus(r.Context(), entityID, req); err != nil {
		h.writeErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ── Hierarchy handlers ───────────────────────────────────────────────────────

func (h *Handler) CreateHierarchy(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateHierarchyRequest
	if !decode(w, r, &req) {
		return
	}
	// The envelope's correlation id when the body names none, so the
	// event this write emits can be traced back to the request.
	if req.CorrelationID == "" {
		req.CorrelationID = correlationID(r)
	}
	hier, err := h.svc.CreateHierarchy(r.Context(), req)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, hier)
}

func (h *Handler) ListHierarchies(w http.ResponseWriter, r *http.Request) {
	limit, cursor := parseLimitCursor(r)
	list, next, err := h.svc.ListHierarchies(r.Context(), chi.URLParam(r, "entityID"), limit, cursor)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writePaginated(w, list, next)
}

// EndDateHierarchy — DELETE is used as "end-date" semantics (no hard-delete per doctrine).
// The effective_to date is read from the query parameter `end_date` (RFC3339).
func (h *Handler) EndDateHierarchy(w http.ResponseWriter, r *http.Request) {
	endDate, ok := parseEndDate(w, r)
	if !ok {
		return
	}
	// Check If-Match for mutations of existing aggregates
	hierarchyID := chi.URLParam(r, "hierarchyID")
	hier, err := h.svc.GetHierarchyByID(r.Context(), hierarchyID)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	if hier == nil {
		h.writeErr(w, r, registry.ErrNotFound)
		return
	}
	if !h.requireIfMatch(w, r, hier.RecordVersion) {
		return
	}
	if err := h.svc.EndDateHierarchy(r.Context(), hierarchyID, endDate, correlationID(r)); err != nil {
		h.writeErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ── Jurisdiction assignment handlers ────────────────────────────────────────

func (h *Handler) AssignJurisdiction(w http.ResponseWriter, r *http.Request) {
	var req domain.AssignJurisdictionRequest
	if !decode(w, r, &req) {
		return
	}
	// The envelope's correlation id when the body names none, so the
	// event this write emits can be traced back to the request.
	if req.CorrelationID == "" {
		req.CorrelationID = correlationID(r)
	}
	a, err := h.svc.AssignJurisdiction(r.Context(), chi.URLParam(r, "entityID"), req)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, a)
}

func (h *Handler) ListJurisdictions(w http.ResponseWriter, r *http.Request) {
	limit, cursor := parseLimitCursor(r)
	list, next, err := h.svc.ListJurisdictions(r.Context(), chi.URLParam(r, "entityID"), limit, cursor)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writePaginated(w, list, next)
}

// EndDateJurisdictionAssignment
func (h *Handler) EndDateJurisdictionAssignment(w http.ResponseWriter, r *http.Request) {
	endDate, ok := parseEndDate(w, r)
	if !ok {
		return
	}
	// Check If-Match for mutations of existing aggregates
	assignmentID := chi.URLParam(r, "assignmentID")
	a, err := h.svc.GetJurisdictionAssignmentByID(r.Context(), assignmentID)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	if a == nil {
		h.writeErr(w, r, registry.ErrNotFound)
		return
	}
	if !h.requireIfMatch(w, r, a.RecordVersion) {
		return
	}
	if err := h.svc.EndDateJurisdictionAssignment(r.Context(), assignmentID, endDate, correlationID(r)); err != nil {
		h.writeErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ── Residency policy handlers ────────────────────────────────────────────────

func (h *Handler) CreateResidencyPolicy(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateResidencyPolicyRequest
	if !decode(w, r, &req) {
		return
	}
	p, err := h.svc.CreateResidencyPolicy(r.Context(), req)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (h *Handler) GetResidencyPolicy(w http.ResponseWriter, r *http.Request) {
	p, err := h.svc.GetResidencyPolicy(r.Context(), chi.URLParam(r, "policyID"))
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeJSONWithETag(w, http.StatusOK, p, p.RecordVersion)
}

// ── ResidencyRegion handlers — read-only (IaC-managed) ──────────────────────

func (h *Handler) ListResidencyRegions(w http.ResponseWriter, r *http.Request) {
	limit, cursor := parseLimitCursor(r)
	list, next, err := h.svc.ListResidencyRegions(r.Context(), limit, cursor)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writePaginated(w, list, next)
}

func (h *Handler) GetResidencyRegion(w http.ResponseWriter, r *http.Request) {
	region, err := h.svc.GetResidencyRegion(r.Context(), chi.URLParam(r, "regionID"))
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, region)
}

// ── TaxIdentityBundle handlers ───────────────────────────────────────────────

func (h *Handler) CreateTaxIdentityBundle(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateTaxIdentityBundleRequest
	if !decode(w, r, &req) {
		return
	}
	b, err := h.svc.CreateTaxIdentityBundle(r.Context(), chi.URLParam(r, "entityID"), req)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, b)
}

func (h *Handler) GetTaxIdentityBundle(w http.ResponseWriter, r *http.Request) {
	b, err := h.svc.GetTaxIdentityBundle(r.Context(), chi.URLParam(r, "bundleID"))
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeJSONWithETag(w, http.StatusOK, b, b.RecordVersion)
}

func (h *Handler) ListTaxIdentityBundles(w http.ResponseWriter, r *http.Request) {
	limit, cursor := parseLimitCursor(r)
	list, next, err := h.svc.ListTaxIdentityBundles(r.Context(), chi.URLParam(r, "entityID"), limit, cursor)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writePaginated(w, list, next)
}

func (h *Handler) TransitionTaxIdentityBundleStatus(w http.ResponseWriter, r *http.Request) {
	var req domain.TransitionTaxIdentityBundleStatusRequest
	if !decode(w, r, &req) {
		return
	}
	// Check If-Match for mutations of existing aggregates
	bundleID := chi.URLParam(r, "bundleID")
	b, err := h.svc.GetTaxIdentityBundle(r.Context(), bundleID)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	if !h.requireIfMatch(w, r, b.RecordVersion) {
		return
	}
	if err := h.svc.TransitionTaxIdentityBundleStatus(r.Context(), bundleID, req); err != nil {
		h.writeErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ── Error mapping ────────────────────────────────────────────────────────────

// tenantRead admits a read of the tenant's administration records, answering
// the refusal itself (401 nobody, 403 refused, 503 authorization down).
func (h *Handler) tenantRead(w http.ResponseWriter, r *http.Request) bool {
	if err := h.svc.AuthorizeTenantRead(r.Context()); err != nil {
		h.writeErr(w, r, err)
		return false
	}
	return true
}

// entityReadGate and masterDataReadGate guard a read route (tracker RG-2):
// ENTITY_READ for the entity directory and entity records, MASTER_DATA_READ for
// reference and master data. A service reading on its own account is admitted
// (Service.authorizeRead). The refusal is answered here, before the handler.
func (h *Handler) entityReadGate(next http.Handler) http.Handler {
	return h.readGate(h.svc.AuthorizeEntityRead, next)
}

func (h *Handler) masterDataReadGate(next http.Handler) http.Handler {
	return h.readGate(h.svc.AuthorizeMasterDataRead, next)
}

func (h *Handler) readGate(check func(context.Context) error, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := check(r.Context()); err != nil {
			h.writeErr(w, r, err)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) writeErr(w http.ResponseWriter, r *http.Request, err error) {
	corrID := correlationID(r)

	// ORG-02/ORG-03 sentinels first. They must be checked ahead of the switch
	// below because several of them wrap ErrConflict-adjacent meanings that a
	// broader case would otherwise absorb, losing the distinction between
	// "your version is stale" and "this tenant may not transact at all".
	// Not a failure: a maker-checker command was filed rather than executed.
	var pending *registry.PendingApprovalError
	if errors.As(err, &pending) {
		apicontract.WriteProblem(w, r, apicontract.Problem{
			Status: http.StatusAccepted,
			Code:   "pending_approval",
			Detail: "Command filed for independent approval",
			Extra: map[string]any{
				"approval_status":  "PENDING_APPROVAL",
				"approval_request": pending.Request,
			},
		})
		return
	}

	// Every refusal carries its §3 typed code (errcodes.go).
	writeErrJSON := func(w http.ResponseWriter, r *http.Request, status int, msg, corrID string) {
		code, ok := errorCodeFor(err)
		if !ok {
			code = codeForStatus(status)
		}
		writeErrCoded(w, r, status, code, msg, corrID)
	}

	if status, msg, ok := mapORGError(err); ok {
		writeErrJSON(w, r, status, msg, corrID)
		return
	}

	switch {
	case errors.Is(err, registry.ErrNotFound):
		writeErrJSON(w, r, http.StatusNotFound, "not found", corrID)
	case errors.Is(err, registry.ErrInvalidTransition):
		writeErrJSON(w, r, http.StatusUnprocessableEntity, err.Error(), corrID)
	case errors.Is(err, registry.ErrUnauthenticated):
		// 401, not 403: the caller was never identified, so there is no
		// principal to evaluate a grant against. Kept distinct so an operator
		// can tell "the gateway did not forward an identity" apart from
		// "this principal is not permitted".
		writeErrJSON(w, r, http.StatusUnauthorized, "unauthenticated: no verified principal on request", corrID)
	case errors.Is(err, registry.ErrUnauthorized):
		writeErrJSON(w, r, http.StatusForbidden, "forbidden", corrID)
	case errors.Is(err, registry.ErrServiceUnavailable):
		writeErrJSON(w, r, http.StatusServiceUnavailable, "upstream service unavailable — request rejected", corrID)
	case errors.Is(err, registry.ErrInvalidInput):
		writeErrJSON(w, r, http.StatusBadRequest, err.Error(), corrID)
	case errors.Is(err, registry.ErrConflict):
		writeErrJSON(w, r, http.StatusConflict, err.Error(), corrID)
	case errors.Is(err, registry.ErrRegionUnresolved):
		writeErrJSON(w, r, http.StatusConflict, err.Error(), corrID)
	default:
		h.log.Error("unhandled service error", zap.Error(err), zap.String("correlation_id", corrID))
		writeErrCoded(w, r, http.StatusInternalServerError, CodeInternal, "internal server error", corrID)
	}
}

// writeErrJSON writes a refusal that has no service error behind it; the code
// follows from the status.
func writeErrJSON(w http.ResponseWriter, r *http.Request, status int, msg, corrID string) {
	writeErrCoded(w, r, status, codeForStatus(status), msg, corrID)
}

func writeErrCoded(w http.ResponseWriter, r *http.Request, status int, code, msg, corrID string) {
	p := apicontract.ProblemFor(status, code, msg)
	p.CorrelationID = corrID
	apicontract.WriteProblem(w, r, p)
}

// writeJSON writes a JSON response with the appropriate headers.
func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// writeJSONWithETag writes a JSON response with an ETag header.
func writeJSONWithETag(w http.ResponseWriter, status int, body any, version int64) {
	apicontract.WriteETag(w, version)
	writeJSON(w, status, body)
}

// requireIfMatch checks the If-Match header and returns false if the request should be rejected.
func (h *Handler) requireIfMatch(w http.ResponseWriter, r *http.Request, currentVersion int64) bool {
	return apicontract.CheckIfMatch(w, r, currentVersion)
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		writeErrJSON(w, r, http.StatusBadRequest, "invalid request body", correlationID(r))
		return false
	}
	return true
}

// bearerToken is deliberately gone. The Authorization header was passed
// straight into the service layer, which decoded its payload without
// verifying the signature to obtain both the audit identity and the tenant
// used for row-level security. The verified identity now arrives as request
// context, set by middleware.Identity from gateway-checked headers.

func correlationID(r *http.Request) string {
	if id := r.Header.Get("X-Correlation-ID"); id != "" {
		return id
	}
	return ""
}

func parseEndDate(w http.ResponseWriter, r *http.Request) (time.Time, bool) {
	raw := r.URL.Query().Get("end_date")
	if raw == "" {
		writeErrJSON(w, r, http.StatusBadRequest, "end_date query parameter is required (RFC3339)", correlationID(r))
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		writeErrJSON(w, r, http.StatusBadRequest, "end_date must be RFC3339 format", correlationID(r))
		return time.Time{}, false
	}
	return t, true
}

// GetRegistrySummary returns KPIs for the console header.
// TER-FE-1: Summary route for the Tenants & Entities console page.
func (h *Handler) GetRegistrySummary(w http.ResponseWriter, r *http.Request) {
	if !h.tenantRead(w, r) {
		return
	}
	// GET /v1/registry/summary carries no {tenantID}: the summary is the
	// caller's own tenant. Reading the absent URL parameter passed "" and the
	// scope check answered 404 to everyone.
	tenantID := chi.URLParam(r, "tenantID")
	if tenantID == "" {
		tenantID = domain.TenantFromContext(r.Context())
	}
	summary, err := h.svc.GetRegistrySummary(r.Context(), tenantID)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

// parseLimitCursor parses the limit and cursor query parameters for pagination.
// Returns limit (default 50, max 200) and cursor (empty string if not provided).
func parseLimitCursor(r *http.Request) (int, string) {
	q := r.URL.Query()
	limit := 0
	if raw := q.Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	if limit == 0 {
		limit = 50
	}
	cursor := q.Get("cursor")
	return limit, cursor
}

// writePaginated writes a paginated list response with items and next_cursor.
func writePaginated(w http.ResponseWriter, items any, nextCursor string) {
	// A nil slice encodes as null; an empty page is an empty array, so a
	// client reading `items` as a list never mistakes "none" for a failure.
	if v := reflect.ValueOf(items); v.Kind() == reflect.Slice && v.IsNil() {
		items = []any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":       items,
		"next_cursor": nextCursor,
	})
}
