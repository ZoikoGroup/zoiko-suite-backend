// Package handler exposes evidence-manifest-svc's REST API.
package handler

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/evidence-manifest-svc/internal/aggregator"
	authzpkg "zoiko.io/evidence-manifest-svc/internal/authz"
	"zoiko.io/evidence-manifest-svc/internal/domain"
	svcmiddleware "zoiko.io/evidence-manifest-svc/internal/middleware"
)

type Store interface {
	// CompleteManifest persists a GENERATED manifest, all its records and its
	// outbox event in one transaction (all-or-nothing). RecordFailedManifest
	// persists a FAILED manifest with its reason in one statement. Neither
	// leaves a PENDING manifest behind.
	CompleteManifest(ctx context.Context, m *domain.EvidenceManifest, records []domain.ManifestRecord, correlationID string) (*domain.EvidenceManifest, error)
	RecordFailedManifest(ctx context.Context, m *domain.EvidenceManifest, reason string) (*domain.EvidenceManifest, error)
	FindManifestByID(ctx context.Context, manifestID string) (*domain.EvidenceManifest, error)
	ListManifests(ctx context.Context, legalEntityID string, limit, offset int) ([]domain.EvidenceManifest, error)
	// ListManifestLegalEntities / ListManifestsForEntities back the list route
	// when the caller names no legal entity: each entity is authorized on its
	// own and only the readable ones are listed.
	ListManifestLegalEntities(ctx context.Context) ([]string, error)
	ListManifestsForEntities(ctx context.Context, legalEntityIDs []string, limit, offset int) ([]domain.EvidenceManifest, error)
	ListRecords(ctx context.Context, manifestID string) ([]domain.ManifestRecord, error)

	// AUD-03 Audit Population — see internal/store/population_store.go's
	// own doc comments for the enforcement mechanisms.
	DefinePopulation(ctx context.Context, params domain.DefinePopulationParams) (*domain.AuditPopulation, bool, error)
	GetAuditPopulation(ctx context.Context, tenantID, populationID string) (*domain.AuditPopulation, error)
	ListAuditPopulationsByEngagement(ctx context.Context, tenantID, engagementID string) ([]*domain.AuditPopulation, error)
	BuildPopulation(ctx context.Context, params domain.BuildPopulationParams) (*domain.AuditPopulation, bool, error)
	ValidatePopulation(ctx context.Context, params domain.ValidatePopulationParams) (*domain.AuditPopulation, bool, error)
	FreezePopulation(ctx context.Context, params domain.FreezePopulationParams) (*domain.AuditPopulation, bool, error)
	SupersedePopulation(ctx context.Context, params domain.SupersedePopulationParams) (*domain.AuditPopulation, bool, error)
	QuarantinePopulation(ctx context.Context, params domain.QuarantinePopulationParams) (*domain.AuditPopulation, bool, error)
	AddControlledDelta(ctx context.Context, params domain.AddControlledDeltaParams) (*domain.AuditPopulation, bool, error)
	GetControlTotals(ctx context.Context, tenantID, populationID string) ([]*domain.PopulationControlTotal, error)

	// AUD-04 Sampling — see internal/store/sampling_store.go's own doc
	// comments for the enforcement mechanisms.
	CreateSamplingParameterSet(ctx context.Context, params domain.CreateSamplingParameterSetParams) (*domain.SamplingParameterSet, error)
	CreateSampleDesign(ctx context.Context, params domain.CreateSampleDesignParams) (*domain.SampleDesign, bool, error)
	GetSampleDesign(ctx context.Context, tenantID, designID string) (*domain.SampleDesign, error)
	ApproveSampleDesign(ctx context.Context, params domain.ApproveSampleDesignParams) (*domain.SampleDesign, bool, error)
	SelectSample(ctx context.Context, params domain.SelectSampleParams) (*domain.SampleSelection, []*domain.SampleItem, bool, error)
	ReproduceSelection(ctx context.Context, tenantID, selectionID string) (bool, error)
	GetItemResults(ctx context.Context, tenantID, designID string) ([]*domain.SampleItem, error)
	RecordItemResult(ctx context.Context, params domain.RecordItemResultParams) (*domain.SampleItem, bool, error)
	RecordNonresponse(ctx context.Context, params domain.RecordNonresponseParams) (*domain.SampleItem, bool, error)
	AddAlternativeProcedure(ctx context.Context, params domain.AddAlternativeProcedureParams) (*domain.SampleItem, bool, error)
	EvaluateSample(ctx context.Context, params domain.EvaluateSampleParams) (*domain.SampleEvaluation, bool, error)
	SupersedeSample(ctx context.Context, params domain.SupersedeSampleParams) (*domain.SampleDesign, bool, error)
}

