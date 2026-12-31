package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap"
	apicontract "zoiko.io/identity-envelope/apicontract"

	"zoiko.io/obligations-svc/internal/authz"
	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/envelope"
	svcerrors "zoiko.io/obligations-svc/internal/errors"
	"zoiko.io/obligations-svc/internal/evidencereq"
	"zoiko.io/obligations-svc/internal/jurisdiction"
	"zoiko.io/obligations-svc/internal/middleware"
	"zoiko.io/obligations-svc/internal/policyctl"
	"zoiko.io/obligations-svc/internal/registry"
	"zoiko.io/obligations-svc/internal/store"
)

// ObligationStore is the narrow interface the handler depends on.
// Allows the handler to be tested without a real database.
type ObligationStore interface {
	CreateObligation(ctx context.Context, params domain.CreateObligationParams) (*domain.Obligation, bool, error)
	FindObligationByID(ctx context.Context, obligationID string) (*domain.Obligation, error)
	ListObligations(ctx context.Context, filter domain.ListObligationsFilter) ([]*domain.Obligation, error)
	UpdateObligationStatus(ctx context.Context, obligationID, newStatus string, expectedVersion int, actorID, correlationID string) (*domain.Obligation, bool, error)

	// ── WFC-05 consolidation: EXTENDED lifecycle (Doc 04 §2.1) ────────────────
	ValidateExtractedObligation(ctx context.Context, obligationID, validatedBy, correlationID string) (*domain.Obligation, error)
	TransitionExtended(ctx context.Context, obligationID, newStatus string, expectedVersion int, actorID, correlationID string, evidence domain.ExtendedTransitionEvidence) (*domain.Obligation, bool, error)
	UpdateObligationWorkflow(ctx context.Context, obligationID, workflowID, actorID, correlationID string) (*domain.Obligation, error)
	UpdateObligation(ctx context.Context, params domain.UpdateObligationParams) (*domain.Obligation, bool, error)
	CreateFilingRequirement(ctx context.Context, params domain.CreateFilingRequirementParams) (*domain.FilingRequirement, error)
	ListFilingRequirements(ctx context.Context, filter domain.ListFilingRequirementsFilter) ([]*domain.FilingRequirement, error)
	FindFilingRequirement(ctx context.Context, obligationID, filingRequirementID string) (*domain.FilingRequirement, error)
	UpdateFilingStatus(ctx context.Context, params domain.UpdateFilingStatusParams) (*domain.FilingRequirement, bool, error)
	SubmitFiling(ctx context.Context, params domain.SubmitFilingParams) (*domain.FilingRequirement, bool, error)
	ConfirmFiling(ctx context.Context, params domain.ConfirmFilingParams) (*domain.FilingRequirement, bool, error)
	ListFilingTransitions(ctx context.Context, obligationID, filingRequirementID string) ([]*domain.FilingTransition, error)

	// Idempotency key methods
	CheckIdempotencyKey(ctx context.Context, idempotencyKey, requestHash string) (bool, string, string, error)
	StoreIdempotencyKey(ctx context.Context, idempotencyKey, requestHash, resourceID, resourceType string) error

	// ── Chunk 10: applicability decisions ────────────────────────────────────
	CreateApplicabilityDecision(ctx context.Context, params domain.CreateApplicabilityDecisionParams) (*domain.ApplicabilityDecision, bool, error)
	ListApplicabilityDecisions(ctx context.Context, obligationID, jurisdictionCode, entityRef string, limit int) ([]*domain.ApplicabilityDecision, error)
	FindCurrentApplicability(ctx context.Context, obligationID, jurisdictionCode, entityRef string) (*domain.CurrentApplicability, error)

	// ── definitions and entity mappings (Doc 03 §8.5 "Owns") ─────────────────
	CreateDefinition(ctx context.Context, params domain.CreateDefinitionParams) (*domain.ObligationDefinition, bool, error)
	GetDefinition(ctx context.Context, id string) (*domain.ObligationDefinition, error)
	ListDefinitions(ctx context.Context, status string, limit int, afterCode string) ([]*domain.ObligationDefinition, error)
	ListDefinitionVersions(ctx context.Context, id string) ([]*domain.ObligationDefinitionVersion, error)
	NewDefinitionVersion(ctx context.Context, params domain.NewDefinitionVersionParams) (*domain.ObligationDefinition, error)
	RetireDefinition(ctx context.Context, id string, expectedVersion int, actor, correlationID string) (*domain.ObligationDefinition, error)
	CreateMapping(ctx context.Context, params domain.CreateMappingParams) (*domain.ObligationEntityMapping, error)
	ListMappings(ctx context.Context, definitionID string) ([]*domain.ObligationEntityMapping, error)
	FindMapping(ctx context.Context, definitionID, mappingID string) (*domain.ObligationEntityMapping, error)
	EndMapping(ctx context.Context, definitionID, mappingID string, effectiveTo time.Time, actor, correlationID string) (*domain.ObligationEntityMapping, error)
}

// Handler holds all HTTP handler methods.
type Handler struct {
	// splitActions is LEGAL_SPLIT_ACTIONS_ENFORCED (ZS-LEG-DEC-083 E5); see authz.SplitRoutes.
	splitActions bool
	store                 ObligationStore
	jurisdictionValidator jurisdiction.Validator
	authz                 authz.Client
	evidenceReq           evidencereq.Client
	registry              registry.Checker
	policy                policyctl.Checker
	links                 ControlLinkStore
	log                   *zap.Logger
	clocks                *clockDeps
	feed                  *feedDeps
	licences              *licenceDeps
	deadlines             *deadlineDeps
}

// New constructs a Handler. The legal-entity registry check is off until
// WithRegistry is called; main.go always calls it outside local/dev.
func New(store ObligationStore, jurisdictionValidator jurisdiction.Validator, authzClient authz.Client, log *zap.Logger) *Handler {
	return &Handler{
		store:                 store,
		jurisdictionValidator: jurisdictionValidator,
		authz:                 authzClient,
		evidenceReq:           evidencereq.Unconfigured{},
		registry:              registry.Noop{},
		policy:                policyctl.Unconfigured{},
		log:                   log,
	}
}

// WithPolicyControls sets the policy-svc client that confirms a control
// before an obligation is linked to it. Without it every link is refused.
func (h *Handler) WithPolicyControls(c policyctl.Checker) *Handler {
	h.policy = c
	return h
}

// WithEvidenceRequirementsClient sets the evidence-requirements-svc client.
func (h *Handler) WithEvidenceRequirementsClient(c evidencereq.Client) *Handler {
	h.evidenceReq = c
	return h
}

// WithRegistry confirms every legal entity a write names against
// tenant-entity-registry-svc (exists, and in the caller's tenant).
func (h *Handler) WithRegistry(c registry.Checker) *Handler {
	h.registry = c
	return h
}

// checkEntity refuses a legal entity the registry does not hold in the
// caller's tenant (422), and fails closed when the registry cannot answer.
func (h *Handler) checkEntity(w http.ResponseWriter, r *http.Request, legalEntityID string) bool {
	tenantID := middleware.TenantFromContext(r.Context())
	err := h.registry.CheckEntity(r.Context(), tenantID, legalEntityID)
	switch {
	case err == nil:
		return true
	case errors.Is(err, domain.ErrLegalEntityNotFound):
		writeJSON(w, r, http.StatusUnprocessableEntity, map[string]string{
			"error": "legal_entity_not_found", "legal_entity_id": legalEntityID,
			"detail": "the legal entity does not exist in this tenant (tenant-entity-registry-svc)"})
	default:
		h.log.Error("legal entity check failed — failing closed", zap.String("legal_entity_id", legalEntityID), zap.Error(err))
		writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "registry_unavailable"})
	}
	return false
}

// ── request preconditions ────────────────────────────────────────────────────

// requirePrincipal refuses a request the gateway never identified.
func (h *Handler) requirePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		writeJSON(w, r, http.StatusUnauthorized, map[string]string{"error": "identity_missing"})
		return "", false
	}
	return principalID, true
}

// requireTenant refuses a request that carries no tenant scope.
//
// This service had no tenant dimension at all until 000002, so there was
// nothing to refuse: every read returned every tenant's obligations.
func (h *Handler) requireTenant(w http.ResponseWriter, r *http.Request) (string, bool) {
	tenantID := middleware.TenantFromContext(r.Context())
	if tenantID == "" {
		writeJSON(w, r, http.StatusUnauthorized, map[string]string{"error": "tenant_missing"})
		return "", false
	}
	return tenantID, true
}

