package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	authzpkg "zoiko.io/retention-registry-svc/internal/authz"
	"zoiko.io/retention-registry-svc/internal/domain"
	svcenvelope "zoiko.io/retention-registry-svc/internal/envelope"
	"zoiko.io/retention-registry-svc/internal/events"
	svcmiddleware "zoiko.io/retention-registry-svc/internal/middleware"
	"zoiko.io/retention-registry-svc/internal/outbox"
	"zoiko.io/retention-registry-svc/internal/store"
)

const platformScopeID = "00000000-0000-0000-0000-00000000f001"

const (
	RetentionPolicyCreate = "RETENTION_POLICY_CREATE"
	LegalHoldCreate       = "LEGAL_HOLD_CREATE"
	LegalHoldRelease      = "LEGAL_HOLD_RELEASE"
	LegalHoldRead         = "LEGAL_HOLD_READ"
)

type AuthzChecker interface {
	CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error
}

type Handler struct {
	store     store.Store
	publisher events.Publisher
	authz     AuthzChecker
	logger    *zap.Logger
}

func New(st store.Store, pub events.Publisher, az AuthzChecker, logger *zap.Logger) *Handler {
	return &Handler{store: st, publisher: pub, authz: az, logger: logger}
}

func (h *Handler) requirePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		writeError(w, http.StatusUnauthorized, "X-Principal-Id header is required")
		return "", false
	}
	return principalID, true
}

// resolveTenantScope returns the tenant dimension for the resolve read,
// taken from the verified X-Tenant-Id rather than the caller's query
// string.
//
// Resolve used to read ?tenant_id= directly with no authorization, so any
// caller could ask what retention rules and — more sensitively — what legal
// holds applied to any tenant's record class. A hold is evidence of
// litigation or investigation.
//
// A NIL return is legitimate and is NOT the fail-closed case, which makes
// this service behave like kill-switch-registry-svc rather than
// evidence-manifest-svc. A nil tenant means "the platform-level question",
// and under migration 000002's policy a caller with no verified tenant
// still sees every tenant_id IS NULL row — platform-wide retention rules
// and platform-wide holds — and nobody's tenant-specific ones. Hiding those
// is precisely the failure that would permit deleting records under a
// platform-wide hold, so middleware.TenantContext stays permissive here.
//
// A ?tenant_id= that disagrees with the verified header is refused rather
// than ignored.
func (h *Handler) resolveTenantScope(w http.ResponseWriter, r *http.Request, declared string) (*string, bool) {
	verified := svcmiddleware.TenantFromContext(r.Context())
	if declared != "" {
		if _, err := uuid.Parse(declared); err != nil {
			writeError(w, http.StatusBadRequest, "invalid tenant_id: must be a valid UUID")
			return nil, false
		}
	}
	if verified != "" {
		if _, err := uuid.Parse(verified); err != nil {
			writeError(w, http.StatusBadRequest, "invalid tenant_id: must be a valid UUID")
			return nil, false
		}
	}
	if declared != "" && declared != verified {
		writeError(w, http.StatusForbidden,
			"tenant_id does not match the verified X-Tenant-Id")
		return nil, false
	}
	return strPtrOrNil(verified), true
}

