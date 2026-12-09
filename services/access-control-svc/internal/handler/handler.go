package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"zoiko.io/access-control-svc/internal/clients"
	"zoiko.io/access-control-svc/internal/domain"
	svcmiddleware "zoiko.io/access-control-svc/internal/middleware"
	"zoiko.io/access-control-svc/internal/telemetry"
	idenv "zoiko.io/identity-envelope"
	"zoiko.io/identity-envelope/apicontract"
)

type Store interface {
	// CreateRole records the definition AND enqueues role.created in the same
	// transaction. actorID is the verified caller the event is attributed to.
	CreateRole(ctx context.Context, r *domain.RoleDefinition, actorID string) (created bool, err error)
	// RoleCodeTaken is asked BEFORE provisioning into authorization-svc, so a
	// duplicate is refused without leaving an orphan role there.
	//
	// exceptCorrelationID is what keeps a REPLAY from reading as a conflict. A
	// retry of the same create carries the same correlation id and the same
	// role code; without the exclusion the second attempt is refused 409 and
	// idempotency is gone, which is the opposite of what a retried write needs.
	RoleCodeTaken(ctx context.Context, roleCode, exceptCorrelationID string) (bool, error)
	GetRole(ctx context.Context, roleDefinitionID string) (*domain.RoleDefinition, error)
	ListRoles(ctx context.Context, filter domain.ListFilter) ([]domain.RoleDefinition, error)
	UpdateRole(ctx context.Context, roleDefinitionID, roleName, status, updatedByPrincipalID string, expectedVersion int64) (*domain.RoleDefinition, error)

	CreateBundle(ctx context.Context, b *domain.PermissionBundleDef, actorID string) (created bool, err error)
	BundleCodeTaken(ctx context.Context, roleDefinitionID, bundleCode, exceptCorrelationID string) (bool, error)
	ListBundles(ctx context.Context, roleDefinitionID string) ([]domain.PermissionBundleDef, error)
	GetBundle(ctx context.Context, roleDefinitionID, bundleID string) (*domain.PermissionBundleDef, error)
	UpdateBundle(ctx context.Context, roleDefinitionID, bundleID string, permittedActions []string, activeFlag *bool, updatedByPrincipalID string, expectedVersion int64) (*domain.PermissionBundleDef, error)
	ListAllBundles(ctx context.Context, filter domain.BundleListFilter) ([]domain.PermissionBundleDef, error)

	// RecordRefusedEscalation writes a durable record of a pre-provisioning refusal.
	// Per Doc 04 §20: "denials are as important as grants".
	RecordRefusedEscalation(ctx context.Context, r *domain.RefusedEscalation) error
}

type AuthZClient interface {
	CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error
}

// AuthzAdmin provisions the role/bundle definition into authorization-svc's
// real admin API — the step that makes a definition actually enforced.
// Every method takes a clients.Scope rather than a tail of bare strings. Two
// of the three used to be called with empty principal and tenant, which
// authorization-svc's admin routes reject outright — a struct turns that
// omission into something the compiler catches.
type AuthzAdmin interface {
	CreateRole(ctx context.Context, roleID, roleCode, roleName, roleScopeType string, s clients.Scope) error
	CreatePermissionBundle(ctx context.Context, roleID, bundleCode string, permittedActions []string, s clients.Scope) error
	SetRoleActive(ctx context.Context, roleID string, active bool, s clients.Scope) error
	// SetPermissionBundleActive retires or reactivates the bundle with
	// bundleCode by resolving it against authorization-svc's own id space.
	SetPermissionBundleActive(ctx context.Context, roleID, bundleCode string, active bool, s clients.Scope) error
}

// SoDClient checks segregation-of-duties conflicts before a bundle is
// provisioned. nil means conflict-free; a conflict is errors.Is
// domain.ErrSoDConflict; no readable verdict is errors.Is
// domain.ErrSoDUnavailable.
type SoDClient interface {
	CheckConflict(ctx context.Context, req domain.SoDCheckRequest) error
}

// ProtectedCatalogue lists the active protected platform-admin actions: the
// actions a tenant role may not grant (Authorization Standard §9). Served by
// this service's own protected_permissions table.
type ProtectedCatalogue interface {
	ListActive(ctx context.Context) ([]string, error)
}

// PermissionTaxonomy is the registry of stable capabilities (Authorization
// Standard §5, §22 permission_definition; migration 000008). Every action a
// bundle grants must be registered: an unregistered name is a grant that no
// service checks, which the register would display as real.
type PermissionTaxonomy interface {
	Lookup(ctx context.Context, actions []string) (map[string]domain.PermissionDefinition, error)
	List(ctx context.Context, naming, query string) ([]domain.PermissionDefinition, error)
}

// actionRoleManage is the action every write on this service is authorized
// against, on the legal entity in the request body.
//
// ── IT IS "ROLE_MANAGE", NOT "ACCESS_ROLE_MANAGE" ───────────────────────────
//
// It used to be the latter, and that name exists nowhere else in this estate.
// deployments/scripts/seed-demo-rbac.ps1 attaches ACCESS_CONTROL_FULL with
// permitted_actions ["ROLE_MANAGE"] and says in its own comment that "the
// service authorizes ROLE_MANAGE against the legal_entity_id in the request
// body". The console tells the operator a 403 means they "hold no ROLE_MANAGE
// grant". The live bundle in authorization-svc grants ROLE_MANAGE. The service
// was the only party asking for the other name.
//
// So every write this service served was refused 403 "authorization denied for
// this access control action", while every read worked — which presents as an
// operator who has not been granted enough, not as a service asking for an
// action nobody defines. authorization-svc's decision log records it plainly:
// ROLE_MANAGE GRANTED via CONSOLE_DEMO_OPERATOR, then ACCESS_ROLE_MANAGE DENIED
// no_grant for the same principal on the same entity minutes later.
//
// There is deliberately no ACCESS_ROLE_VIEW counterpart. A dead constant of
// that name sat here unused, implying a read check that was never made. Reads
// stay authenticated (a principal OR a workload) and tenant-scoped by row-level
// security, and are not gated on a grant, for two reasons: no bundle anywhere
// in the estate grants a view action on this service, so enforcing one would
// close a working page against every existing operator; and
// identity-context-svc reads this catalogue as a WORKLOAD on its session
// resolution hot path, where a grant check has no principal to evaluate.
//
// 9 Dec 2026: reads are now gated (doc 05 §3.1), because a person holding no
// role at all could read the whole catalogue: who may do what, every bundle,
// every assignment request. Both reasons above are answered. The demo IAM
// bundle (IAM_ADMIN_FULL, seed-demo-rbac.ps1) carries iam.role.read and
// iam.assignment.read, and now iam.access_review.read. A WORKLOAD read is
// admitted without a grant check: readGate asks idenv.ClassifyReader, which
// tells a service from a person by the gate's X-Identity-Basis.
const actionRoleManage = telemetry.ActionRoleManage

// The read actions (access-control migration 000067 catalogues the ones the
// taxonomy lacked). One per kind of register, so reading the catalogue does
// not imply reading who asked for which role.
const (
	actionRoleRead         = "iam.role.read"          // roles, bundles, permission catalogue, templates, groups, federation eligibility
	actionAssignmentRead   = "iam.assignment.read"    // assignment requests, group assignments, subject links
	actionAccessReviewRead = "iam.access_review.read" // access review campaigns
)

type Handler struct {
	store                 Store
	authz                 AuthZClient
	authzAdmin            AuthzAdmin
	sod                   SoDClient
	protectedActions      ProtectedCatalogue
	protectedActionsCache []string
	protectedActionsMu    sync.RWMutex
	protectedActionsTTL   time.Time
	taxonomy              PermissionTaxonomy
	metrics               *telemetry.Domain
	log                   *zap.Logger
}

func New(store Store, authz AuthZClient, authzAdmin AuthzAdmin, sod SoDClient, protectedActions ProtectedCatalogue, taxonomy PermissionTaxonomy, metrics *telemetry.Domain, log *zap.Logger) *Handler {
	return &Handler{
		store:            store,
		authz:            authz,
		authzAdmin:       authzAdmin,
		sod:              sod,
		protectedActions: protectedActions,
		taxonomy:         taxonomy,
		metrics:          metrics,
		log:              log,
	}
}