// refuseMalformedEntity answers 400 when a caller-supplied legal_entity_id is
// not a UUID, and reports whether it did. Such an id can name no entity; asked
// about it, authorization-svc answers 400, which reached the caller as 503
// authorization_unavailable and, five times over, opened the breaker for every
// caller (live test 21 Dec 2026). Called before authorize on every input that
// carries the entity (list query, create body, mapping body).
func refuseMalformedEntity(w http.ResponseWriter, r *http.Request, legalEntityID string) bool {
	if _, err := uuid.Parse(legalEntityID); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "legal_entity_id",
			"detail": "legal_entity_id must be a UUID"})
		return true
	}
	return false
}

// authorize gates a mutation, failing closed.
func (h *Handler) authorize(w http.ResponseWriter, r *http.Request, principalID, legalEntityID, action string) bool {
	err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, r.Header.Get("X-Tenant-Id"), action, r.Header.Get("X-Correlation-ID"))
	if err == nil {
		return true
	}
	if errors.Is(err, domain.ErrAuthorizationDenied) {
		writeJSON(w, r, http.StatusForbidden, map[string]string{"error": "forbidden", "action_type": action})
		return false
	}
	h.log.Error("authorization check failed — failing closed",
		zap.String("action_type", action), zap.Error(err))
	writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "authorization_unavailable"})
	return false
}

// authorizeRead gates a READ of obligations on one entity: OBLIGATION_READ
// there, or, for the obligation's own owner, ownership itself. An assigned
// person sees their own work without an entity-wide read grant (ZS-MW-AA-002
// §6: "Assigned contributor: own scoped actions"), the way workflow-svc's
// /v1/workflows/mine shows a person their own approvals. Only a DENIED
// decision is overridden, and only for that person's own rows; an unavailable
// authorization-svc still fails closed, and no write is ever opened by this.
func (h *Handler) authorizeRead(w http.ResponseWriter, r *http.Request, principalID, legalEntityID string, owner *string) bool {
	err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, r.Header.Get("X-Tenant-Id"), authz.ActionObligationRead, r.Header.Get("X-Correlation-ID"))
	if err == nil {
		return true
	}
	if errors.Is(err, domain.ErrAuthorizationDenied) {
		if owner != nil && *owner != "" && *owner == principalID {
			h.log.Info("obligation read allowed by ownership",
				zap.String("principal_id", principalID), zap.String("legal_entity_id", legalEntityID))
			return true
		}
		writeJSON(w, r, http.StatusForbidden, map[string]string{"error": "forbidden", "action_type": authz.ActionObligationRead})
		return false
	}
	h.log.Error("authorization check failed — failing closed",
		zap.String("action_type", authz.ActionObligationRead), zap.Error(err))
	writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "authorization_unavailable"})
	return false
}

// maxRequestBytes bounds a request body. responsible_function and
// source_reference are TEXT columns with no width limit, so without a cap one
// request could stream unbounded memory into the decoder before any validation.
const maxRequestBytes = 256 << 10 // 256 KiB

// decodeJSON reads a JSON body with a size cap and no tolerance for unknown
// fields — a misspelled "due_dat" used to be discarded silently and answer
// "missing_field: due_date" for a field the caller believed they had sent.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSON(w, r, http.StatusRequestEntityTooLarge, map[string]string{"error": "request_too_large"})
			return false
		}
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json", "message": err.Error()})
		return false
	}
	return true
}

// API standard L556-570: default page 50, maximum 200, cursor continuation.
const (
	defaultLimit = 50
	maxLimit     = 200
)

// parsePaging bounds a register read. A discarded strconv error is the
// platform's recurring shape: limit=abc silently defaulted, and offset=-1
// reached Postgres and answered 503. offset is still accepted for callers
// written before the cursor; new callers follow next_cursor.
func parsePaging(w http.ResponseWriter, r *http.Request) (limit, offset int, ok bool) {
	limit, offset = defaultLimit, 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxLimit {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{
				"error": "invalid_limit", "detail": "limit must be between 1 and " + strconv.Itoa(maxLimit)})
			return 0, 0, false
		}
		limit = n
	}
	if raw := r.URL.Query().Get("offset"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{
				"error": "invalid_offset", "detail": "offset must be a non-negative integer"})
			return 0, 0, false
		}
		offset = n
	}
	return limit, offset, true
}

// writeStoreErr maps a store failure to the status it deserves.
func (h *Handler) writeStoreErr(w http.ResponseWriter, r *http.Request, what string, err error) {
	code := svcerrors.GetCode(err)
	if code != "" {
		writeJSON(w, r, h.statusForCode(code), map[string]string{"error": string(code), "detail": err.Error()})
		return
	}
	switch {
	case errors.Is(err, domain.ErrTenantMissing):
		writeJSON(w, r, http.StatusUnauthorized, map[string]string{"error": string(svcerrors.ErrCodeTenantMissing)})
	case errors.Is(err, domain.ErrObligationNotFound):
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": string(svcerrors.ErrCodeObligationNotFound)})
	case errors.Is(err, domain.ErrFilingRequirementNotFound):
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "filing_requirement_not_found"})
	case errors.Is(err, domain.ErrDefinitionNotFound):
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "obligation_definition_not_found"})
	case errors.Is(err, domain.ErrMappingNotFound):
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "entity_mapping_not_found"})
	case errors.Is(err, domain.ErrInvalidIdentifier):
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": string(svcerrors.ErrCodeInvalidIdentifier)})
	case errors.Is(err, domain.ErrInvalidField):
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": string(svcerrors.ErrCodeInvalidField), "detail": err.Error()})
	case errors.Is(err, domain.ErrInvalidTransition):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": string(svcerrors.ErrCodeInvalidTransition)})
	case errors.Is(err, domain.ErrVersionMismatch):
		writeJSON(w, r, http.StatusPreconditionFailed, map[string]string{"error": string(svcerrors.ErrCodeVersionMismatch), "detail": err.Error()})
	case errors.Is(err, domain.ErrObligationIDConflict):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "obligation_id_conflict", "detail": err.Error()})
	case errors.Is(err, domain.ErrIdempotencyKeyConflict):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "idempotency_key_conflict", "detail": "idempotency key already used with a different request"})
	case errors.Is(err, domain.ErrConflict):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "conflict", "detail": err.Error()})
	case errors.Is(err, domain.ErrObligationClosed):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "already_closed", "detail": err.Error()})
	case errors.Is(err, domain.ErrDefinitionRetired):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "obligation_definition_retired"})
	case errors.Is(err, domain.ErrDefinitionCodeConflict):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "definition_code_conflict", "detail": err.Error()})
	case errors.Is(err, domain.ErrMappingExists):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "entity_mapping_exists", "detail": err.Error()})
	case errors.Is(err, domain.ErrEntityNotMapped):
		writeJSON(w, r, http.StatusUnprocessableEntity, map[string]string{"error": "entity_not_mapped", "detail": err.Error()})
	case errors.Is(err, domain.ErrControlLinkNotFound):
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "control_link_not_found"})
	case errors.Is(err, domain.ErrControlLinkExists):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "control_already_linked", "detail": err.Error()})
	case errors.Is(err, domain.ErrControlLinkEnded):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "control_link_ended", "detail": err.Error()})
	case writeCallerDataErr(w, r, err):
	default:
		h.log.Error(what, zap.Error(err))
		writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": string(svcerrors.ErrCodeStoreUnavailable)})
	}
}

// writeCallerDataErr answers 400 for a Postgres refusal that is about the
// request's own data, and reports whether it did. The store wraps every
// failure as "store unavailable" (keeping the Postgres error underneath), so
// without this a value longer than its column (22001), an identifier that is
// not a UUID (22P02) or a malformed date (22007/22008) answered a retryable
// 503 — an outage status for a typo (live test 21 Dec 2026). Nothing about the
// database is exposed beyond Postgres's own one-line message.
func writeCallerDataErr(w http.ResponseWriter, r *http.Request, err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	switch pgErr.Code {
	case "22P02":
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": string(svcerrors.ErrCodeInvalidIdentifier),
			"detail": "an identifier in the request is not valid: " + pgErr.Message})
	case "22001":
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": string(svcerrors.ErrCodeInvalidField),
			"detail": "a value in the request is longer than its field allows: " + pgErr.Message})
	case "22007", "22008":
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": string(svcerrors.ErrCodeInvalidField),
			"detail": "a date or time in the request is not valid: " + pgErr.Message})
	default:
		return false
	}
	return true
}