// checkBodyTenant validates a tenant_id supplied in a create-policy/create-hold
// body against the verified X-Tenant-Id, and writes the refusal itself.
//
// A body tenant_id is never a source of tenant identity: it may only AGREE with
// the verified header. It is refused when malformed (400), when it disagrees
// with the verified tenant (403), and also when there is NO verified tenant at
// all (403) — there is nothing for it to agree with. That last case used to pass
// this check, reach authorization, and then fail at the database's row-level
// security WITH CHECK as an opaque 500. RLS is unchanged and remains the
// backstop; this only makes the client error deterministic and ahead of it.
//
// An empty body tenant_id (a platform-wide policy or hold) is always acceptable
// here; whether the caller may act at platform scope is the authorization
// check's job, and middleware.TenantContext stays permissive on purpose.
func (h *Handler) checkBodyTenant(w http.ResponseWriter, r *http.Request, bodyTenant string) bool {
	if bodyTenant == "" {
		return true
	}
	if _, err := uuid.Parse(bodyTenant); err != nil {
		writeError(w, http.StatusBadRequest, "invalid tenant_id: must be a valid UUID")
		return false
	}
	verified := svcmiddleware.TenantFromContext(r.Context())
	if verified == "" {
		writeError(w, http.StatusForbidden, "tenant_id requires a matching verified X-Tenant-Id")
		return false
	}
	if bodyTenant != verified {
		writeError(w, http.StatusForbidden, "tenant_id does not match the verified X-Tenant-Id")
		return false
	}
	return true
}

func (h *Handler) authorize(w http.ResponseWriter, r *http.Request, principalID, tenantID, actionType string) bool {
	return h.authorizePrincipal(w, r, principalID, tenantID, actionType, "not authorized to perform this action")
}

// authorizePrincipal checks actionType for a given principalID against tenantID's scope
// (or platform scope if tenantID is empty) and emits a customized forbidden message if denied.
func (h *Handler) authorizePrincipal(w http.ResponseWriter, r *http.Request, principalID, tenantID, actionType, deniedMsg string) bool {
	scope := platformScopeID
	if tenantID != "" {
		// authorization-svc answers only for a real legal entity or the platform
		// scope: a tenant id as the scope is refused 403 tenant_scope_mismatch,
		// which this client reports as "unavailable", so no tenant-scoped hold or
		// rule could ever be written. A tenant-scoped action is therefore
		// authorized against the legal entity the caller acts for. authorization-svc
		// itself checks that the entity belongs to the verified tenant and that
		// the caller holds the grant there; this service only names the entity.
		entity := strings.TrimSpace(r.Header.Get("X-Legal-Entity-Id"))
		if _, err := uuid.Parse(entity); err != nil {
			writeError(w, http.StatusBadRequest,
				"X-Legal-Entity-Id is required for tenant-scoped retention actions: name the legal entity you act for")
			return false
		}
		scope = entity
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, scope, actionType); err != nil {
		if errors.Is(err, authzpkg.ErrAuthorizationDenied) {
			msg := "not authorized to perform this action"
			if deniedMsg != "" {
				msg = deniedMsg
			}
			writeError(w, http.StatusForbidden, msg)
		} else {
			writeError(w, http.StatusServiceUnavailable, "authorization service unavailable")
		}
		return false
	}
	return true
}

func RegisterRoutes(r chi.Router, h *Handler) {
	r.Route("/v1/retention-policies", func(r chi.Router) {
		r.Post("/", h.CreateRetentionPolicy)
		r.Get("/", h.ListRetentionPolicies)
	})
	r.Route("/v1/legal-holds", func(r chi.Router) {
		r.Post("/", h.CreateLegalHold)
		r.Get("/", h.ListLegalHolds)
		// Before /{id}, or "summary" would be read as a hold id.
		r.Get("/summary", h.HoldSummary)
		r.Get("/{id}", h.GetLegalHold)
		r.Get("/{id}/events", h.ListHoldEvents)
		r.Post("/{id}/release", h.ReleaseLegalHold)

		// Lifecycle. A draft protects nothing until a different principal approves it;
		// a release that has been requested keeps protecting until it is made.
		r.Post("/{id}/submit", h.holdCommand(domain.CmdSubmit, LegalHoldCreate, "legal_hold.submitted"))
		r.Post("/{id}/approve", h.holdCommand(domain.CmdApprove, LegalHoldApprove, "legal_hold.engaged"))
		r.Post("/{id}/void", h.holdCommand(domain.CmdVoid, LegalHoldCreate, "legal_hold.voided"))
		r.Post("/{id}/release-request", h.holdCommand(domain.CmdRequestRelease, LegalHoldRelease, "legal_hold.release_requested"))
		r.Post("/{id}/release-reject", h.holdCommand(domain.CmdRejectRelease, LegalHoldRelease, "legal_hold.release_rejected"))
		r.Post("/{id}/review", h.ReviewLegalHold)

		// Preservation targets, their receipts, and amendment of what a hold says.
		r.Post("/{id}/amend", h.AmendLegalHold)
		r.Get("/{id}/targets", h.ListHoldTargets)
		r.Post("/{id}/targets", h.AddHoldTarget)
		r.Post("/{id}/targets/{target_id}/receipt", h.RecordTargetReceipt)
	})
	r.Get("/v1/retention/resolve", h.Resolve)
}

func strPtrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// CreateRetentionPolicy handles POST /v1/retention-policies.
func (h *Handler) CreateRetentionPolicy(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateRetentionPolicyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.RecordClass == "" || req.LegalRegulatoryBasis == "" || req.EffectiveFrom == "" {
		writeError(w, http.StatusBadRequest, "record_class, legal_regulatory_basis, and effective_from are required")
		return
	}
	if req.MinRetentionDays <= 0 {
		writeError(w, http.StatusBadRequest, "min_retention_days must be positive")
		return
	}
	effectiveFrom, err := time.Parse(time.RFC3339, req.EffectiveFrom)
	if err != nil {
		writeError(w, http.StatusBadRequest, "effective_from must be RFC3339")
		return
	}

	if !h.checkBodyTenant(w, r, req.TenantID) {
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, r, principalID, req.TenantID, RetentionPolicyCreate) {
		return
	}

	correlationID := r.Header.Get("X-Correlation-ID")
	if env, ok := svcenvelope.FromContext(r.Context()); ok && env.CorrelationID != "" {
		correlationID = env.CorrelationID
	}

	p := &domain.RetentionPolicy{
		RetentionPolicyID:    uuid.NewString(),
		RecordClass:          req.RecordClass,
		JurisdictionCode:     strPtrOrNil(req.JurisdictionCode),
		TenantID:             strPtrOrNil(req.TenantID),
		MinRetentionDays:     req.MinRetentionDays,
		MaxRetentionDays:     req.MaxRetentionDays,
		LegalRegulatoryBasis: req.LegalRegulatoryBasis,
		SourceRightsBasis:    strPtrOrNil(req.SourceRightsBasis),
		PrivacyBasis:         strPtrOrNil(req.PrivacyBasis),
		PolicyStatus:         "ACTIVE",
		EffectiveFrom:        effectiveFrom,
		CreatedAt:            time.Now().UTC(),
		CreatedByPrincipalID: principalID,
	}

	outboxEvt := outbox.Event{
		AggregateType: "RetentionPolicy",
		AggregateID:   p.RetentionPolicyID,
		EventType:     "retention_policy.created",
		Payload: events.Event{
			EventID:       "evt-" + uuid.New().String(),
			EventType:     "retention_policy.created",
			EventVersion:  "1.0",
			SchemaVersion: "1.0",
			SourceService: "retention-registry-svc",
			EntityID:      p.RetentionPolicyID,
			TenantID:      req.TenantID,
			Jurisdiction:  req.JurisdictionCode,
			ActorID:       principalID,
			CorrelationID: correlationID,
			OccurredAt:    p.CreatedAt,
			Payload:       p,
		},
		CorrelationID: correlationID,
		TenantID:      strPtrOrNil(req.TenantID),
	}

	if err := h.store.CreateRetentionPolicy(r.Context(), p, outboxEvt); err != nil {
		h.logger.Error("create retention policy failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to create retention policy")
		return
	}

	// outboxEvt above already carries this exact event, inserted atomically
	// with the domain row and delivered reliably by the outbox relay. A
	// direct h.publisher.Publish call used to run here too — not as a
	// fallback (its own error was discarded, so nothing depended on whether
	// it succeeded), but unconditionally alongside the outbox, so a
	// consumer received retention_policy.created twice on the common case
	// where both sends succeeded. Removed; the outbox is the only delivery
	// path now, same as ReleaseLegalHold's.
	writeJSON(w, http.StatusCreated, p)
}