type Publisher interface {
	PublishManifestGenerated(ctx context.Context, m *domain.EvidenceManifest, correlationID string) error
}

// GovernanceSource, AccessSource, WorkflowSource are the narrow interfaces the
// handler depends on — satisfied by aggregator's real HTTP clients, and
// stubbable in tests.
type GovernanceSource interface {
	ListByEntityAndDateRange(ctx context.Context, legalEntityID string, from, to *time.Time) ([]aggregator.SourceRecord, error)
	GetByID(ctx context.Context, decisionID string) (*aggregator.SourceRecord, error)
}

type AccessSource interface {
	GetByID(ctx context.Context, accessDecisionID string) (*aggregator.SourceRecord, error)
}

type WorkflowSource interface {
	GetByID(ctx context.Context, workflowInstanceID string) (*aggregator.SourceRecord, error)
}

// WorkflowHistorySource closes the gap workflow-history-svc's own package
// doc named directly — see aggregator.WorkflowHistoryClient's doc comment.
type WorkflowHistorySource interface {
	ListByInstanceID(ctx context.Context, workflowInstanceID string) ([]aggregator.SourceRecord, error)
	ListByEntityAndDateRange(ctx context.Context, legalEntityID string, from, to time.Time) ([]aggregator.SourceRecord, error)
}

// Action constants passed to authorization-svc as action_type.
//
// Two, not one: assembling a manifest and reading one back are different
// privileges. Generation is an expensive fan-out across three source
// services; reading returns the assembled bundle, which is the sensitive
// half. A principal who may request evidence is not automatically a
// principal who may read everyone's evidence.
const (
	EvidenceManifestGenerate = "EVIDENCE_MANIFEST_GENERATE"
	EvidenceManifestRead     = "EVIDENCE_MANIFEST_READ"
)

// AuthzChecker is the authorization-svc contract this handler depends on.
type AuthzChecker interface {
	CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error
}

type Handler struct {
	store           Store
	governance      GovernanceSource
	access          AccessSource
	workflow        WorkflowSource
	workflowHistory WorkflowHistorySource
	publisher       Publisher
	authz           AuthzChecker
	legal           LegalStore
	log             *zap.Logger
}

func New(store Store, governance GovernanceSource, access AccessSource,
	workflow WorkflowSource, workflowHistory WorkflowHistorySource, publisher Publisher, authz AuthzChecker, log *zap.Logger) *Handler {
	return &Handler{store: store, governance: governance, access: access, workflow: workflow, workflowHistory: workflowHistory, publisher: publisher, authz: authz, log: log}
}

// authorize asks authorization-svc whether this principal may perform
// actionType within legalEntityID, and fails CLOSED.
//
// Until this change the service had no authorization at all — no
// internal/authz package, no check on any route. Tenant isolation was
// added in row 14 and holds (the store scopes every read by tenant), so
// this was never a cross-tenant hole. It was an intra-tenant privilege
// gap: any principal holding any valid envelope for the tenant could read
// any manifest in it, and manifest_records carries record_snapshot —
// verbatim governance decisions, access decisions and workflow instances.
// That is the artefact assembled for an auditor or regulator, so "any
// principal in the tenant" is the wrong audience for it.
//
// legalEntityID is deliberately taken from the manifest ROW on reads, not
// from anything the caller supplied. See tracker row 84a for why that
// matters: commercial-account-svc passes organization_id as the authz
// scope on some routes and commercial_account_id on others, into the same
// legal_entity_id parameter, and a grant recorded in one namespace can
// never match a check in the other.
//
// Note the failure posture this introduces: authorization-svc being
// unreachable now turns a working read into a 503. That is deliberate for
// governed evidence — Doc 03 §22 has evidence fail safe — but it is a real
// behaviour change, not a free addition.
func (h *Handler) authorize(w http.ResponseWriter, r *http.Request, principalID, legalEntityID, actionType string) bool {
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionType); err != nil {
		if errors.Is(err, authzpkg.ErrAuthorizationDenied) {
			writeError(w, http.StatusForbidden, "not_authorized", "")
			return false
		}
		h.log.Error("authorization check failed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "authorization_unavailable", "")
		return false
	}
	return true
}