// statusForCode returns the appropriate HTTP status code for a stable error code.
func (h *Handler) statusForCode(code svcerrors.ErrorCode) int {
	switch code {
	case svcerrors.ErrCodeIdentityMissing, svcerrors.ErrCodeTenantMissing, svcerrors.ErrCodeEnvelopeIncomplete:
		return http.StatusUnauthorized
	case svcerrors.ErrCodeForbidden:
		return http.StatusForbidden
	case svcerrors.ErrCodeMissingField, svcerrors.ErrCodeInvalidField, svcerrors.ErrCodeInvalidJSON,
		svcerrors.ErrCodeUnknownField, svcerrors.ErrCodeRequestTooLarge, svcerrors.ErrCodeInvalidLimit,
		svcerrors.ErrCodeInvalidOffset, svcerrors.ErrCodeInvalidIfMatch, svcerrors.ErrCodeInvalidIdentifier:
		return http.StatusBadRequest
	case svcerrors.ErrCodeObligationNotFound, svcerrors.ErrCodeJurisdictionNotFound:
		return http.StatusNotFound
	case svcerrors.ErrCodeConflict, svcerrors.ErrCodeObligationConflict, svcerrors.ErrCodeIdempotencyKeyConflict,
		svcerrors.ErrCodeWorkflowAlreadyLinked, svcerrors.ErrCodeWorkflowNotLinked:
		return http.StatusConflict
	case svcerrors.ErrCodeInvalidTransition:
		return http.StatusConflict
	case svcerrors.ErrCodeVersionMismatch:
		return http.StatusPreconditionFailed
	case svcerrors.ErrCodeJurisdictionServiceUnavailable, svcerrors.ErrCodeAuthorizationUnavailable,
		svcerrors.ErrCodeStoreUnavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

// RegisterRoutes mounts all routes on the given chi router.
// correlationIDMiddleware is applied at the router level so every response
// carries an X-Correlation-ID regardless of path (same convention as
// policy-svc and jurisdiction-rules-svc).
func RegisterRoutes(r chi.Router, h *Handler) {
	r.Use(correlationIDMiddleware)

	r.Post("/v1/obligations", h.CreateObligation)
	r.Get("/v1/obligations", h.ListObligations)
	r.Get("/v1/obligations/{obligation_id}", h.GetObligation)
	r.Post("/v1/obligations/{obligation_id}/status", h.UpdateObligationStatus)
	r.Post("/v1/obligations/{obligation_id}/validate", h.ValidateExtractedObligation)
	r.Post("/v1/obligations/{obligation_id}/transition", h.TransitionExtended)
	r.Post("/v1/obligations/{obligation_id}/workflow", h.LinkWorkflow)
	r.Delete("/v1/obligations/{obligation_id}/workflow", h.UnlinkWorkflow)
	r.Post("/v1/obligations/{obligation_id}/filing-requirements", h.CreateFilingRequirement)
	r.Get("/v1/obligations/{obligation_id}/filing-requirements", h.ListFilingRequirements)
	registerCompletionRoutes(r, h)
	registerClockRoutes(r, h)
	registerConsoleRoutes(r, h)
	registerLicenceRoutes(r, h)
	registerLicenceDeadlineRoutes(r, h)
}

func correlationIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id := r.Header.Get("X-Correlation-ID"); id != "" {
			w.Header().Set("X-Correlation-ID", id)
		}
		next.ServeHTTP(w, r)
	})
}

// ── POST /v1/obligations ─────────────────────────────────────────────────────

// createObligationRequest is the wire shape for POST /v1/obligations.
// ObligationID is optional — callers may supply their own idempotency key.
type createObligationRequest struct {
	ObligationID         string    `json:"obligation_id,omitempty"`
	LegalEntityID        string    `json:"legal_entity_id"`
	JurisdictionID       string    `json:"jurisdiction_id"`
	ObligationSourceType string    `json:"obligation_source_type"`
	ObligationSourceID   string    `json:"obligation_source_id"`
	ObligationCode       string    `json:"obligation_code"`
	ObligationType       string    `json:"obligation_type"`
	DueDate              time.Time `json:"due_date"`
	SeverityLevel        string    `json:"severity_level"`
	ResponsibleFunction  string    `json:"responsible_function"`
	SourceReference      string    `json:"source_reference"`
	CreatedByPrincipalID string    `json:"created_by_principal_id"`
	WorkflowID           *string   `json:"workflow_id,omitempty"`

	// ObligationDefinitionID raises the obligation from a catalogue
	// definition. Fields the definition holds may then be omitted (they are
	// taken from its current version) or must equal it.
	ObligationDefinitionID string `json:"obligation_definition_id,omitempty"`
	DefinitionVersion      int    `json:"definition_version,omitempty"`

	// ── WFC-05 consolidation (Doc 04 §2.1) ────────────────────────────────
	// LifecycleModel: omitted (or "LEGACY") preserves every existing
	// caller's exact current behavior. "EXTENDED" opts into the WFC-05
	// 9-state model — see domain.ExtendedStatus* and store.extendedTransitions.
	LifecycleModel     string     `json:"lifecycle_model,omitempty"`
	ClockClass         string     `json:"clock_class,omitempty"`
	ExtractedByAI      bool       `json:"extracted_by_ai,omitempty"`
	SourceClauseID     string     `json:"source_clause_id,omitempty"`
	TriggerDescription string     `json:"trigger_description,omitempty"`
	CalculationMethod  string     `json:"calculation_method,omitempty"`
	EffectiveFrom      *time.Time `json:"effective_from,omitempty"`
	EffectiveTo        *time.Time `json:"effective_to,omitempty"`

	// Console attributes (000018). Optional.
	Title            string `json:"title,omitempty"`
	Description      string `json:"description,omitempty"`
	OwnerPrincipalID string `json:"owner_principal_id,omitempty"`
}

// Bounds of the 000018 attributes (title is VARCHAR(200) in the table).
const (
	maxTitleLen       = 200
	maxDescriptionLen = 4000
	maxOwnerLen       = 128
)

// attributeProblem names the first 000018 attribute that is out of bounds.
func attributeProblem(title, description, owner *string) (field, detail string) {
	if title != nil && len([]rune(strings.TrimSpace(*title))) > maxTitleLen {
		return "title", "title is at most 200 characters"
	}
	if description != nil && len([]rune(*description)) > maxDescriptionLen {
		return "description", "description is at most 4000 characters"
	}
	if owner != nil && len(strings.TrimSpace(*owner)) > maxOwnerLen {
		return "owner_principal_id", "owner_principal_id is at most 128 characters"
	}
	return "", ""
}

// applyDefinition fills the definition-held fields from version v, and names
// the first field the request sets to something else.
func (req *createObligationRequest) applyDefinition(v *domain.ObligationDefinitionVersion) string {
	fill := func(dst *string, src, name string) string {
		if *dst == "" {
			*dst = src
			return ""
		}
		if *dst != src {
			return name
		}
		return ""
	}
	for _, f := range []struct {
		dst       *string
		src, name string
	}{
		{&req.JurisdictionID, v.JurisdictionID, "jurisdiction_id"},
		{&req.ObligationType, v.ObligationType, "obligation_type"},
		{&req.ObligationSourceType, v.ObligationSourceType, "obligation_source_type"},
		{&req.ObligationSourceID, v.ObligationSourceID, "obligation_source_id"},
		{&req.SourceReference, v.SourceReference, "source_reference"},
		{&req.SeverityLevel, v.SeverityLevel, "severity_level"},
		{&req.ResponsibleFunction, v.ResponsibleFunction, "responsible_function"},
	} {
		if bad := fill(f.dst, f.src, f.name); bad != "" {
			return bad
		}
	}
	return ""
}

func (req createObligationRequest) missingField() string {
	switch {
	case req.LegalEntityID == "":
		return "legal_entity_id"
	case req.JurisdictionID == "":
		return "jurisdiction_id"
	case req.ObligationSourceType == "":
		return "obligation_source_type"
	case req.ObligationSourceID == "":
		return "obligation_source_id"
	case req.ObligationCode == "":
		return "obligation_code"
	case req.ObligationType == "":
		return "obligation_type"
	case req.DueDate.IsZero():
		return "due_date"
	case req.SeverityLevel == "":
		return "severity_level"
	case req.ResponsibleFunction == "":
		return "responsible_function"
	case req.SourceReference == "":
		// Atomic Linking — every obligation must point to its originating
		// source. Enforced here, not just at the DB NOT NULL level, so the
		// caller gets a clear 400 instead of a generic 503/constraint error.
		return "source_reference"
	case req.CreatedByPrincipalID == "":
		return "created_by_principal_id"
	default:
		return ""
	}
}