// CreateLegalHold handles POST /v1/legal-holds.
func (h *Handler) CreateLegalHold(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateLegalHoldRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.ScopeDescription == "" || req.Authority == "" {
		writeError(w, http.StatusBadRequest, "scope_description and authority are required")
		return
	}

	if !h.checkBodyTenant(w, r, req.TenantID) {
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, r, principalID, req.TenantID, LegalHoldCreate) {
		return
	}

	correlationID := r.Header.Get("X-Correlation-ID")
	if env, ok := svcenvelope.FromContext(r.Context()); ok && env.CorrelationID != "" {
		correlationID = env.CorrelationID
	}

	if req.ReviewCadenceDays != nil && (*req.ReviewCadenceDays < 1 || *req.ReviewCadenceDays > 3650) {
		writeError(w, http.StatusBadRequest, "review_cadence_days must be between 1 and 3650")
		return
	}

	now := time.Now().UTC()
	status, eventType := domain.HoldStatusActive, "legal_hold.engaged"
	if req.AsDraft {
		// A draft protects nothing, so it must not announce a hold. Consumers that act
		// on legal_hold.engaged act when the hold is approved, not before.
		status, eventType = domain.HoldStatusDraft, "legal_hold.draft_created"
	}
	hld := &domain.LegalHold{
		LegalHoldID:          uuid.NewString(),
		ScopeDescription:     req.ScopeDescription,
		CustodiansObjects:    req.CustodiansObjects,
		Authority:            req.Authority,
		RecordClass:          strPtrOrNil(req.RecordClass),
		TenantID:             strPtrOrNil(req.TenantID),
		EntityRef:            strPtrOrNil(req.EntityRef),
		HoldStatus:           status,
		StartedAt:            now,
		CreatedAt:            now,
		CreatedByPrincipalID: principalID,
		MatterRef:            strPtrOrNil(strings.TrimSpace(req.MatterRef)),
		Title:                strPtrOrNil(strings.TrimSpace(req.Title)),
		OwnerPrincipalID:     strPtrOrNil(strings.TrimSpace(req.OwnerPrincipalID)),
		ReviewCadenceDays:    req.ReviewCadenceDays,
		Revision:             1,
		ScopeRevision:        1,
	}
	if status == domain.HoldStatusActive {
		hld.ActivatedAt = &now
		if req.ReviewCadenceDays != nil {
			next := now.AddDate(0, 0, *req.ReviewCadenceDays)
			hld.NextReviewAt = &next
		}
	}

	outboxEvt := outbox.Event{
		AggregateType: "LegalHold",
		AggregateID:   hld.LegalHoldID,
		EventType:     eventType,
		Payload: events.Event{
			EventID:       "evt-" + uuid.New().String(),
			EventType:     eventType,
			EventVersion:  "1.0",
			SchemaVersion: "1.0",
			SourceService: "retention-registry-svc",
			EntityID:      hld.LegalHoldID,
			TenantID:      req.TenantID,
			ActorID:       principalID,
			CorrelationID: correlationID,
			OccurredAt:    hld.CreatedAt,
			Payload:       hld,
		},
		CorrelationID: correlationID,
		TenantID:      strPtrOrNil(req.TenantID),
	}

	if err := h.store.CreateLegalHold(r.Context(), hld, outboxEvt); err != nil {
		h.logger.Error("create legal hold failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to create legal hold")
		return
	}

	// See CreateRetentionPolicy's comment: outboxEvt already delivers this
	// event reliably; the direct publish that used to run here duplicated it.
	writeJSON(w, http.StatusCreated, hld)
}