func RegisterRoutes(r chi.Router, h *Handler) {
	r.Route("/v1/evidence-manifests", func(r chi.Router) {
		r.Post("/", h.GenerateManifest)
		r.Get("/", h.ListManifests)
		r.Post("/verify", h.VerifyManifest)
		r.Get("/{manifestID}", h.GetManifest)
		r.Get("/{manifestID}/records", h.ListRecords)
		r.Post("/{manifestID}/verify", h.VerifyManifest)
		r.Get("/{manifestID}/download", h.DownloadManifestZip)
	})
	r.Route("/v1/legal-evidence-manifests", func(r chi.Router) {
		r.Post("/", h.CreateLegalManifest)
		r.Get("/readiness", h.LegalManifestReadiness)
	})
	r.Route("/v1/audit-populations", func(r chi.Router) {
		r.Post("/", h.DefinePopulation)
		r.Get("/{population_id}", h.GetAuditPopulation)
		r.Post("/{population_id}/build", h.BuildPopulation)
		r.Post("/{population_id}/validate", h.ValidatePopulation)
		r.Post("/{population_id}/freeze", h.FreezePopulation)
		r.Post("/{population_id}/supersede", h.SupersedePopulation)
		r.Post("/{population_id}/quarantine", h.QuarantinePopulation)
		r.Post("/{population_id}/delta", h.AddControlledDelta)
		r.Get("/{population_id}/control-totals", h.GetControlTotals)
	})
	r.Get("/v1/audit/engagements/{engagement_id}/populations", h.ListAuditPopulations)
	r.Route("/v1/sampling-parameter-sets", func(r chi.Router) {
		r.Post("/", h.CreateSamplingParameterSet)
	})
	r.Route("/v1/sample-designs", func(r chi.Router) {
		r.Post("/", h.CreateSampleDesign)
		r.Get("/{design_id}", h.GetSampleDesign)
		r.Post("/{design_id}/approve", h.ApproveSampleDesign)
		r.Post("/{design_id}/select", h.SelectSample)
		r.Get("/{design_id}/items", h.GetItemResults)
		r.Post("/{design_id}/evaluate", h.EvaluateSample)
		r.Post("/{design_id}/supersede", h.SupersedeSample)
		r.Get("/{design_id}/selections/{selection_id}/reproduce", h.GetSelectionMethod)
	})
	r.Route("/v1/sample-items", func(r chi.Router) {
		r.Post("/{item_id}/result", h.RecordItemResult)
		r.Post("/{item_id}/nonresponse", h.RecordNonresponse)
		r.Post("/{item_id}/alternative-procedure", h.AddAlternativeProcedure)
	})
}

// ── POST /v1/evidence-manifests ──────────────────────────────────────────────