// CreateObligation handles POST /v1/obligations.
//
// Validates jurisdiction_id against jurisdiction-rules-svc before
// persisting — critical constraint (03-microservices.md §8.5): every
// obligation must be jurisdiction-bound. Fails closed: an unreachable
// jurisdiction-rules-svc rejects the write (503), it does not silently
// accept an unvalidated jurisdiction_id.
//
// Idempotent on obligation_code: a repeat POST with identical attributes
// returns 200 instead of creating a duplicate row. A repeat POST with the
// same code but different attributes returns 409.
//
// Response:
//
//	201 → obligation created for the first time
//	200 → obligation_code already existed with identical attributes; no-op, OR idempotent replay
//	400 → missing required field
//	404 → jurisdiction_id does not exist
//	409 → obligation_code already exists with differing attributes, OR idempotency key conflict
//	503 → store or jurisdiction-rules-svc unavailable
func (h *Handler) CreateObligation(w http.ResponseWriter, r *http.Request) {
	correlationID := r.Header.Get("X-Correlation-ID")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	// Read raw body for idempotency key hash computation
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		h.writeStoreErr(w, r, "CreateObligation: failed to read body", err)
		return
	}
	r.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))

	env, _ := envelope.FromContext(r.Context())
	idempotencyKey := env.IdempotencyKey

	// Check idempotency key if present
	if idempotencyKey != "" {
		requestHash := store.ComputeRequestHash(bodyBytes)
		alreadyProcessed, existingResourceID, existingResourceType, err := h.store.CheckIdempotencyKey(r.Context(), idempotencyKey, requestHash)
		if err != nil {
			h.writeStoreErr(w, r, "CreateObligation: idempotency check failed", err)
			return
		}
		if alreadyProcessed && existingResourceType == "obligation" {
			// Replay: fetch and return the existing obligation
			existing, err := h.store.FindObligationByID(r.Context(), existingResourceID)
			if err != nil {
				h.writeStoreErr(w, r, "CreateObligation: replay lookup failed", err)
				return
			}
			// A replay answers the person who made the request, and only
			// while they may still create at that entity. Answered before
			// any authorization, it handed the stored obligation to anyone
			// in the tenant who held the key and the body (hr.director@,
			// with no obligation grant, read admin@'s; live test 21 Dec 2026).
			if existing.CreatedByPrincipalID != principalID {
				writeJSON(w, r, http.StatusConflict, map[string]string{
					"error":  "idempotency_key_conflict",
					"detail": "idempotency key already used by another caller's request",
				})
				return
			}
			if !h.authorize(w, r, principalID, existing.LegalEntityID, authz.ActionObligationCreate) {
				return
			}
			h.log.Info("idempotent replay: obligation already exists",
				zap.String("obligation_id", existing.ObligationID),
				zap.String("idempotency_key", idempotencyKey),
				zap.String("correlation_id", correlationID),
			)
			writeJSON(w, r, http.StatusOK, existing)
			return
		}
		if alreadyProcessed && existingResourceType != "obligation" {
			// Key used for different resource type
			writeJSON(w, r, http.StatusConflict, map[string]string{
				"error":  "idempotency_key_conflict",
				"detail": "idempotency key already used for different resource type",
			})
			return
		}
	}

	var req createObligationRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.ObligationDefinitionID != "" {
		def, err := h.store.GetDefinition(r.Context(), req.ObligationDefinitionID)
		if err != nil {
			h.writeStoreErr(w, r, "CreateObligation: definition lookup failed", err)
			return
		}
		if def.DefinitionStatus != "ACTIVE" {
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "obligation_definition_retired"})
			return
		}
		if req.DefinitionVersion != 0 && req.DefinitionVersion != def.CurrentVersion {
			writeJSON(w, r, http.StatusConflict, map[string]any{"error": "version_mismatch",
				"detail": "definition_version is not the definition's current version", "current_version": def.CurrentVersion})
			return
		}
		if bad := req.applyDefinition(def.Current); bad != "" {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "definition_mismatch", "field": bad,
				"detail": "the field differs from the definition's current version; omit it or send the definition's value"})
			return
		}
		req.DefinitionVersion = def.CurrentVersion
	}
	if missing := req.missingField(); missing != "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error": "missing_field",
			"field": missing,
		})
		return
	}
	if refuseMalformedEntity(w, r, req.LegalEntityID) {
		return
	}
	// Envelope LegalEntityID (from X-Legal-Entity-Id header) must match the
	// body's legal_entity_id. The envelope is required on writes (contract.go:
	// LegalEntityID: RequiredOnWrite) and the body field is required by the
	// request schema. A mismatch indicates a confused or malicious caller.
	if env.LegalEntityID != "" && env.LegalEntityID != req.LegalEntityID {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error":        "legal_entity_mismatch",
			"detail":       "X-Legal-Entity-Id header must match body legal_entity_id",
			"header_value": env.LegalEntityID,
			"body_value":   req.LegalEntityID,
		})
		return
	}
	// created_by_principal_id is accepted so the console's existing payload is
	// not a 400, but it must name the caller. Taking it from the body would
	// make the record of who raised a statutory obligation self-declared —
	// the same defect board-resolutions-svc had, where a body-supplied
	// created_by defeated the segregation-of-duties check outright.
	if req.CreatedByPrincipalID != principalID {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error":  "created_by_mismatch",
			"detail": "created_by_principal_id must be the authenticated principal — attribution comes from X-Principal-Id, not the request body",
		})
		return
	}

	// Authorized against the obligation's own legal entity: the authority to
	// raise an obligation is entity-scoped, not platform-wide.
	if !h.authorize(w, r, principalID, req.LegalEntityID, authz.ActionObligationCreate) {
		return
	}
	// Entity-bound (Doc 03 §8.5): the entity must exist in this tenant.
	if !h.checkEntity(w, r, req.LegalEntityID) {
		return
	}

	if err := h.jurisdictionValidator.ValidateExists(r.Context(), req.JurisdictionID); err != nil {
		switch {
		case errors.Is(err, domain.ErrJurisdictionNotFound):
			writeJSON(w, r, http.StatusNotFound, map[string]string{
				"error":           "jurisdiction_not_found",
				"jurisdiction_id": req.JurisdictionID,
			})
		default:
			h.log.Error("CreateObligation: jurisdiction validation failed",
				zap.String("jurisdiction_id", req.JurisdictionID),
				zap.String("correlation_id", correlationID),
				zap.Error(err),
			)
			writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "jurisdiction_service_unavailable"})
		}
		return
	}

	if field, detail := attributeProblem(&req.Title, &req.Description, &req.OwnerPrincipalID); field != "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": field, "detail": detail})
		return
	}
	// Effective dating (Doc 04 §19): a period ends after it starts, as
	// mappings and applicability decisions already require. It used to be
	// stored as given (live test 21 Dec 2026).
	if req.EffectiveFrom != nil && req.EffectiveTo != nil && !req.EffectiveTo.After(*req.EffectiveFrom) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error": "invalid_field", "field": "effective_to",
			"detail": "effective_to must be after effective_from",
		})
		return
	}
	if req.LifecycleModel != "" && req.LifecycleModel != domain.LifecycleModelLegacy && req.LifecycleModel != domain.LifecycleModelExtended {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error": "invalid_field", "field": "lifecycle_model",
			"detail": "lifecycle_model must be LEGACY or EXTENDED",
		})
		return
	}
	if req.ClockClass != "" {
		switch req.ClockClass {
		case domain.ClockClassHardLegal, domain.ClockClassRegulatory, domain.ClockClassContractual,
			domain.ClockClassInternalSLA, domain.ClockClassAdvisory:
		default:
			writeJSON(w, r, http.StatusBadRequest, map[string]string{
				"error": "invalid_field", "field": "clock_class",
				"detail": "clock_class must be HARD_LEGAL, REGULATORY, CONTRACTUAL, INTERNAL_SLA, or ADVISORY",
			})
			return
		}
	}

	params := domain.CreateObligationParams{
		ObligationID:         req.ObligationID,
		LegalEntityID:        req.LegalEntityID,
		JurisdictionID:       req.JurisdictionID,
		ObligationSourceType: req.ObligationSourceType,
		ObligationSourceID:   req.ObligationSourceID,
		ObligationCode:       req.ObligationCode,
		ObligationType:       req.ObligationType,
		DueDate:              req.DueDate,
		SeverityLevel:        req.SeverityLevel,
		ResponsibleFunction:  req.ResponsibleFunction,
		SourceReference:      req.SourceReference,
		CreatedByPrincipalID: principalID,
		WorkflowID:           req.WorkflowID,
		CorrelationID:        correlationID,

		ObligationDefinitionID: req.ObligationDefinitionID,
		DefinitionVersion:      req.DefinitionVersion,

		LifecycleModel:     req.LifecycleModel,
		ClockClass:         req.ClockClass,
		ExtractedByAI:      req.ExtractedByAI,
		SourceClauseID:     req.SourceClauseID,
		TriggerDescription: req.TriggerDescription,
		CalculationMethod:  req.CalculationMethod,
		EffectiveFrom:      req.EffectiveFrom,
		EffectiveTo:        req.EffectiveTo,

		Title:            req.Title,
		Description:      req.Description,
		OwnerPrincipalID: req.OwnerPrincipalID,
	}

	o, created, err := h.store.CreateObligation(r.Context(), params)
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrConflict):
			writeJSON(w, r, http.StatusConflict, map[string]string{
				"error":           "obligation_conflict",
				"obligation_code": req.ObligationCode,
			})
		case errors.Is(err, domain.ErrIdempotencyKeyConflict):
			writeJSON(w, r, http.StatusConflict, map[string]string{
				"error":  "idempotency_key_conflict",
				"detail": "idempotency key already used with different request",
			})
		case errors.Is(err, domain.ErrVersionMismatch):
			// The definition was superseded between the read and the pin.
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "version_mismatch",
				"detail": "the definition changed while the obligation was being raised; retry"})
		default:
			h.writeStoreErr(w, r, "CreateObligation: store unavailable", err)
		}
		return
	}

	// Store idempotency key after successful creation
	if idempotencyKey != "" {
		requestHash := store.ComputeRequestHash(bodyBytes)
		if err := h.store.StoreIdempotencyKey(r.Context(), idempotencyKey, requestHash, o.ObligationID, "obligation"); err != nil {
			h.log.Error("CreateObligation: failed to store idempotency key",
				zap.String("obligation_id", o.ObligationID),
				zap.String("idempotency_key", idempotencyKey),
				zap.Error(err),
			)
			// Non-fatal: log but continue
		}
	}

	status := http.StatusOK
	if created {
		status = http.StatusCreated
		// obligation.created was written to event_outbox in the same
		// transaction as the insert; the relay publishes it after commit.
		w.Header().Set("Location", "/v1/obligations/"+o.ObligationID)
	}
	w.Header().Set("ETag", strconv.Quote(strconv.Itoa(o.Version)))
	h.log.Info("obligation created",
		zap.String("obligation_id", o.ObligationID),
		zap.String("obligation_code", o.ObligationCode),
		zap.Bool("created", created),
		zap.String("correlation_id", correlationID),
	)
	writeJSON(w, r, status, o)
}