// GetLegalHold handles GET /v1/legal-holds/{id}.
//
// This route used to have no identity check of any kind: it called
// FindLegalHoldByID(id) with no principal, tenant or authorization, so anything
// that could reach the port could read any hold in any tenant by id. A hold
// names the court or regulator that ordered the freeze, the matter, and the
// custodians holding the evidence.
//
// It now applies two gates, in this order:
//
//  1. Identity and tenant scope. A verified principal (401 if absent) and a
//     verified tenant (401 if absent) are required, and the store read is scoped
//     to that tenant. A hold in another tenant, or an id that does not exist,
//     both answer 404 — indistinguishable, so a probe cannot confirm that an id
//     exists. Platform-wide holds (tenant_id NULL) are readable by every tenant.
//  2. Action grant. The caller must hold LEGAL_HOLD_READ at the hold's own scope
//     (its tenant, or the platform scope for a platform-wide hold): 403 if
//     denied, 503 if authorization-svc cannot be reached (fail closed).
//
// The fetch comes first and the authorization second, matching ReleaseLegalHold:
// authorizing against a caller-supplied scope before the tenant-scoped fetch
// would let a caller nominate an entity they hold a grant for and probe for
// holds outside it.
//
// The LEGAL_HOLD_READ gate is implemented behavior, but the audit file does not
// list it as a requirement of this route, so it is tracked as a documentation
// alignment question rather than as settled contract.
func (h *Handler) GetLegalHold(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	id := chi.URLParam(r, "id")
	hld, err := h.store.FindLegalHoldByID(r.Context(), id, tenantID)
	if err != nil {
		if errors.Is(err, domain.ErrLegalHoldNotFound) {
			writeError(w, http.StatusNotFound, "legal hold not found")
			return
		}
		if errors.Is(err, domain.ErrTenantMissing) {
			writeError(w, http.StatusUnauthorized, "X-Tenant-Id header is required")
			return
		}
		h.logger.Error("get legal hold failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to get legal hold")
		return
	}

	scope := ""
	if hld.TenantID != nil {
		scope = *hld.TenantID
	}
	if !h.authorize(w, r, principalID, scope, LegalHoldRead) {
		return
	}

	writeJSON(w, http.StatusOK, hld)
}

// ListRetentionPolicies handles GET /v1/retention-policies.
//
// This service had no list endpoint at all — only create, and resolve for one
// record class at a time. Resolve answers "may I delete this particular thing";
// it cannot answer "what retention rules is this tenant operating under", which
// is the question an operator or auditor actually opens a console to ask.
func (h *Handler) ListRetentionPolicies(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	q := r.URL.Query()
	status := q.Get("policy_status")
	if status != "" && status != "ACTIVE" && status != "SUPERSEDED" && status != "RETIRED" {
		// Refused rather than ignored. A misspelled filter that is silently
		// dropped returns the whole register and reads as "no filter applied";
		// one that is silently honoured as "match nothing" reads as "this tenant
		// has no policies". Both mislead, in opposite directions.
		writeError(w, http.StatusBadRequest, "policy_status must be ACTIVE, SUPERSEDED or RETIRED")
		return
	}

	limit, offset, ok := pageParams(w, r)
	if !ok {
		return
	}

	policies, err := h.store.ListRetentionPolicies(r.Context(), domain.RetentionPolicyFilter{
		CallerTenantID: tenantID,
		RecordClass:    q.Get("record_class"),
		PolicyStatus:   status,
		Limit:          limit,
		Offset:         offset,
	})
	if err != nil {
		if errors.Is(err, domain.ErrInvalidFilter) {
			writeError(w, http.StatusBadRequest, "limit must be 1-500 and offset must not be negative")
			return
		}
		h.logger.Error("list retention policies failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to list retention policies")
		return
	}
	writeJSON(w, http.StatusOK, policies)
}