func (h *Handler) GenerateManifest(w http.ResponseWriter, r *http.Request) {
	// Order: tenant (TenantContext middleware) → principal → authorization →
	// decode/validate → business validation. A caller who is not allowed to
	// generate evidence learns nothing about what a valid request looks like.
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	// Authorization is scoped to a legal entity and the only source of one is
	// the body, so exactly that one field is read before the check. If it
	// cannot be read there is nothing to authorize against; the 400 that
	// results reveals only that the body is unusable.
	var scope struct {
		LegalEntityID string `json:"legal_entity_id"`
	}
	if err := json.Unmarshal(body, &scope); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if scope.LegalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id")
		return
	}
	if !h.authorize(w, r, principalID, scope.LegalEntityID, EvidenceManifestGenerate) {
		return
	}

	var req domain.GenerateManifestRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if missing := requiredFieldMissing(req); missing != "" {
		writeError(w, http.StatusBadRequest, "missing_field", missing)
		return
	}
	// tenant_id stays in the request contract but is no longer the source of
	// truth: it may only AGREE with the verified header. Disagreement is
	// refused rather than silently resolved.
	verifiedTenant := svcmiddleware.TenantFromContext(r.Context())
	if req.TenantID != verifiedTenant {
		writeError(w, http.StatusForbidden, "tenant_mismatch",
			"tenant_id in the request does not match the verified X-Tenant-Id")
		return
	}
	if !req.ScenarioType.Valid() {
		writeError(w, http.StatusBadRequest, "invalid_scenario_type", string(req.ScenarioType))
		return
	}
	if req.GovernanceDecisionsFrom == nil && req.GovernanceDecisionsTo == nil &&
		len(req.GovernanceDecisionIDs) == 0 && len(req.AccessDecisionIDs) == 0 && len(req.WorkflowInstanceIDs) == 0 &&
		req.WorkflowHistoryFrom == nil && req.WorkflowHistoryTo == nil {
		writeError(w, http.StatusBadRequest, "no_records_requested", domain.ErrNoRecordsRequested.Error())
		return
	}
	// workflow-history-svc's cross-workflow endpoint requires both from and
	// to — a caller supplying only one gets a clear 400 here rather than an
	// opaque source_service_unavailable from the downstream call.
	if (req.WorkflowHistoryFrom == nil) != (req.WorkflowHistoryTo == nil) {
		writeError(w, http.StatusBadRequest, "invalid_field", "workflow_history_from and workflow_history_to must both be set, or neither")
		return
	}

	// requested_by is the attribution on an evidence bundle, so it is the
	// verified principal and nothing else. A body value is accepted only when
	// it agrees; it can never name someone other than the caller.
	if req.RequestedBy != "" && req.RequestedBy != principalID {
		writeError(w, http.StatusForbidden, "requested_by_mismatch",
			"requested_by in the request does not match the verified principal")
		return
	}
	requestedBy := principalID

	manifest := &domain.EvidenceManifest{
		TenantID: req.TenantID, LegalEntityID: req.LegalEntityID,
		ScenarioType: req.ScenarioType, RequestedBy: requestedBy,
	}

	// Source records are collected BEFORE anything is persisted. Principal is
	// carried via context, same as tenant, so every aggregator client can
	// forward it to source services that require it (see
	// aggregator.forwardIdentity) without threading it through every call
	// signature individually.
	ctx := svcmiddleware.WithPrincipal(r.Context(), principalID)
	collected, err := h.collectRecords(ctx, req)
	if err != nil {
		// Fail closed: a manifest that can't fully assemble is FAILED, not
		// silently partial — a partial manifest that LOOKS complete is worse
		// than no manifest at all for audit/legal-discovery use.
		reason := err.Error()
		if _, ferr := h.store.RecordFailedManifest(r.Context(), manifest, reason); ferr != nil {
			h.log.Error("GenerateManifest: failed to record FAILED manifest", zap.Error(ferr))
		}
		h.log.Error("GenerateManifest: source aggregation failed — manifest marked FAILED",
			zap.String("manifest_id", manifest.ManifestID), zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "source_service_unavailable", domain.ErrSourceServiceUnavailable.Error())
		return
	}

	records := make([]domain.ManifestRecord, 0, len(collected))
	for _, rec := range collected {
		records = append(records, domain.ManifestRecord{
			SourceType: rec.SourceType, SourceRecordID: rec.SourceRecordID, RecordSnapshot: rec.RawJSON,
		})
	}

	// One transaction: manifest, records, checksum, GENERATED status and the
	// outbox row (ZS-STATE-001 Invariant I-13). A failure anywhere leaves
	// nothing behind — there is no PENDING manifest and no partial record set.
	finalManifest, err := h.store.CompleteManifest(r.Context(), manifest, records, r.Header.Get("X-Correlation-ID"))
	if err != nil {
		h.log.Error("GenerateManifest: failed to persist manifest", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	writeJSON(w, http.StatusCreated, finalManifest)
}

// collectRecords fetches every requested source record. Fails closed on the
// first source error — a manifest is all-or-nothing.
func (h *Handler) collectRecords(ctx context.Context, req domain.GenerateManifestRequest) ([]aggregator.SourceRecord, error) {
	var out []aggregator.SourceRecord

	if req.GovernanceDecisionsFrom != nil || req.GovernanceDecisionsTo != nil {
		recs, err := h.governance.ListByEntityAndDateRange(ctx, req.LegalEntityID, req.GovernanceDecisionsFrom, req.GovernanceDecisionsTo)
		if err != nil {
			return nil, err
		}
		out = append(out, recs...)
	}
	for _, id := range req.GovernanceDecisionIDs {
		rec, err := h.governance.GetByID(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	for _, id := range req.AccessDecisionIDs {
		rec, err := h.access.GetByID(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	for _, id := range req.WorkflowInstanceIDs {
		rec, err := h.workflow.GetByID(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)

		// workflow-history-svc's own transition history for this same
		// instance — not optional, not a separate request field: an
		// instance's real history is intrinsically part of its evidence.
		// See internal/domain's package doc.
		historyRecs, err := h.workflowHistory.ListByInstanceID(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, historyRecs...)
	}
	if req.WorkflowHistoryFrom != nil && req.WorkflowHistoryTo != nil {
		recs, err := h.workflowHistory.ListByEntityAndDateRange(ctx, req.LegalEntityID, *req.WorkflowHistoryFrom, *req.WorkflowHistoryTo)
		if err != nil {
			return nil, err
		}
		out = append(out, recs...)
	}
	return out, nil
}

// ── GET /v1/evidence-manifests ───────────────────────────────────────────────

// ListManifests returns the manifests for the caller's tenant, ordered newest first.
//
// EVIDENCE_MANIFEST_READ is granted per legal entity, so every path authorizes:
//   - legal_entity_id given: that entity is authorized, then listed.
//   - legal_entity_id omitted: each distinct legal entity that has a manifest is
//     authorized on its own and only the readable ones are listed. If manifests
//     exist but none is readable the answer is 403, as it is for a single
//     manifest; an authorization-svc failure on any entity fails the whole
//     request closed (503). A tenant with no manifests discloses nothing and has
//     no entity to authorize against, so it returns an empty list.
func (h *Handler) ListManifests(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	legalEntityID := r.URL.Query().Get("legal_entity_id")
	var readable []string
	if legalEntityID != "" {
		if !h.authorize(w, r, principalID, legalEntityID, EvidenceManifestRead) {
			return
		}
	} else {
		entities, err := h.store.ListManifestLegalEntities(r.Context())
		if err != nil {
			h.handleStoreError(w, err)
			return
		}
		for _, e := range entities {
			err := h.authz.CheckAllowed(r.Context(), principalID, e, EvidenceManifestRead)
			switch {
			case err == nil:
				readable = append(readable, e)
			case errors.Is(err, authzpkg.ErrAuthorizationDenied):
			default:
				h.log.Error("authorization check failed", zap.Error(err))
				writeError(w, http.StatusServiceUnavailable, "authorization_unavailable", "")
				return
			}
		}
		if len(entities) > 0 && len(readable) == 0 {
			writeError(w, http.StatusForbidden, "not_authorized", "")
			return
		}
	}

	limit := 50
	offset := 0
	if l := r.URL.Query().Get("limit"); l != "" {
		v, err := strconv.Atoi(l)
		if err != nil || v < 1 || v > 200 {
			writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be between 1 and 200")
			return
		}
		limit = v
	}
	if o := r.URL.Query().Get("offset"); o != "" {
		v, err := strconv.Atoi(o)
		if err != nil || v < 0 {
			writeError(w, http.StatusBadRequest, "invalid_offset", "offset must be non-negative")
			return
		}
		offset = v
	}

	var manifests []domain.EvidenceManifest
	var err error
	if legalEntityID != "" {
		manifests, err = h.store.ListManifests(r.Context(), legalEntityID, limit, offset)
	} else {
		manifests, err = h.store.ListManifestsForEntities(r.Context(), readable, limit, offset)
	}
	if err != nil {
		h.handleStoreError(w, err)
		return
	}
	if manifests == nil {
		manifests = []domain.EvidenceManifest{}
	}
	writeJSON(w, http.StatusOK, manifests)
}

// ── GET /v1/evidence-manifests/{manifestID} ──────────────────────────────────

func (h *Handler) GetManifest(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	manifestID := chi.URLParam(r, "manifestID")

	// Fetch first, then authorize against the manifest's OWN legal entity.
	// The order matters and is deliberate: the store is tenant-scoped, so a
	// manifest belonging to another tenant is already indistinguishable from
	// a nonexistent one here (404). Authorizing against a caller-supplied
	// scope instead would let a caller nominate an entity they do hold a
	// grant for and read a manifest belonging to a different one.
	m, err := h.store.FindManifestByID(r.Context(), manifestID)
	if err != nil {
		h.handleStoreError(w, err)
		return
	}
	if !h.authorize(w, r, principalID, m.LegalEntityID, EvidenceManifestRead) {
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// ── GET /v1/evidence-manifests/{manifestID}/records ──────────────────────────

// ListRecords is the most sensitive route in the service: it returns
// record_snapshot for every record in the manifest — verbatim governance
// decisions, access decisions and workflow instances as they stood at
// generation time. That is the assembled evidence itself, not metadata
// about it.
func (h *Handler) ListRecords(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	manifestID := chi.URLParam(r, "manifestID")
	// The existing parent lookup already fails closed for another tenant's
	// manifest; it now also supplies the legal entity to authorize against.
	m, err := h.store.FindManifestByID(r.Context(), manifestID)
	if err != nil {
		h.handleStoreError(w, err)
		return
	}
	if !h.authorize(w, r, principalID, m.LegalEntityID, EvidenceManifestRead) {
		return
	}
	records, err := h.store.ListRecords(r.Context(), manifestID)
	if err != nil {
		h.handleStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, records)
}

// ── POST /v1/evidence-manifests/verify & /{manifestID}/verify ────────────────

type verifyManifestRequest struct {
	ManifestID     string `json:"manifest_id"`
	ChecksumSHA256 string `json:"checksum_sha256,omitempty"`
}

type verifyManifestResponse struct {
	ManifestID       string    `json:"manifest_id"`
	Status           string    `json:"status"`
	ChecksumSHA256   string    `json:"checksum_sha256"`
	ComputedChecksum string    `json:"computed_checksum"`
	Valid            bool      `json:"valid"`
	RecordCount      int       `json:"record_count"`
	VerifiedAt       time.Time `json:"verified_at"`
}

// VerifyManifest recalculates the SHA-256 cryptographic checksum across all
// records stored for this manifest and asserts identity against the recorded
// checksum_sha256, validating tamper-evidence.
func (h *Handler) VerifyManifest(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	manifestID := chi.URLParam(r, "manifestID")
	var expectedChecksum string
	if manifestID == "" {
		var req verifyManifestRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		manifestID = req.ManifestID
		expectedChecksum = req.ChecksumSHA256
	}
	if manifestID == "" {
		writeError(w, http.StatusBadRequest, "missing_manifest_id", "manifest_id is required")
		return
	}

	m, err := h.store.FindManifestByID(r.Context(), manifestID)
	if err != nil {
		h.handleStoreError(w, err)
		return
	}
	if !h.authorize(w, r, principalID, m.LegalEntityID, EvidenceManifestRead) {
		return
	}

	if m.Status != domain.StatusGenerated {
		writeError(w, http.StatusBadRequest, "invalid_manifest_state",
			fmt.Sprintf("cannot verify manifest in status %s — only GENERATED manifests have a fixed cryptographic checksum", m.Status))
		return
	}

	records, err := h.store.ListRecords(r.Context(), manifestID)
	if err != nil {
		h.handleStoreError(w, err)
		return
	}

	computed := domain.ManifestChecksum(records)

	storedChecksum := ""
	if m.ChecksumSHA256 != nil {
		storedChecksum = *m.ChecksumSHA256
	}

	valid := (computed == storedChecksum)
	if expectedChecksum != "" && computed != expectedChecksum {
		valid = false
	}

	writeJSON(w, http.StatusOK, verifyManifestResponse{
		ManifestID:       manifestID,
		Status:           string(m.Status),
		ChecksumSHA256:   storedChecksum,
		ComputedChecksum: computed,
		Valid:            valid,
		RecordCount:      len(records),
		VerifiedAt:       time.Now().UTC(),
	})
}

// ── GET /v1/evidence-manifests/{manifestID}/download ─────────────────────────

// DownloadManifestZip bundles the manifest metadata and all individual record
// snapshots into an exportable zip archive for regulatory/audit discovery.
func (h *Handler) DownloadManifestZip(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	manifestID := chi.URLParam(r, "manifestID")
	if manifestID == "" {
		writeError(w, http.StatusBadRequest, "missing_manifest_id", "manifest_id is required")
		return
	}

	m, err := h.store.FindManifestByID(r.Context(), manifestID)
	if err != nil {
		h.handleStoreError(w, err)
		return
	}
	if !h.authorize(w, r, principalID, m.LegalEntityID, EvidenceManifestRead) {
		return
	}

	records, err := h.store.ListRecords(r.Context(), manifestID)
	if err != nil {
		h.handleStoreError(w, err)
		return
	}

	// A legal export package is available only until its access expiry
	// (LEG-CTRL-039, T50). Verify and the read routes stay available.
	if m.AccessExpiresAt != nil && m.Purpose != nil && *m.Purpose == string(domain.PurposeExport) && !m.AccessExpiresAt.After(time.Now()) {
		writeError(w, http.StatusGone, "access_expired", "the access window for this export package has closed")
		return
	}

	// The archive is assembled completely, and every write is checked, BEFORE
	// any response header is sent: a packaging failure is an error response,
	// never a 200 carrying a truncated archive.
	buf := new(bytes.Buffer)
	if err := writeManifestZip(buf, m, records); err != nil {
		h.log.Error("DownloadManifestZip: packaging failed", zap.String("manifest_id", manifestID), zap.Error(err))
		writeError(w, http.StatusInternalServerError, "packaging_failed", "")
		return
	}

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"evidence-manifest-%s.zip\"", manifestID))
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

// writeManifestZip writes the manifest package — manifest.json, checksum.sha256,
// records/records.json and one entry per record snapshot — to out, and returns
// the first error from ANY create, write or close. Nothing is ignored.
func writeManifestZip(out io.Writer, m *domain.EvidenceManifest, records []domain.ManifestRecord) error {
	zw := zip.NewWriter(out)
	add := func(name string, content []byte) error {
		fw, err := zw.Create(name)
		if err != nil {
			return fmt.Errorf("create %s: %w", name, err)
		}
		if _, err := fw.Write(content); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
		return nil
	}

	manifestJSON, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("encode manifest.json: %w", err)
	}
	if err := add("manifest.json", manifestJSON); err != nil {
		return err
	}

	storedChecksum := ""
	if m.ChecksumSHA256 != nil {
		storedChecksum = *m.ChecksumSHA256
	}
	if err := add("checksum.sha256", []byte(storedChecksum+"\n")); err != nil {
		return err
	}

	recordsJSON, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return fmt.Errorf("encode records.json: %w", err)
	}
	if err := add("records/records.json", recordsJSON); err != nil {
		return err
	}
	for i, rec := range records {
		name := fmt.Sprintf("records/%03d_%s_%s.json", i+1, rec.SourceType, rec.SourceRecordID)
		if err := add(name, rec.RecordSnapshot); err != nil {
			return err
		}
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("close archive: %w", err)
	}
	return nil
}

// ── Helpers ──────────────────────────────────────────────────────────────────

func (h *Handler) handleStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrManifestNotFound):
		writeError(w, http.StatusNotFound, "manifest_not_found", "")
	default:
		h.log.Error("store error", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
	}
}

func requiredFieldMissing(req domain.GenerateManifestRequest) string {
	switch {
	case req.TenantID == "":
		return "tenant_id"
	case req.LegalEntityID == "":
		return "legal_entity_id"
	case req.ScenarioType == "":
		return "scenario_type"
	default:
		return ""
	}
}

// requirePrincipal returns the gateway-verified principal, or refuses the
// request.
//
// It replaces actorFromHeader's fallback to the literal string "unknown".
// That fallback was the same anti-pattern as the "default-tenant" tenant
// fabrication removed across 15 services in Priority 1b, applied to the
// actor instead: it made a header-less request SUCCEED, and wrote "unknown"
// into evidence_manifests.requested_by.
//
// On this service that is worse than a cosmetic default. requested_by is
// the attribution on an evidence bundle assembled for audit, regulator or
// legal-discovery use. A NOT NULL column populated with "unknown" satisfies
// the schema while carrying no accountability at all — and the platform's
// evidential doctrine requires the actor to be preserved, not merely
// present. It is also now load-bearing for a second reason: it is the
// principal handed to authorization-svc, so a fabricated actor would mean
// asking "is 'unknown' allowed to do this".
//
// Only X-Principal-Id — the canonical envelope's actor header — is read.
// A previous version let a caller-controlled X-Actor-Principal-ID override
// it, which made the authorization subject, requested_by and every
// separation-of-duties comparison spoofable by whoever could set a header.
// The platform input contract defines no delegated-actor header, so none is
// honoured: the principal is the verified envelope identity, full stop.
func (h *Handler) requirePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	if a := r.Header.Get("X-Principal-Id"); a != "" {
		return a, true
	}
	writeError(w, http.StatusUnauthorized, "missing_principal",
		"X-Principal-Id is required — the gateway sets it from a verified identity envelope")
	return "", false
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

type errorResponse struct {
	Error  string `json:"error"`
	Detail string `json:"detail,omitempty"`
}

func writeError(w http.ResponseWriter, status int, code, detail string) {
	writeJSON(w, status, errorResponse{Error: code, Detail: detail})
}