// ── GET /v1/obligations/{obligation_id} ──────────────────────────────────────

// GetObligation handles GET /v1/obligations/{obligation_id}.
//
// Response:
//
//	200 → the Obligation
//	404 → obligation_id not found
//	403 → principal holds no OBLIGATION_READ grant on the entity
//	503 → store unavailable
func (h *Handler) GetObligation(w http.ResponseWriter, r *http.Request) {
	obligationID := chi.URLParam(r, "obligation_id")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	o, err := h.store.FindObligationByID(r.Context(), obligationID)
	if err != nil {
		h.writeStoreErr(w, r, "GetObligation: store unavailable", err)
		return
	}

	if !h.authorizeRead(w, r, principalID, o.LegalEntityID, o.OwnerPrincipalID) {
		return
	}

	w.Header().Set("ETag", strconv.Quote(strconv.Itoa(o.Version)))
	writeJSON(w, r, http.StatusOK, o)
}

// ── GET /v1/obligations ──────────────────────────────────────────────────────

// ListObligations handles GET /v1/obligations.
//
// Query parameters (all optional, combined with AND):
//
//	legal_entity_id  (required for authorization)
//	jurisdiction_id
//	obligation_type
//	status
//	due_before       RFC3339 timestamp
//	due_after        RFC3339 timestamp
//
// Response:
//
//	200 → JSON array of Obligation (may be empty)
//	400 → legal_entity_id filter required for authorization, or due_before/due_after not valid RFC3339
//	403 → principal holds no OBLIGATION_READ grant on the entity (a caller
//	      who asks only for their own rows, owner_principal_id = themselves,
//	      is answered without one: see authorizeRead)
//	503 → store unavailable
func (h *Handler) ListObligations(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	limit, offset, ok := parsePaging(w, r)
	if !ok {
		return
	}

	// Require legal_entity_id filter for object-level authorization.
	legalEntityID := q.Get("legal_entity_id")
	if legalEntityID == "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error": "missing_field",
			"field": "legal_entity_id query parameter required for authorization",
		})
		return
	}
	if refuseMalformedEntity(w, r, legalEntityID) {
		return
	}
	// Asking for one's own rows only: ownership may stand in for the grant,
	// because the filter below keeps every other person's row out.
	ownerQ := strings.TrimSpace(q.Get("owner_principal_id"))
	var own *string
	if ownerQ == principalID {
		own = &ownerQ
	}
	if !h.authorizeRead(w, r, principalID, legalEntityID, own) {
		return
	}

	filter := domain.ListObligationsFilter{
		Limit:          limit,
		Offset:         offset,
		LegalEntityID:  legalEntityID,
		JurisdictionID: q.Get("jurisdiction_id"),
		ObligationType: q.Get("obligation_type"),
		Status:         q.Get("status"),

		OwnerPrincipalID: ownerQ,
	}

	if v := q.Get("due_before"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "due_before"})
			return
		}
		filter.DueBefore = &t
	}
	if v := q.Get("due_after"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "due_after"})
			return
		}
		filter.DueAfter = &t
	}
	if filter.Status != "" && !domain.AnyObligationStatus(filter.Status) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "status"})
		return
	}
	if c := q.Get("cursor"); c != "" {
		at, id, ok := decodeCursor(c)
		if !ok || offset != 0 {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "cursor",
				"detail": "cursor must be a next_cursor this endpoint returned, and cannot be combined with offset"})
			return
		}
		filter.AfterCreatedAt, filter.AfterID = &at, id
	}

	results, err := h.store.ListObligations(r.Context(), filter)
	if err != nil {
		h.writeStoreErr(w, r, "ListObligations: store unavailable", err)
		return
	}

	// Always return an array — never null. A full page carries the cursor
	// for the next one (headers, so the body stays the array callers read).
	if results == nil {
		results = []*domain.Obligation{}
	}
	if len(results) == limit {
		last := results[len(results)-1]
		next := encodeCursor(last.CreatedAt, last.ObligationID)
		nq := r.URL.Query()
		nq.Set("cursor", next)
		nq.Del("offset")
		w.Header().Set("X-Next-Cursor", next)
		w.Header().Set("Link", "<"+r.URL.Path+"?"+nq.Encode()+`>; rel="next"`)
	}
	writeJSON(w, r, http.StatusOK, results)
}

// encodeCursor / decodeCursor carry the keyset position of a list page:
// (created_at, id) of its last row, opaque to the caller.
func encodeCursor(at time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(at.UTC().Format(time.RFC3339Nano) + "|" + id))
}

func decodeCursor(c string) (time.Time, string, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, "", false
	}
	ts, id, ok := strings.Cut(string(raw), "|")
	if !ok || id == "" {
		return time.Time{}, "", false
	}
	at, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return time.Time{}, "", false
	}
	return at, id, true
}

// ── POST /v1/obligations/{obligation_id}/status ─────────────────────────────

type updateStatusRequest struct {
	ObligationStatus string `json:"obligation_status"`
}