// ListLegalHolds handles GET /v1/legal-holds.
//
// The register an operator needs before believing any deletion is safe: an
// active hold overrides every retention policy, and without this endpoint the
// only way to discover one was to already know its id.
func (h *Handler) ListLegalHolds(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	q := r.URL.Query()
	status := q.Get("hold_status")
	if status != "" && status != "ACTIVE" && status != "RELEASED" {
		writeError(w, http.StatusBadRequest, "hold_status must be ACTIVE or RELEASED")
		return
	}

	limit, offset, ok := pageParams(w, r)
	if !ok {
		return
	}

	holds, err := h.store.ListLegalHolds(r.Context(), domain.LegalHoldFilter{
		CallerTenantID: tenantID,
		HoldStatus:     status,
		RecordClass:    q.Get("record_class"),
		Limit:          limit,
		Offset:         offset,
	})
	if err != nil {
		if errors.Is(err, domain.ErrInvalidFilter) {
			writeError(w, http.StatusBadRequest, "limit must be 1-500 and offset must not be negative")
			return
		}
		h.logger.Error("list legal holds failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to list legal holds")
		return
	}
	writeJSON(w, http.StatusOK, holds)
}

// requireTenant reads the gateway-verified tenant scope.
//
// An absent header is 401, never a default. Defaulting it is how a dropped
// header becomes an unscoped read of every tenant's legal holds — the exact
// shape of document-vault-svc's tenant filter that "switched itself off when the
// header was absent".
func (h *Handler) requireTenant(w http.ResponseWriter, r *http.Request) (string, bool) {
	tenantID := r.Header.Get("X-Tenant-Id")
	if tenantID == "" {
		writeError(w, http.StatusUnauthorized, "X-Tenant-Id header is required")
		return "", false
	}
	return tenantID, true
}

// pageParams parses AND range-checks limit/offset.
//
// The range check belongs here and not only in the Postgres store. It was
// briefly in the store alone, and a stub Store implementation then accepted
// ?limit=5000 and answered 200 — validating a REQUEST parameter inside one
// persistence implementation means every other implementation, and every test
// double, silently disagrees about what the API accepts. The store keeps its own
// bounds check as defence in depth for callers that reach it directly.
//
// A non-numeric value is refused rather than treated as absent, and an
// out-of-range one is refused rather than clamped: a caller who asked for 5000
// rows and silently received 500 would read a truncated register as a complete
// one.
func pageParams(w http.ResponseWriter, r *http.Request) (int, int, bool) {
	// limit 0 means "not supplied, use the store default". An explicitly
	// supplied limit=0 is a request for no rows, which is a mistake rather than
	// an intent, so presence is tracked separately from value — otherwise the
	// absent sentinel and a real 0 are indistinguishable.
	limit, offset := 0, 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "limit must be an integer")
			return 0, 0, false
		}
		if v < 1 || v > 500 {
			writeError(w, http.StatusBadRequest, "limit must be between 1 and 500")
			return 0, 0, false
		}
		limit = v
	}
	if raw := r.URL.Query().Get("offset"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "offset must be an integer")
			return 0, 0, false
		}
		if v < 0 {
			writeError(w, http.StatusBadRequest, "offset must not be negative")
			return 0, 0, false
		}
		offset = v
	}
	return limit, offset, true
}