func RegisterRoutes(r chi.Router, h *Handler) {
	r.Route("/v1/role-definitions", func(r chi.Router) {
		r.Post("/", h.CreateRole)
		r.Get("/", h.ListRoles)
		r.Get("/{role_definition_id}", h.GetRole)
		r.Patch("/{role_definition_id}", h.UpdateRole)
		r.Post("/{role_definition_id}/permission-bundles", h.CreateBundle)
		r.Get("/{role_definition_id}/permission-bundles", h.ListBundles)
		r.Get("/{role_definition_id}/permission-bundles/{bundle_id}", h.GetBundle)
		r.Patch("/{role_definition_id}/permission-bundles/{bundle_id}", h.UpdateBundle)
		r.Delete("/{role_definition_id}/permission-bundles/{bundle_id}", h.DetachBundle)
	})
	// The flat catalogue read across roles — the one register listing the
	// role-scoped routes cannot provide. Like everything else it is scoped by
	// the verified X-Tenant-Id, so this is a slice of this tenant's catalogue,
	// not a platform-wide dump.
	r.Route("/v1/permission-bundles", func(r chi.Router) {
		r.Get("/", h.ListAllBundles)
	})
}

// ── POST /v1/role-definitions ─────────────────────────────────────────────────

// CreateRole records the role definition here AND provisions it for real
// enforcement via a synchronous call to authorization-svc's admin API. A
// role is never recorded as created here without also having been actually
// provisioned — if the admin API call fails, nothing is persisted.
//
// Idempotent on (tenant_id, correlation_id): a replay answers 200 with the
// original definition, a first write answers 201. The two used to be
// indistinguishable — every outcome was 201 — so a client could not tell a
// created role from a returned one, which is the entire value of an
// idempotency key.
func (h *Handler) CreateRole(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateRoleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.roleWrite(telemetry.WriteInvalidRequest)
		h.recordRefusal(r.Context(), "", req.LegalEntityID, "", req.CorrelationID, "CREATE_ROLE", "invalid_json", "invalid_json", err.Error(), req)
		writeError(w, r, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if req.LegalEntityID == "" || req.RoleCode == "" || req.RoleName == "" || req.RoleScopeType == "" || req.CorrelationID == "" {
		h.roleWrite(telemetry.WriteInvalidRequest)
		h.recordRefusal(r.Context(), "", req.LegalEntityID, "", req.CorrelationID, "CREATE_ROLE", "missing_fields", "missing_fields", "legal_entity_id, role_code, role_name, role_scope_type, correlation_id are required", req)
		writeError(w, r, http.StatusBadRequest, "missing_fields", "legal_entity_id, role_code, role_name, role_scope_type, correlation_id are required")
		return
	}
	if req.RoleScopeType != "LEGAL_ENTITY" && req.RoleScopeType != "TENANT" {
		h.roleWrite(telemetry.WriteInvalidRequest)
		h.recordRefusal(r.Context(), "", req.LegalEntityID, "", req.CorrelationID, "CREATE_ROLE", "invalid_scope_type", "invalid_scope_type", "role_scope_type must be LEGAL_ENTITY or TENANT", req)
		writeError(w, r, http.StatusBadRequest, "invalid_scope_type", "role_scope_type must be LEGAL_ENTITY or TENANT")
		return
	}

	principalID, ok := h.requirePrincipal(w, r, h.metrics.RoleWrites)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r, h.metrics.RoleWrites)
	if !ok {
		return
	}
	if err := h.checkAllowed(r.Context(), principalID, req.LegalEntityID); err != nil {
		h.writeAuthzErr(w, r, err, h.metrics.RoleWrites)
		h.recordRefusal(r.Context(), tenantID, req.LegalEntityID, principalID, req.CorrelationID, "CREATE_ROLE", "forbidden", "forbidden", err.Error(), req)
		return
	}

	// No SoD check here. A new role has no actions, so it cannot be
	// conflicted, and defining a role assigns it to nobody. The call that used
	// to sit here sent no actions at all; authorization-svc refused it 400 and
	// the handler reported that as 403 sod_conflict, so no role could ever be
	// created. Segregation is checked where actions arrive: on every bundle
	// write, against the role's whole action set.

	// Asked BEFORE provisioning. The UNIQUE (tenant_id, role_code) index is the
	// backstop and holds under a race, but reaching it only after the role had
	// been created in authorization-svc left a provisioned role there that this
	// register refused to record — a grant nobody here could see, retire or
	// explain. The earlier check costs one indexed lookup on a rare path.
	exists, err := h.store.RoleCodeTaken(r.Context(), req.RoleCode, req.CorrelationID)
	if err != nil {
		h.log.Error("failed to check role_code uniqueness", zap.Error(err))
		h.roleWrite(telemetry.WriteStoreUnavailable)
		h.recordRefusal(r.Context(), tenantID, req.LegalEntityID, principalID, req.CorrelationID, "CREATE_ROLE", "store_unavailable", "store_unavailable", err.Error(), req)
		writeError(w, r, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if exists {
		h.roleWrite(telemetry.WriteConflict)
		h.recordRefusal(r.Context(), tenantID, req.LegalEntityID, principalID, req.CorrelationID, "CREATE_ROLE", "role_code_exists", "role_code_exists", string(domain.ErrRoleCodeExists), req)
		writeError(w, r, http.StatusConflict, "role_code_exists", string(domain.ErrRoleCodeExists))
		return
	}

	roleID := uuid.NewString()

	authzScope := clients.Scope{
		PrincipalID:   principalID,
		TenantID:      tenantID,
		LegalEntityID: req.LegalEntityID,
		CorrelationID: req.CorrelationID,
	}
	if err := h.authzAdmin.CreateRole(r.Context(), roleID, req.RoleCode, req.RoleName, req.RoleScopeType, authzScope); err != nil {
		h.metrics.AuthzAdminCalls.WithLabelValues(telemetry.AdminCreateRole, adminOutcome(err)).Inc()
		h.log.Error("failed to provision role in authorization-svc", zap.Error(err))
		code := h.writeGuardErr(w, r, err, h.metrics.RoleWrites)
		h.recordRefusal(r.Context(), tenantID, req.LegalEntityID, principalID, req.CorrelationID, "CREATE_ROLE", code, code, err.Error(), req)
		return
	}
	h.metrics.AuthzAdminCalls.WithLabelValues(telemetry.AdminCreateRole, telemetry.AdminOK).Inc()

	now := time.Now().UTC()
	role := &domain.RoleDefinition{
		RoleDefinitionID:     roleID,
		TenantID:             tenantID,
		RoleCode:             req.RoleCode,
		RoleName:             req.RoleName,
		RoleScopeType:        req.RoleScopeType,
		Status:               domain.RoleStatusActive,
		CreatedByPrincipalID: principalID,
		CorrelationID:        req.CorrelationID,
		CreatedAt:            now,
		UpdatedAt:            now,
	}

	created, err := h.store.CreateRole(r.Context(), role, principalID)
	if err != nil {
		h.writeStoreErr(w, r, err, h.metrics.RoleWrites)
		return
	}
	if created {
		h.roleWrite(telemetry.WriteCreated)
		writeJSON(w, http.StatusCreated, role)
		return
	}
	// A replay of a correlation id this tenant has already used. 200, not 201:
	// nothing was created by this call.
	h.roleWrite(telemetry.WriteReplayed)
	writeJSON(w, http.StatusOK, role)
}

// ── GET /v1/role-definitions ──────────────────────────────────────────────────

// ListRoles reads the role catalogue, optionally narrowed by status,
// scope_type, a code/name search, and limit/offset paging. Zero limit means
// no cap: paging is something a caller asks for, because a silently truncated
// catalogue would make its totals wrong.
func (h *Handler) ListRoles(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.readGate(w, r, actionRoleRead); !ok {
		return
	}

	filter := domain.ListFilter{Query: r.URL.Query().Get("search")}

	status := r.URL.Query().Get("status")
	if status != "" {
		if status != string(domain.RoleStatusActive) && status != string(domain.RoleStatusRetired) {
			writeError(w, r, http.StatusBadRequest, "invalid_status",
				fmt.Sprintf("status must be %s or %s, got %q", domain.RoleStatusActive, domain.RoleStatusRetired, status))
			return
		}
		filter.Status = status
	}
	scopeType := r.URL.Query().Get("scope_type")
	if scopeType != "" {
		if scopeType != "LEGAL_ENTITY" && scopeType != "TENANT" {
			writeError(w, r, http.StatusBadRequest, "invalid_scope_type", "scope_type must be LEGAL_ENTITY or TENANT")
			return
		}
		filter.ScopeType = scopeType
	}
	limit, err := parseIntQuery(r, "limit")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "invalid_limit", err.Error())
		return
	}
	offset, err := parseIntQuery(r, "offset")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "invalid_offset", err.Error())
		return
	}
	filter.Limit, filter.Offset = limit, offset

	list, err := h.store.ListRoles(r.Context(), filter)
	if err != nil {
		h.log.Error("failed to list role definitions", zap.Error(err))
		writeError(w, r, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if list == nil {
		list = []domain.RoleDefinition{}
	}
	writeJSON(w, http.StatusOK, list)
}

// ── GET /v1/role-definitions/{role_definition_id} ─────────────────────────────

func (h *Handler) GetRole(w http.ResponseWriter, r *http.Request) {
	roleDefinitionID := chi.URLParam(r, "role_definition_id")

	if _, ok := h.readGate(w, r, actionRoleRead); !ok {
		return
	}

	role, err := h.store.GetRole(r.Context(), roleDefinitionID)
	if err != nil {
		h.writeStoreErr(w, r, err, nil)
		return
	}
	writeJSONWithETag(w, http.StatusOK, role, role.RecordVersion)
}

// ── PATCH /v1/role-definitions/{role_definition_id} ───────────────────────────

func (h *Handler) UpdateRole(w http.ResponseWriter, r *http.Request) {
	roleDefinitionID := chi.URLParam(r, "role_definition_id")

	var req domain.UpdateRoleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.roleWrite(telemetry.WriteInvalidRequest)
		h.recordRefusal(r.Context(), "", "", "", "", "UPDATE_ROLE", "invalid_json", "invalid_json", err.Error(), req)
		writeError(w, r, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}

	principalID, ok := h.requirePrincipal(w, r, h.metrics.RoleWrites)
	if !ok {
		return
	}
	updateTenantID, ok := h.requireTenant(w, r, h.metrics.RoleWrites)
	if !ok {
		return
	}
	if err := h.checkAllowed(r.Context(), principalID, req.LegalEntityID); err != nil {
		h.writeAuthzErr(w, r, err, h.metrics.RoleWrites)
		h.recordRefusal(r.Context(), updateTenantID, req.LegalEntityID, principalID, req.CorrelationID, "UPDATE_ROLE", "forbidden", "forbidden", err.Error(), req)
		return
	}

	// Reject an unknown status instead of storing it.
	//
	// This used to pass req.Status straight to the store, and the column is a
	// bare VARCHAR(20) with the vocabulary only in a comment -- so
	// {"status":"BANANA"} persisted, and ListRoles(?status=ACTIVE) then omitted
	// a role that was neither active nor retired but simply unreadable. The
	// CHECK constraint added in 000002 is the backstop; this is the error the
	// caller can act on.
	if req.Status != "" && req.Status != string(domain.RoleStatusActive) && req.Status != string(domain.RoleStatusRetired) {
		h.roleWrite(telemetry.WriteInvalidRequest)
		h.recordRefusal(r.Context(), updateTenantID, req.LegalEntityID, principalID, req.CorrelationID, "UPDATE_ROLE", "invalid_status", "invalid_status",
			fmt.Sprintf("status must be %s or %s, got %q", domain.RoleStatusActive, domain.RoleStatusRetired, req.Status), req)
		writeError(w, r, http.StatusBadRequest, "invalid_status",
			fmt.Sprintf("status must be %s or %s, got %q", domain.RoleStatusActive, domain.RoleStatusRetired, req.Status))
		return
	}

	// Read current role for optimistic concurrency check (API-3).
	current, err := h.store.GetRole(r.Context(), roleDefinitionID)
	if err != nil {
		h.writeStoreErr(w, r, err, h.metrics.RoleWrites)
		return
	}
	if !h.requireIfMatch(w, r, current.RecordVersion) {
		return
	}

	// PROPAGATE THE STATUS CHANGE BEFORE RECORDING IT, and fail closed.
	//
	// This is the same ordering CreateRole uses, for the same reason: the
	// catalogue must never claim a state the platform is not actually
	// enforcing. Retiring here without telling authorization-svc left the role
	// fully live -- FindGrantedActions joins through roles.active_flag, so
	// every principal holding it kept every action, while this service's
	// register displayed RETIRED. A governance record that disagrees with the
	// enforcement it describes is worse than no record.
	//
	// Only a real transition is propagated. An empty status means "rename
	// only", and PATCHing the status it already has is a no-op here rather than
	// a redundant call -- though the remote is idempotent either way.
	if req.Status != "" {
		if req.Status != string(current.Status) {
			active := req.Status == string(domain.RoleStatusActive)
			// req.LegalEntityID, not the stored definition: RoleDefinition does
			// not carry an entity, and this is the same value the CheckAllowed
			// above authorized against — so the propagated call is scoped to
			// exactly the entity the caller was permitted on.
			if err := h.authzAdmin.SetRoleActive(r.Context(), roleDefinitionID, active, clients.Scope{
				PrincipalID:   principalID,
				TenantID:      updateTenantID,
				LegalEntityID: req.LegalEntityID,
				CorrelationID: req.CorrelationID,
			}); err != nil {
				h.metrics.AuthzAdminCalls.WithLabelValues(telemetry.AdminSetRoleState, adminOutcome(err)).Inc()
				h.log.Error("failed to propagate role status to authorization-svc",
					zap.String("role_definition_id", roleDefinitionID),
					zap.String("status", req.Status),
					zap.Error(err))
				code := h.writeGuardErr(w, r, err, h.metrics.RoleWrites)
				h.recordRefusal(r.Context(), updateTenantID, req.LegalEntityID, principalID, req.CorrelationID, "UPDATE_ROLE", code, code, err.Error(), req)
				return
			}
			h.metrics.AuthzAdminCalls.WithLabelValues(telemetry.AdminSetRoleState, telemetry.AdminOK).Inc()
		}
	}

	updated, err := h.store.UpdateRole(r.Context(), roleDefinitionID, req.RoleName, req.Status, principalID, current.RecordVersion)
	if err != nil {
		h.writeStoreErr(w, r, err, h.metrics.RoleWrites)
		return
	}

	h.roleWrite(telemetry.WriteUpdated)
	writeJSONWithETag(w, http.StatusOK, updated, updated.RecordVersion)
}

// ── POST /v1/role-definitions/{role_definition_id}/permission-bundles ────────

// CreateBundle records the bundle here AND provisions it into
// authorization-svc via the admin API, attached to the role provisioned at
// role-creation time.
//
// Idempotent on (tenant_id, correlation_id): 201 on a first write, 200 on a
// replay.
func (h *Handler) CreateBundle(w http.ResponseWriter, r *http.Request) {
	roleDefinitionID := chi.URLParam(r, "role_definition_id")

	var req domain.CreateBundleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.bundleWrite(telemetry.WriteInvalidRequest)
		h.recordRefusal(r.Context(), "", req.LegalEntityID, "", req.CorrelationID, "CREATE_BUNDLE", "invalid_json", "invalid_json", err.Error(), req)
		writeError(w, r, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if req.BundleCode == "" || len(req.PermittedActions) == 0 || req.CorrelationID == "" {
		h.bundleWrite(telemetry.WriteInvalidRequest)
		h.recordRefusal(r.Context(), "", req.LegalEntityID, "", req.CorrelationID, "CREATE_BUNDLE", "missing_fields", "missing_fields", "bundle_code, permitted_actions, correlation_id are required", req)
		writeError(w, r, http.StatusBadRequest, "missing_fields", "bundle_code, permitted_actions, correlation_id are required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r, h.metrics.BundleWrites)
	if !ok {
		return
	}
	bundleTenantID, ok := h.requireTenant(w, r, h.metrics.BundleWrites)
	if !ok {
		return
	}
	if err := h.checkAllowed(r.Context(), principalID, req.LegalEntityID); err != nil {
		h.writeAuthzErr(w, r, err, h.metrics.BundleWrites)
		h.recordRefusal(r.Context(), bundleTenantID, req.LegalEntityID, principalID, req.CorrelationID, "CREATE_BUNDLE", "forbidden", "forbidden", err.Error(), req)
		return
	}

	// No protected platform-admin action (§9), then every action must be a
	// registered capability (§5). Protected first: it matches regardless of
	// case and spacing, so " IAM.Role.Manage" is answered as the escalation
	// attempt it is rather than as a mere misspelling.
	if err := h.checkProtectedActions(r.Context(), req.PermittedActions); err != nil {
		code := h.writeGuardErr(w, r, err, h.metrics.BundleWrites)
		h.recordRefusal(r.Context(), bundleTenantID, req.LegalEntityID, principalID, req.CorrelationID, "CREATE_BUNDLE", code, code, err.Error(), req)
		return
	}
	if err := h.checkTaxonomy(r.Context(), req.PermittedActions); err != nil {
		code := h.writeGuardErr(w, r, err, h.metrics.BundleWrites)
		h.recordRefusal(r.Context(), bundleTenantID, req.LegalEntityID, principalID, req.CorrelationID, "CREATE_BUNDLE", code, code, err.Error(), req)
		return
	}

	// The role must exist in this tenant before anything is attached to it.
	if _, err := h.store.GetRole(r.Context(), roleDefinitionID); err != nil {
		h.writeStoreErr(w, r, err, h.metrics.BundleWrites)
		h.recordRefusal(r.Context(), bundleTenantID, req.LegalEntityID, principalID, req.CorrelationID, "CREATE_BUNDLE", "role_not_found", "not_found", err.Error(), req)
		return
	}

	// SoD check: the role's whole action set once this bundle is attached.
	if err := h.checkSoDConflict(r.Context(), bundleTenantID, principalID, req.CorrelationID, roleDefinitionID, "", req.PermittedActions); err != nil {
		code := h.writeGuardErr(w, r, err, h.metrics.BundleWrites)
		h.recordRefusal(r.Context(), bundleTenantID, req.LegalEntityID, principalID, req.CorrelationID, "CREATE_BUNDLE", code, code, err.Error(), req)
		return
	}

	// Asked before provisioning, and this one is not merely tidy. Attaching in
	// authorization-svc is an upsert-REPLACE on (role_id, bundle_code), so a
	// create this register is about to refuse would still have overwritten the
	// permitted actions of the bundle that already holds the code.
	exists, err := h.store.BundleCodeTaken(r.Context(), roleDefinitionID, req.BundleCode, req.CorrelationID)
	if err != nil {
		h.log.Error("failed to check bundle_code uniqueness", zap.Error(err))
		h.bundleWrite(telemetry.WriteStoreUnavailable)
		h.recordRefusal(r.Context(), bundleTenantID, req.LegalEntityID, principalID, req.CorrelationID, "CREATE_BUNDLE", "store_unavailable", "store_unavailable", err.Error(), req)
		writeError(w, r, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if exists {
		h.bundleWrite(telemetry.WriteConflict)
		h.recordRefusal(r.Context(), bundleTenantID, req.LegalEntityID, principalID, req.CorrelationID, "CREATE_BUNDLE", "bundle_code_exists", "bundle_code_exists", string(domain.ErrBundleCodeExists), req)
		writeError(w, r, http.StatusConflict, "bundle_code_exists", string(domain.ErrBundleCodeExists))
		return
	}

	if err := h.authzAdmin.CreatePermissionBundle(r.Context(), roleDefinitionID, req.BundleCode, req.PermittedActions, clients.Scope{
		PrincipalID:   principalID,
		TenantID:      bundleTenantID,
		LegalEntityID: req.LegalEntityID,
		CorrelationID: req.CorrelationID,
	}); err != nil {
		h.metrics.AuthzAdminCalls.WithLabelValues(telemetry.AdminCreateBundle, adminOutcome(err)).Inc()
		h.log.Error("failed to provision permission bundle in authorization-svc", zap.Error(err))
		code := h.writeGuardErr(w, r, err, h.metrics.BundleWrites)
		h.recordRefusal(r.Context(), bundleTenantID, req.LegalEntityID, principalID, req.CorrelationID, "CREATE_BUNDLE", code, code, err.Error(), req)
		return
	}
	h.metrics.AuthzAdminCalls.WithLabelValues(telemetry.AdminCreateBundle, telemetry.AdminOK).Inc()

	now := time.Now().UTC()
	bundle := &domain.PermissionBundleDef{
		BundleID:         uuid.NewString(),
		TenantID:         bundleTenantID,
		RoleDefinitionID: roleDefinitionID,
		BundleCode:       req.BundleCode,
		PermittedActions: req.PermittedActions,
		ActiveFlag:       true,
		CorrelationID:    req.CorrelationID,
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	created, err := h.store.CreateBundle(r.Context(), bundle, principalID)
	if err != nil {
		h.writeStoreErr(w, r, err, h.metrics.BundleWrites)
		return
	}
	if created {
		h.bundleWrite(telemetry.WriteCreated)
		writeJSON(w, http.StatusCreated, bundle)
		return
	}
	h.bundleWrite(telemetry.WriteReplayed)
	writeJSON(w, http.StatusOK, bundle)
}

// ── GET /v1/role-definitions/{role_definition_id}/permission-bundles ─────────

func (h *Handler) ListBundles(w http.ResponseWriter, r *http.Request) {
	roleDefinitionID := chi.URLParam(r, "role_definition_id")

	if _, ok := h.readGate(w, r, actionRoleRead); !ok {
		return
	}

	list, err := h.store.ListBundles(r.Context(), roleDefinitionID)
	if err != nil {
		h.log.Error("failed to list permission bundles", zap.Error(err))
		writeError(w, r, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if list == nil {
		list = []domain.PermissionBundleDef{}
	}
	writeJSON(w, http.StatusOK, list)
}

// ── GET /v1/role-definitions/{role_definition_id}/permission-bundles/{bundle_id} ──

func (h *Handler) GetBundle(w http.ResponseWriter, r *http.Request) {
	roleDefinitionID := chi.URLParam(r, "role_definition_id")
	bundleID := chi.URLParam(r, "bundle_id")

	if _, ok := h.readGate(w, r, actionRoleRead); !ok {
		return
	}

	bundle, err := h.store.GetBundle(r.Context(), roleDefinitionID, bundleID)
	if err != nil {
		h.writeStoreErr(w, r, err, nil)
		return
	}
	writeJSONWithETag(w, http.StatusOK, bundle, bundle.RecordVersion)
}

// ── PATCH /v1/role-definitions/{role_definition_id}/permission-bundles/{bundle_id} ──

// UpdateBundle edits ONE bundle's permitted actions and/or active state.
// Both are propagated to authorization-svc BEFORE they are recorded, and the
// request fails closed if the propagation cannot happen — the same ordering
// and refusal posture as CreateRole, CreateBundle and UpdateRole, for the
// same reason: the register must never claim a state the platform is not
// enforcing.
//
// An action edit is propagated as an upsert-replace of the bundle
// (authorization-svc's POST .../permission-bundles is idempotent on
// (role_id, bundle_code)), which is why re-attaching a bundle with the same
// code edits rather than duplicates. An active-state change is propagated via
// the retire/reactivate endpoints. Exactly the real transitions are propagated:
// a no-op replay returns the current bundle unchanged and makes no remote call.
//
// A bundle_code is intentionally NOT editable here. authorization-svc's admin
// API has no rename, so a rename here could only be a local lie about what the
// evaluation plane enforces. Detaching and re-attaching under a new code is the
// supported way to rename.
func (h *Handler) UpdateBundle(w http.ResponseWriter, r *http.Request) {
	roleDefinitionID := chi.URLParam(r, "role_definition_id")
	bundleID := chi.URLParam(r, "bundle_id")

	var req domain.UpdateBundleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.bundleWrite(telemetry.WriteInvalidRequest)
		h.recordRefusal(r.Context(), "", req.LegalEntityID, "", req.CorrelationID, "UPDATE_BUNDLE", "invalid_json", "invalid_json", err.Error(), req)
		writeError(w, r, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if req.CorrelationID == "" {
		req.CorrelationID = uuid.NewString()
	}

	principalID, ok := h.requirePrincipal(w, r, h.metrics.BundleWrites)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r, h.metrics.BundleWrites)
	if !ok {
		return
	}
	if err := h.checkAllowed(r.Context(), principalID, req.LegalEntityID); err != nil {
		h.writeAuthzErr(w, r, err, h.metrics.BundleWrites)
		h.recordRefusal(r.Context(), tenantID, req.LegalEntityID, principalID, req.CorrelationID, "UPDATE_BUNDLE", "forbidden", "forbidden", err.Error(), req)
		return
	}

	// A partial update that changes nothing would be a no-op write; refuse it
	// rather than silently accept a request whose intent cannot be read. Both
	// fields absent is far more likely a malformed client than a deliberate
	// replay — a genuine replay sends the same values and is handled below.
	if req.PermittedActions == nil && req.ActiveFlag == nil {
		h.bundleWrite(telemetry.WriteInvalidRequest)
		h.recordRefusal(r.Context(), tenantID, req.LegalEntityID, principalID, req.CorrelationID, "UPDATE_BUNDLE", "nothing_to_update", "nothing_to_update", "supply permitted_actions and/or active_flag", req)
		writeError(w, r, http.StatusBadRequest, "nothing_to_update", "supply permitted_actions and/or active_flag")
		return
	}
	if req.PermittedActions != nil && len(req.PermittedActions) == 0 {
		h.bundleWrite(telemetry.WriteInvalidRequest)
		h.recordRefusal(r.Context(), tenantID, req.LegalEntityID, principalID, req.CorrelationID, "UPDATE_BUNDLE", "empty_actions", "empty_actions", "a bundle must permit at least one action; set active_flag to withdraw the bundle instead", req)
		writeError(w, r, http.StatusBadRequest, "empty_actions", "a bundle must permit at least one action; set active_flag to withdraw the bundle instead")
		return
	}

	current, err := h.store.GetBundle(r.Context(), roleDefinitionID, bundleID)
	if err != nil {
		h.writeStoreErr(w, r, err, h.metrics.BundleWrites)
		h.recordRefusal(r.Context(), tenantID, req.LegalEntityID, principalID, req.CorrelationID, "UPDATE_BUNDLE", "bundle_not_found", "not_found", err.Error(), req)
		return
	}

	// Check If-Match for optimistic concurrency (API-3).
	if !h.requireIfMatch(w, r, current.RecordVersion) {
		return
	}

	actionsChanged := req.PermittedActions != nil && !slices.Equal(current.PermittedActions, req.PermittedActions)
	activeChanged := req.ActiveFlag != nil && *req.ActiveFlag != current.ActiveFlag
	if !actionsChanged && !activeChanged {
		h.bundleWrite(telemetry.WriteNoChange)
		writeJSON(w, http.StatusOK, current)
		return
	}

	// A template-managed bundle's actions ARE the template version's (§9:
	// "customers cannot mutate canonical template silently"). Editing them
	// here would leave a role that claims template provenance while granting
	// something else; the supported change is a template upgrade. Detaching
	// and reattaching it is still allowed.
	if actionsChanged && current.TemplateCode != "" {
		h.bundleWrite(telemetry.WriteConflict)
		h.recordRefusal(r.Context(), tenantID, req.LegalEntityID, principalID, req.CorrelationID, "UPDATE_BUNDLE", "template_managed_bundle", "template_managed_bundle", string(domain.ErrTemplateManagedBundle), req)
		writeError(w, r, http.StatusConflict, "template_managed_bundle", string(domain.ErrTemplateManagedBundle))
		return
	}

	// The guards run whenever the write leaves the bundle ACTIVE with actions
	// it did not actively grant a moment ago: an action edit, or a
	// reactivation. Reactivation used to skip both, so a bundle detached
	// before a conflicting sibling was attached (or before an action joined
	// the protected catalogue) came back with no check at all.
	resultActive := current.ActiveFlag
	if req.ActiveFlag != nil {
		resultActive = *req.ActiveFlag
	}
	resultActions := current.PermittedActions
	if req.PermittedActions != nil {
		resultActions = req.PermittedActions
	}
	if resultActive && (actionsChanged || activeChanged) {
		// A template-managed bundle carries the template's own actions, which
		// may include protected ones (the IAM Access Administrator archetype
		// grants iam.assignment.grant): §9 reserves those from TENANT CUSTOM
		// roles, and this bundle is not tenant-authored. Its actions cannot
		// be edited here (above), so only a reactivation reaches this point.
		if current.TemplateCode == "" {
			if err := h.checkProtectedActions(r.Context(), resultActions); err != nil {
				code := h.writeGuardErr(w, r, err, h.metrics.BundleWrites)
				h.recordRefusal(r.Context(), tenantID, req.LegalEntityID, principalID, req.CorrelationID, "UPDATE_BUNDLE", code, code, err.Error(), req)
				return
			}
		}
		if err := h.checkTaxonomy(r.Context(), resultActions); err != nil {
			code := h.writeGuardErr(w, r, err, h.metrics.BundleWrites)
			h.recordRefusal(r.Context(), tenantID, req.LegalEntityID, principalID, req.CorrelationID, "UPDATE_BUNDLE", code, code, err.Error(), req)
			return
		}
		if err := h.checkSoDConflict(r.Context(), tenantID, principalID, req.CorrelationID, roleDefinitionID, bundleID, resultActions); err != nil {
			code := h.writeGuardErr(w, r, err, h.metrics.BundleWrites)
			h.recordRefusal(r.Context(), tenantID, req.LegalEntityID, principalID, req.CorrelationID, "UPDATE_BUNDLE", code, code, err.Error(), req)
			return
		}
	}

	scope := clients.Scope{
		PrincipalID:   principalID,
		TenantID:      tenantID,
		LegalEntityID: req.LegalEntityID,
		CorrelationID: req.CorrelationID,
	}
	if actionsChanged {
		// Upsert-replace into authorization-svc: idempotent on
		// (role_id, bundle_code), so this is an edit rather than a duplicate.
		if err := h.authzAdmin.CreatePermissionBundle(r.Context(), roleDefinitionID, current.BundleCode, req.PermittedActions, scope); err != nil {
			h.metrics.AuthzAdminCalls.WithLabelValues(telemetry.AdminCreateBundle, adminOutcome(err)).Inc()
			h.log.Error("failed to propagate permission bundle actions to authorization-svc",
				zap.String("bundle_id", bundleID), zap.Error(err))
			code := h.writeGuardErr(w, r, err, h.metrics.BundleWrites)
			h.recordRefusal(r.Context(), tenantID, req.LegalEntityID, principalID, req.CorrelationID, "UPDATE_BUNDLE", code, code, err.Error(), req)
			return
		}
		h.metrics.AuthzAdminCalls.WithLabelValues(telemetry.AdminCreateBundle, telemetry.AdminOK).Inc()
	}
	if activeChanged {
		if err := h.authzAdmin.SetPermissionBundleActive(r.Context(), roleDefinitionID, current.BundleCode, *req.ActiveFlag, scope); err != nil {
			h.metrics.AuthzAdminCalls.WithLabelValues(telemetry.AdminSetBundle, adminOutcome(err)).Inc()
			h.log.Error("failed to propagate permission bundle active state to authorization-svc",
				zap.String("bundle_id", bundleID), zap.Error(err))
			code := h.writeGuardErr(w, r, err, h.metrics.BundleWrites)
			h.recordRefusal(r.Context(), tenantID, req.LegalEntityID, principalID, req.CorrelationID, "UPDATE_BUNDLE", code, code, err.Error(), req)
			return
		}
		h.metrics.AuthzAdminCalls.WithLabelValues(telemetry.AdminSetBundle, telemetry.AdminOK).Inc()
	}

	updated, err := h.store.UpdateBundle(r.Context(), roleDefinitionID, bundleID, req.PermittedActions, req.ActiveFlag, principalID, current.RecordVersion)
	if err != nil {
		h.writeStoreErr(w, r, err, h.metrics.BundleWrites)
		return
	}

	h.bundleWrite(telemetry.WriteUpdated)
	writeJSONWithETag(w, http.StatusOK, updated, updated.RecordVersion)
}

// ── DELETE /v1/role-definitions/{role_definition_id}/permission-bundles/{bundle_id} ──

// DetachBundle withdraws ONE bundle from its role: sets active_flag false here
// AND retires it in authorization-svc by resolving its code to the remote
// id. Fail-closed and idempotent: already-detached 200s with the current
// record, and a retirement that cannot be propagated refuses the request, so a
// detached row here always means a detached bundle there.
//
// No hard-delete, matching authorization-svc's own retire posture: a grant
// recorded as `rbac:role=<code>` is only explainable while the actions that
// role once held remain readable.
func (h *Handler) DetachBundle(w http.ResponseWriter, r *http.Request) {
	roleDefinitionID := chi.URLParam(r, "role_definition_id")
	bundleID := chi.URLParam(r, "bundle_id")

	principalID, ok := h.requirePrincipal(w, r, h.metrics.BundleWrites)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r, h.metrics.BundleWrites)
	if !ok {
		return
	}

	// DELETE carries no body over this API surface; the request context rides
	// the query string instead (legal_entity_id, correlation_id). A body is
	// still honoured if present, for the callers that already speak JSON.
	var req domain.UpdateBundleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		h.bundleWrite(telemetry.WriteInvalidRequest)
		writeError(w, r, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if req.LegalEntityID == "" {
		req.LegalEntityID = r.URL.Query().Get("legal_entity_id")
	}
	if req.LegalEntityID == "" {
		h.bundleWrite(telemetry.WriteInvalidRequest)
		writeError(w, r, http.StatusBadRequest, "missing_fields", "legal_entity_id is required")
		return
	}
	if req.CorrelationID == "" {
		req.CorrelationID = r.URL.Query().Get("correlation_id")
	}
	if req.CorrelationID == "" {
		req.CorrelationID = uuid.NewString()
	}

	if err := h.checkAllowed(r.Context(), principalID, req.LegalEntityID); err != nil {
		h.writeAuthzErr(w, r, err, h.metrics.BundleWrites)
		h.recordRefusal(r.Context(), tenantID, req.LegalEntityID, principalID, req.CorrelationID, "DETACH_BUNDLE", "forbidden", "forbidden", err.Error(), req)
		return
	}

	current, err := h.store.GetBundle(r.Context(), roleDefinitionID, bundleID)
	if err != nil {
		h.writeStoreErr(w, r, err, h.metrics.BundleWrites)
		return
	}

	// Check If-Match for optimistic concurrency (API-3).
	if !h.requireIfMatch(w, r, current.RecordVersion) {
		return
	}

	if !current.ActiveFlag {
		h.bundleWrite(telemetry.WriteAlreadyDetachedNoop)
		writeJSON(w, http.StatusOK, current)
		return
	}

	scope := clients.Scope{
		PrincipalID:   principalID,
		TenantID:      tenantID,
		LegalEntityID: req.LegalEntityID,
		CorrelationID: req.CorrelationID,
	}
	if err := h.authzAdmin.SetPermissionBundleActive(r.Context(), roleDefinitionID, current.BundleCode, false, scope); err != nil {
		h.metrics.AuthzAdminCalls.WithLabelValues(telemetry.AdminSetBundle, adminOutcome(err)).Inc()
		h.log.Error("failed to retire permission bundle in authorization-svc",
			zap.String("bundle_id", bundleID), zap.Error(err))
		code := h.writeGuardErr(w, r, err, h.metrics.BundleWrites)
		h.recordRefusal(r.Context(), tenantID, req.LegalEntityID, principalID, req.CorrelationID, "DETACH_BUNDLE", code, code, err.Error(), req)
		return
	}
	h.metrics.AuthzAdminCalls.WithLabelValues(telemetry.AdminSetBundle, telemetry.AdminOK).Inc()

	detached := false
	// Check If-Match for optimistic concurrency (API-3).
	if !h.requireIfMatch(w, r, current.RecordVersion) {
		return
	}
	updated, err := h.store.UpdateBundle(r.Context(), roleDefinitionID, bundleID, nil, &detached, principalID, current.RecordVersion)
	if err != nil {
		h.writeStoreErr(w, r, err, h.metrics.BundleWrites)
		return
	}

	h.bundleWrite(telemetry.WriteDetached)
	writeJSONWithETag(w, http.StatusOK, updated, updated.RecordVersion)
}

// ── GET /v1/permission-bundles ────────────────────────────────────────────────

// ListAllBundles reads the tenant's whole bundle catalogue — every role's
// bundles in one read — optionally narrowed by role_id, active_flag, a code
// search, and paging. This is the view the detach flow and cross-role reviews
// need, and the role-scoped ListBundles cannot provide.
func (h *Handler) ListAllBundles(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.readGate(w, r, actionRoleRead); !ok {
		return
	}

	filter := domain.BundleListFilter{
		RoleID: r.URL.Query().Get("role_id"),
		Query:  r.URL.Query().Get("search"),
	}
	if raw := r.URL.Query().Get("active_flag"); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, "invalid_active_flag", "active_flag must be true or false")
			return
		}
		filter.ActiveFlag = &v
	}
	limit, err := parseIntQuery(r, "limit")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "invalid_limit", err.Error())
		return
	}
	offset, err := parseIntQuery(r, "offset")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "invalid_offset", err.Error())
		return
	}
	filter.Limit, filter.Offset = limit, offset

	list, err := h.store.ListAllBundles(r.Context(), filter)
	if err != nil {
		h.log.Error("failed to list permission bundles", zap.Error(err))
		writeError(w, r, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if list == nil {
		list = []domain.PermissionBundleDef{}
	}
	writeJSON(w, http.StatusOK, list)
}

// parseIntQuery reads a non-negative integer query parameter, defaulting to 0
// when absent.
func parseIntQuery(r *http.Request, key string) (int, error) {
	raw := r.URL.Query().Get(key)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s must be a non-negative integer, got %q", key, raw)
	}
	return n, nil
}

// ── Helpers ────────────────────────────────────────────────────────────────

// checkAllowed is AuthZClient.CheckAllowed plus the counter, so no call site
// can add an authorization check and forget to make it visible.
func (h *Handler) checkAllowed(ctx context.Context, principalID, legalEntityID string) error {
	err := h.authz.CheckAllowed(ctx, principalID, legalEntityID, actionRoleManage)
	switch {
	case err == nil:
		h.metrics.AuthZDecisions.WithLabelValues(actionRoleManage, telemetry.AuthZGranted).Inc()
	case errors.Is(err, domain.ErrAuthorizationDenied):
		h.metrics.AuthZDecisions.WithLabelValues(actionRoleManage, telemetry.AuthZDenied).Inc()
	default:
		h.metrics.AuthZDecisions.WithLabelValues(actionRoleManage, telemetry.AuthZUnavailable).Inc()
	}
	return err
}

// count increments an outcome on a counter that may be nil.
//
// nil is the read paths: they have no write-outcome series, and passing one
// would file a read refusal under a counter named for writes. A nil-tolerant
// helper keeps the refusal helpers shared between reads and writes instead of
// duplicating them per path, which is how the two drifted apart before.
func count(c *prometheus.CounterVec, outcome string) {
	if c == nil {
		return
	}
	c.WithLabelValues(outcome).Inc()
}

func (h *Handler) roleWrite(outcome string)   { h.metrics.RoleWrites.WithLabelValues(outcome).Inc() }
func (h *Handler) bundleWrite(outcome string) { h.metrics.BundleWrites.WithLabelValues(outcome).Inc() }

// protectedCacheTTL bounds how long a catalogue read is reused. Only a
// successful, non-empty read is cached.
const protectedCacheTTL = 30 * time.Second

// getProtectedActions returns the active protected actions, cached for
// protectedCacheTTL. It FAILS CLOSED: an unreadable or empty catalogue is
// domain.ErrProtectedCatalogueUnavailable.
//
// It used to fail open twice over. A fetch error returned the (empty) cache,
// and checkProtectedActions read an empty list as "no protected list
// configured, skip check". Since the fetch went to a route nothing serves,
// every bundle skipped the check.
func (h *Handler) getProtectedActions(ctx context.Context) ([]string, error) {
	h.protectedActionsMu.RLock()
	if time.Now().Before(h.protectedActionsTTL) && len(h.protectedActionsCache) > 0 {
		cached := h.protectedActionsCache
		h.protectedActionsMu.RUnlock()
		return cached, nil
	}
	h.protectedActionsMu.RUnlock()

	h.protectedActionsMu.Lock()
	defer h.protectedActionsMu.Unlock()
	if time.Now().Before(h.protectedActionsTTL) && len(h.protectedActionsCache) > 0 {
		return h.protectedActionsCache, nil
	}

	actions, err := h.protectedActions.ListActive(ctx)
	if err != nil {
		h.log.Error("failed to read the protected-action catalogue", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrProtectedCatalogueUnavailable, err)
	}
	if len(actions) == 0 {
		h.log.Error("the protected-action catalogue is empty; refusing bundle writes until it is seeded")
		return nil, fmt.Errorf("%w: the catalogue has no active entries", domain.ErrProtectedCatalogueUnavailable)
	}
	h.protectedActionsCache = actions
	h.protectedActionsTTL = time.Now().Add(protectedCacheTTL)
	return actions, nil
}

// checkProtectedActions refuses any action in the protected catalogue, and
// names the offending actions. Matching ignores case and surrounding space,
// so "iam.role.manage " or "Platform_Admin" cannot slip past by spelling.
func (h *Handler) checkProtectedActions(ctx context.Context, actions []string) error {
	protected, err := h.getProtectedActions(ctx)
	if err != nil {
		return err
	}
	protectedSet := make(map[string]struct{}, len(protected))
	for _, a := range protected {
		protectedSet[strings.ToLower(strings.TrimSpace(a))] = struct{}{}
	}
	var hit []string
	for _, a := range actions {
		if _, ok := protectedSet[strings.ToLower(strings.TrimSpace(a))]; ok {
			hit = append(hit, a)
		}
	}
	if len(hit) > 0 {
		return fmt.Errorf("%w: %s", domain.ErrProtectedAction, strings.Join(hit, ", "))
	}
	return nil
}

// ErrTaxonomyUnavailable: the permission registry could not be read. Fail
// closed, the same posture as the protected catalogue.
var ErrTaxonomyUnavailable = errors.New("permission taxonomy unavailable")

// checkTaxonomy refuses any action that is not an active registered
// capability, and names each one. Exact match: the registry holds the
// spelling every service checks, and a near miss grants nothing.
func (h *Handler) checkTaxonomy(ctx context.Context, actions []string) error {
	known, err := h.taxonomy.Lookup(ctx, actions)
	if err != nil {
		h.log.Error("failed to read the permission taxonomy", zap.Error(err))
		return fmt.Errorf("%w: %v", ErrTaxonomyUnavailable, err)
	}
	var unknown []string
	for _, a := range actions {
		if _, ok := known[a]; !ok {
			unknown = append(unknown, a)
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("%w: %s", domain.ErrUnknownPermission, strings.Join(unknown, ", "))
	}
	return nil
}

// roleRisk is the highest risk tier among actions, CRITICAL for any protected
// action, plus the actions that set it (for the approval reason).
func (h *Handler) roleRisk(ctx context.Context, actions []string) (string, []string, error) {
	known, err := h.taxonomy.Lookup(ctx, actions)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %v", ErrTaxonomyUnavailable, err)
	}
	tier := domain.RiskStandard
	var drivers []string
	for _, a := range actions {
		d, ok := known[a]
		t := d.RiskTier
		if !ok {
			// An action registered nowhere cannot be rated; treat it as high
			// rather than let an unknown name lower the bar.
			t = domain.RiskHigh
		}
		if d.Protected {
			t = domain.RiskCritical
		}
		if domain.RiskRank(t) > domain.RiskRank(domain.RiskStandard) {
			drivers = append(drivers, a+"="+t)
		}
		if domain.RiskRank(t) > domain.RiskRank(tier) {
			tier = t
		}
	}
	return tier, drivers, nil
}

// checkSoDConflict asks authorization-svc whether the role's action set, as
// it will stand after this write, is conflict-free.
//
// The candidate set is the role's other ACTIVE bundles plus the actions being
// written; exceptBundleID names the bundle being edited, whose stored actions
// are replaced by the new ones. Checking the new bundle alone (as before)
// cleared a role that grants PAYMENT_INITIATE in one bundle and
// PAYMENT_APPROVE in another, which conflicts for every holder exactly as if
// both sat in one bundle.
func (h *Handler) checkSoDConflict(ctx context.Context, tenantID, principalID, correlationID, roleDefinitionID, exceptBundleID string, actions []string) error {
	bundles, err := h.store.ListBundles(ctx, roleDefinitionID)
	if err != nil {
		return fmt.Errorf("%w: list the role's bundles: %v", domain.ErrStoreUnavailable, err)
	}
	seen := make(map[string]struct{})
	var candidates []string
	add := func(a string) {
		if _, dup := seen[a]; !dup {
			seen[a] = struct{}{}
			candidates = append(candidates, a)
		}
	}
	for _, a := range actions {
		add(a)
	}
	for _, b := range bundles {
		if !b.ActiveFlag || b.BundleID == exceptBundleID {
			continue
		}
		for _, a := range b.PermittedActions {
			add(a)
		}
	}

	err = h.sod.CheckConflict(ctx, domain.SoDCheckRequest{
		TenantID:         tenantID,
		CallerID:         principalID,
		CorrelationID:    correlationID,
		CandidateActions: candidates,
	})
	switch {
	case err == nil:
		h.metrics.AuthZDecisions.WithLabelValues("sod_check", telemetry.AuthZGranted).Inc()
	case errors.Is(err, domain.ErrSoDConflict):
		h.metrics.AuthZDecisions.WithLabelValues("sod_check", telemetry.AuthZDenied).Inc()
	default:
		h.metrics.AuthZDecisions.WithLabelValues("sod_check", telemetry.AuthZUnavailable).Inc()
	}
	return err
}

// adminOutcome labels an admin-call failure: refused, or unavailable.
func adminOutcome(err error) string {
	if errors.Is(err, domain.ErrProvisioningForbidden) {
		return telemetry.AdminForbidden
	}
	return telemetry.AdminUnavailable
}

// writeGuardErr answers a refusal from a pre-provisioning guard (protected
// catalogue, SoD) or from authorization-svc's admin API, and returns the error
// code it sent so the refusal record carries the same one.
//
// Refusals are 403 and outages 503, and they are never mixed. Before this, an
// SoD outage and a malformed SoD request were both 403 sod_conflict, and
// authorization-svc refusing the caller was 503 authz_admin_unavailable.
func (h *Handler) writeGuardErr(w http.ResponseWriter, r *http.Request, err error, counter *prometheus.CounterVec) string {
	status, code, outcome := http.StatusServiceUnavailable, "authz_admin_unavailable", telemetry.WriteAuthzAdminUnavail
	switch {
	case errors.Is(err, domain.ErrUnknownPermission):
		status, code, outcome = http.StatusBadRequest, "unknown_permission", telemetry.WriteInvalidRequest
	case errors.Is(err, ErrTaxonomyUnavailable):
		code, outcome = "taxonomy_unavailable", telemetry.WriteStoreUnavailable
	case errors.Is(err, domain.ErrProtectedAction):
		status, code, outcome = http.StatusForbidden, "protected_action", telemetry.WriteForbidden
	case errors.Is(err, domain.ErrSoDConflict):
		status, code, outcome = http.StatusForbidden, "sod_conflict", telemetry.WriteForbidden
	case errors.Is(err, domain.ErrProvisioningForbidden):
		status, code, outcome = http.StatusForbidden, "provisioning_forbidden", telemetry.WriteForbidden
	case errors.Is(err, domain.ErrSoDUnavailable):
		code, outcome = "sod_unavailable", telemetry.WriteAuthzUnavailable
	case errors.Is(err, domain.ErrProtectedCatalogueUnavailable):
		code, outcome = "protected_catalogue_unavailable", telemetry.WriteStoreUnavailable
	case errors.Is(err, domain.ErrStoreUnavailable):
		code, outcome = "store_unavailable", telemetry.WriteStoreUnavailable
	}
	count(counter, outcome)
	writeError(w, r, status, code, err.Error())
	return code
}

// recordRefusal writes a durable refused_escalations row for evidence/audit.
// Called for every pre-provisioning refusal (409, 400, 403, etc.).
func (h *Handler) recordRefusal(ctx context.Context, tenantID, legalEntityID, principalID, correlationID, actionType, refusalReason, errorCode, errorMessage string, requestedPayload any) {
	payloadBytes, _ := json.Marshal(requestedPayload)
	refusal := &domain.RefusedEscalation{
		TenantID:         tenantID,
		LegalEntityID:    legalEntityID,
		PrincipalID:      principalID,
		CorrelationID:    correlationID,
		ActionType:       actionType,
		RefusalReason:    refusalReason,
		RequestedPayload: payloadBytes,
		ErrorCode:        errorCode,
		ErrorMessage:     errorMessage,
		CreatedAt:        time.Now().UTC(),
	}
	if err := h.store.RecordRefusedEscalation(ctx, refusal); err != nil {
		h.log.Error("failed to record refused escalation", zap.Error(err))
	}
}

func (h *Handler) requirePrincipal(w http.ResponseWriter, r *http.Request, counter *prometheus.CounterVec) (string, bool) {
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		count(counter, telemetry.WriteIdentityMissing)
		writeError(w, r, http.StatusUnauthorized, "identity_missing", string(domain.ErrIdentityMissing))
		return "", false
	}
	return principalID, true
}

// requireCaller accepts EITHER a human principal or a workload identity.
//
// The canonical input contract defines actor_subject_id as "X-Principal-Id for
// a human subject or X-Workload-Id for a workload" — both satisfy it. Reads
// that only need to know the caller is somebody, and never attribute anything
// to them, must honour both halves; requirePrincipal honours only the first.
//
// This was not a theoretical gap. identity-context-svc reads
// GET /v1/role-definitions/{id}/permission-bundles on its session-resolution
// hot path and identifies itself, correctly, as X-Workload-Id. It was refused
// 401 identity_missing, which its resolver reported fail-closed as "upstream
// dependency unavailable" — so every context resolution in the stack returned
// 503, and the reason looked like an outage rather than a contract mismatch.
//
// Writes keep requirePrincipal. A workload may read the catalogue; only a
// named human changes it, because the principal is what the evidence records.
func (h *Handler) requireCaller(w http.ResponseWriter, r *http.Request) (string, bool) {
	if principalID := r.Header.Get("X-Principal-Id"); principalID != "" {
		return principalID, true
	}
	if workloadID := r.Header.Get("X-Workload-Id"); workloadID != "" {
		return workloadID, true
	}
	writeError(w, r, http.StatusUnauthorized, "identity_missing", string(domain.ErrIdentityMissing))
	return "", false
}

// readGate admits a read of one of this service's registers (doc 05 §3.1).
//
// The caller is identified and tenant-scoped as before. Then: a service reading
// on its own account (idenv.ClassifyReader: a verified mTLS peer, or a bare
// workload where the gate only warns) is admitted, because the peer allow-list
// already decides which services connect; a person is asked about at
// authorization-svc, on the legal entity their envelope names. Refused: 403;
// authorization-svc unreachable: 503 (fail closed), as writes answer.
func (h *Handler) readGate(w http.ResponseWriter, r *http.Request, action string) (string, bool) {
	caller, ok := h.requireCaller(w, r)
	if !ok {
		return "", false
	}
	if _, ok := h.requireTenant(w, r, nil); !ok {
		return "", false
	}
	principalID := r.Header.Get("X-Principal-Id")
	switch idenv.ClassifyReader(r.Header.Get(idenv.HeaderIdentityBasis), principalID, r.Header.Get(idenv.HeaderWorkloadID)) {
	case idenv.ReaderService:
		return caller, true
	case idenv.ReaderPerson:
		if err := h.checkAction(r.Context(), principalID, r.Header.Get("X-Legal-Entity-Id"), action); err != nil {
			h.writeAuthzErr(w, r, err, nil)
			return "", false
		}
		return principalID, true
	}
	writeError(w, r, http.StatusUnauthorized, "identity_missing", string(domain.ErrIdentityMissing))
	return "", false
}

// checkAction asks authorization-svc whether principalID holds action in the
// entity, counting the decision as checkAllowed does for ROLE_MANAGE.
func (h *Handler) checkAction(ctx context.Context, principalID, legalEntityID, action string) error {
	err := h.authz.CheckAllowed(ctx, principalID, legalEntityID, action)
	switch {
	case err == nil:
		h.metrics.AuthZDecisions.WithLabelValues(action, telemetry.AuthZGranted).Inc()
	case errors.Is(err, domain.ErrAuthorizationDenied):
		h.metrics.AuthZDecisions.WithLabelValues(action, telemetry.AuthZDenied).Inc()
	default:
		h.metrics.AuthZDecisions.WithLabelValues(action, telemetry.AuthZUnavailable).Inc()
	}
	return err
}

func (h *Handler) requireTenant(w http.ResponseWriter, r *http.Request, counter *prometheus.CounterVec) (string, bool) {
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	if tenantID == "" {
		count(counter, telemetry.WriteIdentityMissing)
		writeError(w, r, http.StatusUnauthorized, "tenant_missing", string(domain.ErrTenantMissing))
		return "", false
	}
	return tenantID, true
}

func (h *Handler) writeAuthzErr(w http.ResponseWriter, r *http.Request, err error, counter *prometheus.CounterVec) {
	if errors.Is(err, domain.ErrAuthorizationDenied) {
		count(counter, telemetry.WriteForbidden)
		writeError(w, r, http.StatusForbidden, "forbidden", err.Error())
		return
	}
	count(counter, telemetry.WriteAuthzUnavailable)
	writeError(w, r, http.StatusServiceUnavailable, "authz_unavailable", err.Error())
}

// writeStoreErr renders a store failure.
//
// The conflict cases come first and are answered 409 with their own error
// codes. Both used to arrive here as a bare UNIQUE violation and leave as 503
// store_unavailable with the raw SQLSTATE text in the body — a duplicate role
// code reported as a database outage, pointing on-call at a database that was
// working perfectly.
func (h *Handler) writeStoreErr(w http.ResponseWriter, r *http.Request, err error, counter *prometheus.CounterVec) {
	switch {
	case errors.Is(err, domain.ErrRoleCodeExists):
		count(counter, telemetry.WriteConflict)
		writeError(w, r, http.StatusConflict, "role_code_exists", err.Error())
	case errors.Is(err, domain.ErrBundleCodeExists):
		count(counter, telemetry.WriteConflict)
		writeError(w, r, http.StatusConflict, "bundle_code_exists", err.Error())
	case errors.Is(err, domain.ErrRoleNotFound), errors.Is(err, domain.ErrBundleNotFound):
		count(counter, telemetry.WriteNotFound)
		writeError(w, r, http.StatusNotFound, "not_found", err.Error())
	default:
		h.log.Error("access control store error", zap.Error(err))
		count(counter, telemetry.WriteStoreUnavailable)
		writeError(w, r, http.StatusServiceUnavailable, "store_unavailable", err.Error())
	}
}

func writeError(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
	apicontract.WriteProblem(w, r, apicontract.ProblemFor(status, code, msg))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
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