// UpdateObligationStatus handles POST /v1/obligations/{obligation_id}/status.
//
// Transitions the obligation's status per the legal state machine: OPEN can
// move to IN_PROGRESS, OVERDUE, or CLOSED; IN_PROGRESS can move to OVERDUE
// or CLOSED; OVERDUE can move to CLOSED; CLOSED is terminal. Idempotent:
// requesting the status the obligation is already in returns 200 unchanged,
// not an error.
//
// Publishes obligation.updated on every real transition, plus
// obligation.overdue or obligation.closed when the new status is OVERDUE or
// CLOSED respectively.
//
// v1 scope note: there is no built-in scheduler that calls this endpoint
// automatically when due_date passes — an external caller (cron job,
// orchestrator) is expected to detect overdue obligations (e.g. via
// GET /v1/obligations?status=OPEN&due_before=<now>) and drive the
// OPEN/IN_PROGRESS -> OVERDUE transition itself. Building a scheduler is
// out of scope for this service.
//
// Response:
//
//	200 → transitioned (or already in that status — idempotent no-op)
//	400 → missing/invalid obligation_status
//	404 → obligation_id not found
//	409 → illegal transition
//	412 → version mismatch (If-Match/expected_version)
//	503 → store unavailable
func (h *Handler) UpdateObligationStatus(w http.ResponseWriter, r *http.Request) {
	obligationID := chi.URLParam(r, "obligation_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	var req updateStatusRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.ObligationStatus == "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error": "missing_field",
			"field": "obligation_status",
		})
		return
	}
	// An unknown status is a malformed request (400), not an illegal
	// transition between real states (409) — "FOO" used to answer 409.
	if !domain.ObligationStatuses[req.ObligationStatus] {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error":  "invalid_field",
			"field":  "obligation_status",
			"detail": "obligation_status must be one of OPEN, IN_PROGRESS, OVERDUE, CLOSED",
		})
		return
	}

	// Parse If-Match header for optimistic locking (expected_version).
	// If-Match: "123" or If-Match: W/"123" (weak etag not supported, treat as strong).
	expectedVersion := 0
	if match := r.Header.Get("If-Match"); match != "" {
		// Strip weak prefix if present
		match = strings.TrimPrefix(match, "W/")
		match = strings.Trim(match, `"`)
		if v, err := strconv.Atoi(match); err == nil {
			expectedVersion = v
		} else {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{
				"error":  "invalid_if_match",
				"detail": "If-Match must be an integer version",
			})
			return
		}
	}

	// The obligation is read before the write purely to learn its legal
	// entity, which is the authorization scope. The transition itself is still
	// decided under a row lock inside the store — this read is not the check.
	existing, err := h.store.FindObligationByID(r.Context(), obligationID)
	if err != nil {
		h.writeStoreErr(w, r, "UpdateObligationStatus: lookup failed", err)
		return
	}
	if !h.authorize(w, r, principalID, existing.LegalEntityID, authz.ActionObligationStatusUpdate) {
		return
	}

	// Evidence sufficiency check before CLOSED transition (Doc 03 §8.5, §8.6)
	// "No finalization path may skip required evidence states"
	if req.ObligationStatus == "CLOSED" && existing.ObligationStatus != "CLOSED" {
		// Map obligation_type to domain_code and action_type for evidence evaluation
		domainCode, actionType := mapObligationToEvidence(existing.ObligationType)
		if domainCode != "" && actionType != "" {
			evalResult, err := h.evidenceReq.Evaluate(r.Context(), evidencereq.EvaluateParams{
				LegalEntityID:    existing.LegalEntityID,
				DomainCode:       domainCode,
				ActionType:       actionType,
				CorrelationID:    correlationID,
				PresentArtifacts: nil, // Caller must provide artifacts via separate mechanism if needed
			})
			if err != nil {
				h.log.Error("evidence evaluation failed before CLOSED transition",
					zap.String("obligation_id", obligationID),
					zap.String("legal_entity_id", existing.LegalEntityID),
					zap.Error(err))
				writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{
					"error":  "evidence_evaluation_failed",
					"detail": "evidence-requirements-svc unavailable; cannot verify evidence sufficiency",
				})
				return
			}
			// Block CLOSED if evidence is MISSING; allow if SATISFIED or NO_REQUIREMENTS_DEFINED
			if evalResult.Outcome == "MISSING" {
				h.log.Info("CLOSED transition blocked: evidence insufficient",
					zap.String("obligation_id", obligationID),
					zap.String("evaluation_id", evalResult.EvaluationID),
					zap.Strings("unmet", unmetToStrings(evalResult.Unmet)))
				writeJSON(w, r, http.StatusConflict, map[string]any{
					"error":         "evidence_insufficient",
					"detail":        "required evidence not satisfied; cannot close obligation",
					"evaluation_id": evalResult.EvaluationID,
					"unmet":         evalResult.Unmet,
					"domain_code":   evalResult.DomainCode,
					"action_type":   evalResult.ActionType,
				})
				return
			}
			// Record evidence evaluation result in the obligation closure event payload
			// This is done in the store's transaction, but we log it here for visibility
			h.log.Info("evidence evaluation passed for CLOSED transition",
				zap.String("obligation_id", obligationID),
				zap.String("evaluation_id", evalResult.EvaluationID),
				zap.String("outcome", evalResult.Outcome))
		}
	}

	updated, transitioned, err := h.store.UpdateObligationStatus(r.Context(), obligationID, req.ObligationStatus, expectedVersion, principalID, correlationID)
	if err != nil {
		h.writeStoreErr(w, r, "UpdateObligationStatus: store unavailable", err)
		return
	}

	// obligation.updated (and overdue/closed when applicable) are written to
	// event_outbox inside the same transaction as the status change.
	// Publishing directly here would both duplicate those records and lose
	// the event whenever Kafka was down after the commit.

	h.log.Info("obligation status updated",
		zap.String("obligation_id", obligationID),
		zap.String("new_status", req.ObligationStatus),
		zap.Bool("transitioned", transitioned),
		zap.String("correlation_id", correlationID),
	)
	w.Header().Set("ETag", strconv.Quote(strconv.Itoa(updated.Version)))
	writeJSON(w, r, http.StatusOK, updated)
}

// ── POST /v1/obligations/{obligation_id}/validate ───────────────────────────
// WFC-05 consolidation: the only path out of CANDIDATE for an AI-extracted
// EXTENDED obligation (LEG-07 §9.1).

type validateObligationRequest struct {
	ValidatedBy string `json:"validated_by"`
}

func (req validateObligationRequest) missingField() string {
	if req.ValidatedBy == "" {
		return "validated_by"
	}
	return ""
}

// ValidateExtractedObligation handles POST /v1/obligations/{obligation_id}/validate.
//
// Response:
//
//	200 → obligation moved CANDIDATE -> PLANNED
//	400 → missing validated_by
//	404 → obligation_id not found
//	409 → obligation is not an EXTENDED CANDIDATE awaiting validation
//	503 → store unavailable
func (h *Handler) ValidateExtractedObligation(w http.ResponseWriter, r *http.Request) {
	obligationID := chi.URLParam(r, "obligation_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	var req validateObligationRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if field := req.missingField(); field != "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": field})
		return
	}
	// The validator is the person making this call (LEG-07 §9.1: a person
	// validates an AI extraction). Taken from the body, the caller could
	// record a colleague as the validator — admin@ recorded legal.counsel@
	// (live test 21 Dec 2026); created_by and decided_by were closed the
	// same way.
	if req.ValidatedBy != principalID {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error":  "validated_by_mismatch",
			"detail": "validated_by must be the authenticated principal — attribution comes from X-Principal-Id, not the request body",
		})
		return
	}

	existing, err := h.store.FindObligationByID(r.Context(), obligationID)
	if err != nil {
		h.writeStoreErr(w, r, "ValidateExtractedObligation: lookup failed", err)
		return
	}
	if !h.authorize(w, r, principalID, existing.LegalEntityID, authz.ActionObligationStatusUpdate) {
		return
	}

	updated, err := h.store.ValidateExtractedObligation(r.Context(), obligationID, req.ValidatedBy, correlationID)
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrWrongLifecycleModel):
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "wrong_lifecycle_model"})
		case errors.Is(err, domain.ErrNotCandidate):
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "not_a_candidate"})
		default:
			h.writeStoreErr(w, r, "ValidateExtractedObligation: store unavailable", err)
		}
		return
	}

	h.log.Info("obligation validated",
		zap.String("obligation_id", obligationID),
		zap.String("validated_by", req.ValidatedBy),
		zap.String("correlation_id", correlationID),
	)
	writeJSON(w, r, http.StatusOK, updated)
}

// ── POST /v1/obligations/{obligation_id}/transition ─────────────────────────
// WFC-05 consolidation: the generic EXTENDED-lifecycle transition endpoint —
// the single entry point for PLANNED->ACTIVE (scheduling), ACTIVE->DUE_SOON/
// DUE/OVERDUE (deadline progression), ->FULFILLED/WAIVED/NOT_APPLICABLE/
// SUPERSEDED (resolution), and ->BREACHED/DISPUTED (contract-obligation
// parity with obligation-tracking-svc). See domain.extendedTransitions for
// the legal-transition table and domain.ExtendedTransitionEvidence for which
// fields each target status requires.

type transitionExtendedRequest struct {
	ObligationStatus string `json:"obligation_status"`
	domain.ExtendedTransitionEvidence
}

func (req transitionExtendedRequest) missingField() string {
	if req.ObligationStatus == "" {
		return "obligation_status"
	}
	return ""
}