// ReleaseLegalHold handles POST /v1/legal-holds/{id}/release — doc7 §J3's
// "release approval". Legal only from ACTIVE.
func (h *Handler) ReleaseLegalHold(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	var req domain.ReleaseLegalHoldRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.ReleaseApprovedByPrincipalID == "" {
		writeError(w, http.StatusBadRequest, "release_approved_by_principal_id is required")
		return
	}

	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	// Scoped by the caller's verified tenant, so a hold in another tenant is a
	// 404 here and the authorize call below never sees it. The authorization
	// check against the hold's own tenant remains the real gate; this stops the
	// lookup that feeds it from reading across tenants in the first place.
	existing, err := h.store.FindLegalHoldByID(r.Context(), id, tenantID)
	if err != nil {
		if errors.Is(err, domain.ErrLegalHoldNotFound) {
			writeError(w, http.StatusNotFound, "legal hold not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to fetch legal hold")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if principalID == req.ReleaseApprovedByPrincipalID {
		writeError(w, http.StatusForbidden, "maker-checker violation: principal cannot approve their own legal hold release")
		return
	}
	scope := ""
	if existing.TenantID != nil {
		scope = *existing.TenantID
	}
	if !h.authorize(w, r, principalID, scope, LegalHoldRelease) {
		return
	}
	if !h.authorizePrincipal(w, r, req.ReleaseApprovedByPrincipalID, scope, LegalHoldRelease, "approver is not authorized to release legal hold") {
		return
	}

	correlationID := r.Header.Get("X-Correlation-ID")
	if env, ok := svcenvelope.FromContext(r.Context()); ok && env.CorrelationID != "" {
		correlationID = env.CorrelationID
	}

	tenantForEvent := ""
	if existing.TenantID != nil {
		tenantForEvent = *existing.TenantID
	}

	outboxEvt := outbox.Event{
		AggregateType: "LegalHold",
		AggregateID:   id,
		EventType:     "legal_hold.released",
		Payload: events.Event{
			EventID:       "evt-" + uuid.New().String(),
			EventType:     "legal_hold.released",
			EventVersion:  "1.0",
			SchemaVersion: "1.0",
			SourceService: "retention-registry-svc",
			EntityID:      id,
			TenantID:      tenantForEvent,
			ActorID:       principalID,
			CorrelationID: correlationID,
			OccurredAt:    time.Now().UTC(),
			Payload: map[string]interface{}{
				"legal_hold_id":                   id,
				"tenant_id":                       tenantForEvent,
				"released_by_principal_id":        principalID,
				"release_approved_by_principal_id": req.ReleaseApprovedByPrincipalID,
				"status":                          "RELEASED",
			},
		},
		CorrelationID: correlationID,
		TenantID:      existing.TenantID,
	}

	released, err := h.store.ReleaseLegalHold(r.Context(), id, tenantID, principalID, req.ReleaseApprovedByPrincipalID, outboxEvt)
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrLegalHoldNotFound):
			writeError(w, http.StatusNotFound, "legal hold not found")
		case errors.Is(err, domain.ErrHoldNotActive):
			writeError(w, http.StatusConflict, "legal hold is not currently active")
		case errors.Is(err, domain.ErrHoldSelfDecision):
			writeError(w, http.StatusForbidden, "maker-checker violation: the principal who requested this release cannot make it")
		default:
			h.logger.Error("release legal hold failed", zap.Error(err))
			writeError(w, http.StatusInternalServerError, "failed to release legal hold")
		}
		return
	}

	// See CreateRetentionPolicy's comment: outboxEvt already delivers this
	// event reliably; the direct publish that used to run here duplicated it.
	writeJSON(w, http.StatusOK, released)
}

// Resolve handles GET /v1/retention/resolve?record_class=&jurisdiction_code=&tenant_id=&entity_ref=
// — the check every caller makes before deleting/exporting/migrating a
// record. No authz gate: a read-only check every service needs cheaply
// and often, same posture as kill-switch-registry-svc's resolve endpoint.
func (h *Handler) Resolve(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	recordClass := q.Get("record_class")
	if recordClass == "" {
		writeError(w, http.StatusBadRequest, "record_class is required")
		return
	}
	jurisdictionCode := strPtrOrNil(q.Get("jurisdiction_code"))
	entityRef := strPtrOrNil(q.Get("entity_ref"))

	tenantID, ok := h.resolveTenantScope(w, r, q.Get("tenant_id"))
	if !ok {
		return
	}

	result, err := h.store.Resolve(r.Context(), recordClass, jurisdictionCode, tenantID, entityRef)
	if err != nil {
		h.logger.Error("resolve retention failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to resolve retention")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