// TransitionExtended handles POST /v1/obligations/{obligation_id}/transition.
//
// Response:
//
//	200 → obligation transitioned (or already in the requested status — idempotent no-op)
//	400 → missing/unknown obligation_status
//	404 → obligation_id not found
//	409 → wrong lifecycle model, illegal transition, version mismatch, or missing required evidence for the target status
//	503 → store unavailable
func (h *Handler) TransitionExtended(w http.ResponseWriter, r *http.Request) {
	obligationID := chi.URLParam(r, "obligation_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	var req transitionExtendedRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if field := req.missingField(); field != "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": field})
		return
	}
	if !domain.ExtendedObligationStatuses[req.ObligationStatus] {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error": "invalid_field", "field": "obligation_status",
			"detail": "obligation_status is not a valid EXTENDED-lifecycle status",
		})
		return
	}

	expectedVersion := 0
	if match := r.Header.Get("If-Match"); match != "" {
		match = strings.TrimPrefix(match, "W/")
		match = strings.Trim(match, `"`)
		if v, err := strconv.Atoi(match); err == nil {
			expectedVersion = v
		} else {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_if_match"})
			return
		}
	}

	existing, err := h.store.FindObligationByID(r.Context(), obligationID)
	if err != nil {
		h.writeStoreErr(w, r, "TransitionExtended: lookup failed", err)
		return
	}
	if !h.authorize(w, r, principalID, existing.LegalEntityID, authz.ActionObligationStatusUpdate) {
		return
	}

	updated, transitioned, err := h.store.TransitionExtended(r.Context(), obligationID, req.ObligationStatus,
		expectedVersion, principalID, correlationID, req.ExtendedTransitionEvidence)
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrWrongLifecycleModel):
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "wrong_lifecycle_model"})
		case errors.Is(err, domain.ErrInvalidTransition):
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "invalid_transition"})
		case errors.Is(err, domain.ErrVersionMismatch):
			// 412 as on every other route and as openapi documents; it was 409.
			writeJSON(w, r, http.StatusPreconditionFailed, map[string]string{"error": "version_mismatch",
				"detail": "the obligation changed since it was read; reload"})
		case errors.Is(err, domain.ErrSuccessorRequired):
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "successor_required",
				"detail": "SUPERSEDED needs superseded_by_obligation_id, the obligation that replaces this one (spec §7.1)"})
		case errors.Is(err, domain.ErrSuccessorNotFound):
			writeJSON(w, r, http.StatusUnprocessableEntity, map[string]string{"error": "successor_not_found",
				"detail": err.Error()})
		case errors.Is(err, domain.ErrBreachNoteRequired):
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "breach_note_required",
				"detail": "BREACHED needs breach_note, what was breached"})
		case errors.Is(err, domain.ErrDisputeReasonRequired):
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "dispute_reason_required",
				"detail": "DISPUTED needs dispute_reason"})
		case errors.Is(err, domain.ErrAmbiguousDueDateBasis):
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "ambiguous_due_date_basis",
				"detail": "trigger_description and calculation_method are required to certify a due date"})
		case errors.Is(err, domain.ErrWaiverEvidenceRequired):
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "waiver_evidence_required",
				"detail": "waiver_authority_reference and waiver_reason_code are required"})
		case errors.Is(err, domain.ErrNotApplicableEvidenceRequired):
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "not_applicable_evidence_required",
				"detail": "not_applicable_reason is required"})
		case errors.Is(err, domain.ErrFulfilmentEvidenceRequired):
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "evidence_missing",
				"detail": "FULFILLED needs fulfillment_evidence_ref (R-001 R-INV-14)"})
		default:
			h.writeStoreErr(w, r, "TransitionExtended: store unavailable", err)
		}
		return
	}

	h.log.Info("obligation extended transition",
		zap.String("obligation_id", obligationID),
		zap.String("new_status", req.ObligationStatus),
		zap.Bool("transitioned", transitioned),
		zap.String("correlation_id", correlationID),
	)
	w.Header().Set("ETag", strconv.Quote(strconv.Itoa(updated.Version)))
	writeJSON(w, r, http.StatusOK, updated)
}

// ── POST /v1/obligations/{obligation_id}/workflow ───────────────────────────

type linkWorkflowRequest struct {
	WorkflowID string `json:"workflow_id"`
}

func (req linkWorkflowRequest) missingField() string {
	if req.WorkflowID == "" {
		return "workflow_id"
	}
	return ""
}

// LinkWorkflow handles POST /v1/obligations/{obligation_id}/workflow.
// Links an obligation to a workflow instance.
//
// Response:
//
//	200 → obligation updated with workflow_id
//	400 → missing workflow_id
//	404 → obligation_id not found
//	409 → obligation already linked to a workflow
//	503 → store unavailable
func (h *Handler) LinkWorkflow(w http.ResponseWriter, r *http.Request) {
	obligationID := chi.URLParam(r, "obligation_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	var req linkWorkflowRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if missing := req.missingField(); missing != "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error": "missing_field",
			"field": missing,
		})
		return
	}

	existing, err := h.store.FindObligationByID(r.Context(), obligationID)
	if err != nil {
		h.writeStoreErr(w, r, "LinkWorkflow: lookup failed", err)
		return
	}
	if !h.authorize(w, r, principalID, existing.LegalEntityID, authz.ActionObligationStatusUpdate) {
		return
	}

	if existing.WorkflowID != nil && *existing.WorkflowID != "" {
		writeJSON(w, r, http.StatusConflict, map[string]string{
			"error":       "workflow_already_linked",
			"workflow_id": *existing.WorkflowID,
		})
		return
	}

	updated, err := h.store.UpdateObligationWorkflow(r.Context(), obligationID, req.WorkflowID, principalID, correlationID)
	if err != nil {
		h.writeStoreErr(w, r, "LinkWorkflow: store unavailable", err)
		return
	}

	h.log.Info("obligation linked to workflow",
		zap.String("obligation_id", obligationID),
		zap.String("workflow_id", req.WorkflowID),
		zap.String("correlation_id", correlationID),
	)
	writeJSON(w, r, http.StatusOK, updated)
}

// ── DELETE /v1/obligations/{obligation_id}/workflow ─────────────────────────

// UnlinkWorkflow handles DELETE /v1/obligations/{obligation_id}/workflow.
// Removes the workflow link from an obligation.
//
// Response:
//
//	200 → obligation updated with workflow_id cleared
//	404 → obligation_id not found
//	409 → obligation not linked to a workflow
//	503 → store unavailable
func (h *Handler) UnlinkWorkflow(w http.ResponseWriter, r *http.Request) {
	obligationID := chi.URLParam(r, "obligation_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	existing, err := h.store.FindObligationByID(r.Context(), obligationID)
	if err != nil {
		h.writeStoreErr(w, r, "UnlinkWorkflow: lookup failed", err)
		return
	}
	if !h.authorize(w, r, principalID, existing.LegalEntityID, authz.ActionObligationStatusUpdate) {
		return
	}

	if existing.WorkflowID == nil || *existing.WorkflowID == "" {
		writeJSON(w, r, http.StatusConflict, map[string]string{
			"error": "workflow_not_linked",
		})
		return
	}

	updated, err := h.store.UpdateObligationWorkflow(r.Context(), obligationID, "", principalID, correlationID)
	if err != nil {
		h.writeStoreErr(w, r, "UnlinkWorkflow: store unavailable", err)
		return
	}

	h.log.Info("obligation unlinked from workflow",
		zap.String("obligation_id", obligationID),
		zap.String("correlation_id", correlationID),
	)
	writeJSON(w, r, http.StatusOK, updated)
}

// ── POST /v1/obligations/{obligation_id}/filing-requirements ───────────────

type createFilingRequirementRequest struct {
	FilingRequirementID string `json:"filing_requirement_id,omitempty"`
	FilingType          string `json:"filing_type"`
	FilingAuthority     string `json:"filing_authority"`
	SubmissionChannel   string `json:"submission_channel"`

	// ── filing-tracker-svc parity (migration 000013), all optional ────────
	JurisdictionID string     `json:"jurisdiction_id,omitempty"`
	PeriodKey      string     `json:"period_key,omitempty"`
	DueDate        *time.Time `json:"due_date,omitempty"`
}

func (req createFilingRequirementRequest) missingField() string {
	switch {
	case req.FilingType == "":
		return "filing_type"
	case req.FilingAuthority == "":
		return "filing_authority"
	case req.SubmissionChannel == "":
		return "submission_channel"
	default:
		return ""
	}
}

// CreateFilingRequirement handles
// POST /v1/obligations/{obligation_id}/filing-requirements.
//
// Response:
//
//	201 → filing requirement created
//	400 → missing required field
//	404 → obligation_id not found
//	503 → store unavailable
func (h *Handler) CreateFilingRequirement(w http.ResponseWriter, r *http.Request) {
	obligationID := chi.URLParam(r, "obligation_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	var req createFilingRequirementRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if missing := req.missingField(); missing != "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error": "missing_field",
			"field": missing,
		})
		return
	}

	// The parent obligation carries the legal entity this filing is authorized
	// against — a filing requirement has no entity of its own.
	parent, err := h.store.FindObligationByID(r.Context(), obligationID)
	if err != nil {
		h.writeStoreErr(w, r, "CreateFilingRequirement: lookup failed", err)
		return
	}
	if !h.authorize(w, r, principalID, parent.LegalEntityID, authz.ActionFilingRequirementAdd) {
		return
	}

	// Idempotency-Key (03 §3.7): this route used to ignore it, so the same key
	// with a different body made a second requirement (live test 21 Dec 2026).
	// The hash covers the obligation and the decoded request, so a retry of
	// the same request matches however its JSON was spaced.
	key := idempotencyKeyOf(r)
	var requestHash string
	if key != "" {
		canonical, _ := json.Marshal(req)
		requestHash = store.ComputeRequestHash(append([]byte(obligationID+"|"), canonical...))
		replayed, resourceID, resourceType, err := h.store.CheckIdempotencyKey(r.Context(), key, requestHash)
		if err != nil {
			h.writeStoreErr(w, r, "CreateFilingRequirement: idempotency check failed", err)
			return
		}
		if replayed {
			if resourceType != "filing_requirement" {
				writeJSON(w, r, http.StatusConflict, map[string]string{"error": "idempotency_key_conflict",
					"detail": "idempotency key already used for a different resource type"})
				return
			}
			existing, err := h.store.FindFilingRequirement(r.Context(), obligationID, resourceID)
			if err != nil {
				h.writeStoreErr(w, r, "CreateFilingRequirement: replay lookup failed", err)
				return
			}
			writeJSON(w, r, http.StatusOK, existing)
			return
		}
	}

	f, err := h.store.CreateFilingRequirement(r.Context(), domain.CreateFilingRequirementParams{
		FilingRequirementID: req.FilingRequirementID,
		ObligationID:        obligationID,
		FilingType:          req.FilingType,
		FilingAuthority:     req.FilingAuthority,
		SubmissionChannel:   req.SubmissionChannel,
		JurisdictionID:      req.JurisdictionID,
		PeriodKey:           req.PeriodKey,
		DueDate:             req.DueDate,
	})
	if err != nil {
		h.writeStoreErr(w, r, "CreateFilingRequirement: store unavailable", err)
		return
	}
	if key != "" {
		if err := h.store.StoreIdempotencyKey(r.Context(), key, requestHash, f.FilingRequirementID, "filing_requirement"); err != nil {
			h.log.Error("CreateFilingRequirement: failed to store idempotency key",
				zap.String("filing_requirement_id", f.FilingRequirementID), zap.Error(err))
		}
	}

	h.log.Info("filing requirement created",
		zap.String("obligation_id", obligationID),
		zap.String("filing_requirement_id", f.FilingRequirementID),
		zap.String("correlation_id", correlationID),
	)
	w.Header().Set("Location", "/v1/obligations/"+obligationID+"/filing-requirements/"+f.FilingRequirementID)
	writeJSON(w, r, http.StatusCreated, f)
}

// ── GET /v1/obligations/{obligation_id}/filing-requirements ────────────────

// ListFilingRequirements handles
// GET /v1/obligations/{obligation_id}/filing-requirements.
// Supports cursor paging (API-4).
//
// Response:
//
//	200 → JSON array of FilingRequirement (may be empty)
//	404 → obligation_id not found
//	403 → principal holds no FILING_REQUIREMENT_READ grant on the entity
//	503 → store unavailable
func (h *Handler) ListFilingRequirements(w http.ResponseWriter, r *http.Request) {
	obligationID := chi.URLParam(r, "obligation_id")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	parent, err := h.store.FindObligationByID(r.Context(), obligationID)
	if err != nil {
		h.writeStoreErr(w, r, "ListFilingRequirements: lookup failed", err)
		return
	}

	if !h.authorize(w, r, principalID, parent.LegalEntityID, authz.ActionFilingRequirementRead) {
		return
	}
	limit, offset, ok := parsePaging(w, r)
	if !ok {
		return
	}

	filter := domain.ListFilingRequirementsFilter{
		ObligationID: obligationID,
		Limit:        limit,
		Offset:       offset,
	}

	if c := r.URL.Query().Get("cursor"); c != "" {
		at, id, ok := decodeCursor(c)
		if !ok || offset != 0 {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "cursor",
				"detail": "cursor must be a next_cursor this endpoint returned, and cannot be combined with offset"})
			return
		}
		filter.AfterCreatedAt, filter.AfterID = &at, id
	}

	results, err := h.store.ListFilingRequirements(r.Context(), filter)
	if err != nil {
		h.writeStoreErr(w, r, "ListFilingRequirements: store unavailable", err)
		return
	}

	if results == nil {
		results = []*domain.FilingRequirement{}
	}
	if len(results) == limit {
		last := results[len(results)-1]
		next := encodeCursor(last.CreatedAt, last.FilingRequirementID)
		nq := r.URL.Query()
		nq.Set("cursor", next)
		nq.Del("offset")
		w.Header().Set("X-Next-Cursor", next)
		w.Header().Set("Link", "<"+r.URL.Path+"?"+nq.Encode()+`>; rel="next"`)
	}
	writeJSON(w, r, http.StatusOK, results)
}

// writeJSON serialises v as JSON and writes it to w with the given status code.
// If status >= 400 and v is a map with an "error" key, it renders an RFC 9457
// problem+json via apicontract.WriteProblem instead.
func writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	if status >= 400 {
		var m map[string]any
		switch t := v.(type) {
		case map[string]any:
			m = t
		case map[string]string:
			m = make(map[string]any, len(t))
			for k, s := range t {
				m[k] = s
			}
		}
		if code, _ := m["error"].(string); code != "" {
			// error becomes code, detail (or the offending field) becomes
			// detail, and every other member (obligation_id, header_value, …)
			// stays on the problem as an extension member.
			p := apicontract.Problem{Status: status, Code: code, Extra: map[string]any{}}
			p.Detail, _ = m["detail"].(string)
			if p.Detail == "" {
				p.Detail, _ = m["field"].(string)
			}
			for k, val := range m {
				if k != "error" && k != "detail" {
					p.Extra[k] = val
				}
			}
			apicontract.WriteProblem(w, r, p)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		_ = err
	}
}

// mapObligationToEvidence maps an obligation_type to evidence-requirements-svc
// domain_code and action_type. This is a configurable mapping that should
// eventually be data-driven, but for now uses a simple hardcoded map.
func mapObligationToEvidence(obligationType string) (domainCode, actionType string) {
	// Mapping from obligation_type to (domain_code, action_type)
	// These should match the evidence-requirements-svc catalogue
	switch obligationType {
	case "FILING":
		return "TAX", "FILING_SUBMIT"
	case "TAX_PAYMENT":
		return "TAX", "TAX_PAYMENT_POST"
	case "REGULATORY_REPORT":
		return "LEGAL", "REGULATORY_REPORT_FILE"
	case "PAYROLL_FILING":
		return "WORKFORCE", "PAYROLL_FILING_SUBMIT"
	case "HR_COMPLIANCE":
		return "WORKFORCE", "HR_COMPLIANCE_CERTIFY"
	case "FINANCIAL_STATEMENT":
		return "FINANCE", "FINANCIAL_STATEMENT_APPROVE"
	case "AUDIT_COMPLIANCE":
		return "FINANCE", "AUDIT_COMPLIANCE_COMPLETE"
	case "CONTRACT_OBLIGATION":
		return "COMMERCIAL", "CONTRACT_OBLIGATION_FULFILL"
	default:
		// Unknown obligation type - skip evidence check
		return "", ""
	}
}

// unmetToStrings converts unmet evidence items to string slice for logging.
func unmetToStrings(unmet []evidencereq.Unmet) []string {
	result := make([]string, len(unmet))
	for i, u := range unmet {
		result[i] = u.EvidenceType + ": " + u.Reason
	}
	return result
}

// WithSplitActions sets LEGAL_SPLIT_ACTIONS_ENFORCED (ZS-LEG-DEC-083 E5): false enforces the legacy action of each split
// route, true the distinct action instead of it. See authz.SplitRoutes.
func (h *Handler) WithSplitActions(enforced bool) *Handler {
	h.splitActions = enforced
	return h
}
