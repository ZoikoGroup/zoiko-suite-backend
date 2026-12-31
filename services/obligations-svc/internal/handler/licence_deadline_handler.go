package handler

// LEG-12 certified licence / permit deadline evaluation (migration 000021; CTO directive Q8, Q9).
//
//	POST /v1/licence-deadline-evaluations           evaluate and record (first evaluation, or a successor)   (OBLIGATION_CLOCK_CREATE on the entity)
//	POST /v1/licence-deadline-evaluations:preview   evaluate without recording, for drafting                 (OBLIGATION_READ on the entity)
//	GET  /v1/licence-deadline-evaluations           an entity's evaluations (legal_entity_id required)       (OBLIGATION_READ)
//	GET  /v1/licence-deadline-evaluations/{id}      one evaluation                                           (OBLIGATION_READ)
//
// The request carries identifiers only. The legal clock is derived from LEG-10 permit facts, the applicability decision,
// the certified rule resolution and the REF-10 calendar; a request naming any clock input is refused (422).
//
// Jurisdiction inputs are classified three ways: a syntactically invalid identifier is 422; a well-formed identifier with
// no certified applicable pack is a recorded NOT_CHECKED result (not an error); an unavailable rules/permit dependency is
// 503 on the protected action, while the preview answers 200 with NOT_CHECKED and a warning.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/authz"
	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/jurisdiction"
	"zoiko.io/obligations-svc/internal/legregister"
	"zoiko.io/obligations-svc/internal/store"
)

// DeadlineStore is the persistence the deadline routes need.
type DeadlineStore interface {
	FindDeadlineEvaluationByKey(ctx context.Context, tenantID, key, requestHash string) (*domain.LicenceDeadlineEvaluation, error)
	LatestDeadlineEvaluation(ctx context.Context, tenantID, permitID string) (*domain.LicenceDeadlineEvaluation, error)
	RecordDeadlineEvaluation(ctx context.Context, tenantID string, p domain.RecordDeadlineParams) (*domain.LicenceDeadlineEvaluation, bool, error)
	GetDeadlineEvaluation(ctx context.Context, tenantID, id string) (*domain.LicenceDeadlineEvaluation, error)
	ListDeadlineEvaluations(ctx context.Context, tenantID, legalEntityID, permitID string, limit int) ([]*domain.LicenceDeadlineEvaluation, error)
	GetApplicabilityFacts(ctx context.Context, tenantID, id string) (*domain.ApplicabilityFacts, error)
}

type deadlineDeps struct {
	store     DeadlineStore
	permits   legregister.PermitFactsSource
	rules     jurisdiction.DeadlineRuleResolver
	calendars jurisdiction.CalendarSource
	now       func() time.Time
}

// WithLicenceDeadlines enables the deadline routes. Nil ports are the NOT_CONFIGURED connectors; a nil now is the server clock.
func (h *Handler) WithLicenceDeadlines(s DeadlineStore, permits legregister.PermitFactsSource, rules jurisdiction.DeadlineRuleResolver,
	calendars jurisdiction.CalendarSource, now func() time.Time) *Handler {
	if permits == nil {
		permits = legregister.Unconfigured{}
	}
	if rules == nil {
		rules = jurisdiction.UnconfiguredDeadlineRules{}
	}
	if calendars == nil {
		calendars = jurisdiction.UnconfiguredDeadlineRules{}
	}
	if now == nil {
		now = time.Now
	}
	h.deadlines = &deadlineDeps{store: s, permits: permits, rules: rules, calendars: calendars, now: now}
	return h
}

func registerLicenceDeadlineRoutes(r chi.Router, h *Handler) {
	r.Post("/v1/licence-deadline-evaluations", h.CreateDeadlineEvaluation)
	r.Post("/v1/licence-deadline-evaluations:preview", h.PreviewDeadlineEvaluation)
	r.Get("/v1/licence-deadline-evaluations", h.ListDeadlineEvaluations)
	r.Get("/v1/licence-deadline-evaluations/{evaluation_id}", h.GetDeadlineEvaluation)
}

func (h *Handler) deadlinesReady(w http.ResponseWriter, r *http.Request) bool {
	if h.deadlines == nil || h.deadlines.store == nil {
		writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "licence_deadline_evaluations_unavailable"})
		return false
	}
	return true
}

// errDependency marks a rules/register dependency that could not answer.
type errDependency struct{ err error }

func (e errDependency) Error() string { return e.err.Error() }
func (e errDependency) Unwrap() error { return e.err }

// decodeDeadlineRequest reads and validates a request. It refuses any member that would let a caller write the legal
// clock (422), then decodes strictly (400), then checks identifiers (400 for ids, 422 for a malformed jurisdiction).
func (h *Handler) decodeDeadlineRequest(w http.ResponseWriter, r *http.Request) (domain.CreateDeadlineEvaluationRequest, []byte, bool) {
	var req domain.CreateDeadlineEvaluationRequest
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		writeJSON(w, r, http.StatusRequestEntityTooLarge, map[string]string{"error": "request_too_large"})
		return req, nil, false
	}
	var members map[string]json.RawMessage
	if json.Unmarshal(raw, &members) == nil {
		var bad []string
		for _, f := range domain.ForbiddenClockFields {
			if _, ok := members[f]; ok {
				bad = append(bad, f)
			}
		}
		if len(bad) > 0 {
			sort.Strings(bad)
			writeJSON(w, r, http.StatusUnprocessableEntity, map[string]any{"error": "legal_clock_input_not_accepted", "fields": bad,
				"detail": "dates, offsets, calendars, time zones and rules are resolved from the permits register and the certified rule pack, never supplied"})
			return req, nil, false
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	if !decodeJSON(w, r, &req) {
		return req, nil, false
	}
	bad := func(field, detail string) (domain.CreateDeadlineEvaluationRequest, []byte, bool) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": field, "detail": detail})
		return req, nil, false
	}
	if _, err := uuid.Parse(req.LegalEntityID); err != nil {
		return bad("legal_entity_id", "legal_entity_id must be a UUID")
	}
	if _, err := uuid.Parse(req.PermitID); err != nil {
		return bad("permit_id", "permit_id must be a UUID")
	}
	if req.ApplicabilityDecisionID != "" {
		if _, err := uuid.Parse(req.ApplicabilityDecisionID); err != nil {
			return bad("applicability_decision_id", "applicability_decision_id must be a UUID")
		}
	}
	if req.ExpectedVersion < 0 {
		return bad("expected_version", "expected_version must be >= 0")
	}
	if len(req.Note) > 500 {
		return bad("note", "note is limited to 500 characters")
	}
	if req.Jurisdiction != "" && !domain.JurisdictionCodeSyntaxValid(req.Jurisdiction) {
		writeJSON(w, r, http.StatusUnprocessableEntity, map[string]string{"error": "invalid_jurisdiction_identifier", "field": "jurisdiction",
			"detail": "a jurisdiction is an ISO 3166-1 alpha-2 country or ISO 3166-2 subdivision code, upper case (for example GB or US-CA)"})
		return req, nil, false
	}
	return req, raw, true
}

// gatherDeadline collects the inputs and concludes. A returned errDependency means a dependency could not answer; a
// domain.ErrAuthorizationDenied means the caller may not ask. Anything else it records as a gap.
func (h *Handler) gatherDeadline(ctx context.Context, tenant string, req domain.CreateDeadlineEvaluationRequest, now time.Time) (domain.DeadlineInputs, *domain.DeadlineOutcome, *invalidInput, error) {
	d := h.deadlines
	in := domain.DeadlineInputs{Now: now}
	facts, err := d.permits.GetPermitFacts(ctx, req.PermitID)
	switch {
	case errors.Is(err, domain.ErrPermitFactsNotConfigured):
		in.Pre = append(in.Pre, domain.Gap{Result: domain.DeadlineNotConfigured, Code: domain.GapPermitFactsUnavailable, Detail: "no permits register connection is configured"})
	case errors.Is(err, domain.ErrPermitNotFound):
		in.Pre = append(in.Pre, domain.Gap{Result: domain.DeadlineNotConfigured, Code: domain.GapPermitNotFound, Field: "permit_id", Detail: "the permits register holds no such permit"})
	case errors.Is(err, domain.ErrAuthorizationDenied):
		return in, nil, nil, err
	case err != nil:
		return in, nil, nil, errDependency{err}
	default:
		if facts.LegalEntityID != req.LegalEntityID {
			return in, nil, &invalidInput{"permit_entity_mismatch", "legal_entity_id", "the permit belongs to a different legal entity"}, nil
		}
		if !domain.JurisdictionCodeSyntaxValid(facts.Jurisdiction) && facts.Jurisdiction != "" {
			return in, nil, &invalidInput{"invalid_jurisdiction_identifier", "jurisdiction", "the permit's jurisdiction is not a well-formed ISO 3166 code"}, nil
		}
		if req.Jurisdiction != "" && !strings.EqualFold(req.Jurisdiction, facts.Jurisdiction) {
			return in, nil, &invalidInput{"jurisdiction_mismatch", "jurisdiction", "jurisdiction does not equal the permit's jurisdiction"}, nil
		}
		in.Permit = facts
	}
	if req.ApplicabilityDecisionID == "" {
		in.Pre = append(in.Pre, domain.Gap{Result: domain.DeadlineNotConfigured, Code: domain.GapApplicabilityMissing, Field: "applicability_decision_id", Detail: "no applicability decision was named"})
	} else if f, err := d.store.GetApplicabilityFacts(ctx, tenant, req.ApplicabilityDecisionID); errors.Is(err, domain.ErrApplicabilityMismatch) {
		in.Pre = append(in.Pre, domain.Gap{Result: domain.DeadlineNotConfigured, Code: domain.GapApplicabilityNotFound, Field: "applicability_decision_id", Detail: "no such applicability decision"})
	} else if err != nil {
		return in, nil, nil, err
	} else {
		in.Decision = f
	}

	if in.Permit != nil && in.Decision != nil && len(domain.PreflightDeadline(now, in.Permit, in.Decision, in.Pre)) == 0 {
		res, err := d.rules.ResolveDeadlineRule(ctx, jurisdiction.DeadlineRuleRequest{Jurisdiction: in.Permit.Jurisdiction,
			ObligationCode: in.Decision.SourceRuleRef, AsOf: now})
		switch {
		case errors.Is(err, domain.ErrRuleResolverNotConfigured):
			in.Pre = append(in.Pre, domain.Gap{Result: domain.DeadlineNotConfigured, Code: domain.GapResolverNotConfigured, Detail: "no jurisdiction-rules-svc connection is configured"})
		case errors.Is(err, domain.ErrAuthorizationDenied):
			return in, nil, nil, err
		case err != nil:
			return in, nil, nil, errDependency{err}
		default:
			in.Resolution = res
		}
		if res != nil && res.Status == domain.ResolutionResolved && res.CalendarCode != "" && res.CalendarVersion > 0 {
			cal, err := d.calendars.GetCalendarVersion(ctx, res.CalendarCode, res.CalendarVersion)
			switch {
			case errors.Is(err, domain.ErrCalendarNotFound), errors.Is(err, domain.ErrRuleResolverNotConfigured):
			case errors.Is(err, domain.ErrAuthorizationDenied):
				return in, nil, nil, err
			case err != nil:
				return in, nil, nil, errDependency{err}
			default:
				in.Calendar = cal
			}
		}
	}
	return in, domain.EvaluateLicenceDeadline(in), nil, nil
}

type invalidInput struct{ code, field, detail string }

func (h *Handler) writeInvalidInput(w http.ResponseWriter, r *http.Request, v *invalidInput) {
	writeJSON(w, r, http.StatusUnprocessableEntity, map[string]string{"error": v.code, "field": v.field, "detail": v.detail})
}

func (h *Handler) writeDeadlineErr(w http.ResponseWriter, r *http.Request, what string, err error) {
	var dep errDependency
	switch {
	case errors.Is(err, domain.ErrAuthorizationDenied):
		writeJSON(w, r, http.StatusForbidden, map[string]string{"error": "licence_evaluation_forbidden"})
	case errors.As(err, &dep):
		h.log.Error(what+"; failing closed", zap.Error(err))
		writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "rules_dependency_unavailable",
			"detail": "the rule pack, calendar or permits register could not answer; nothing was evaluated or recorded. POST /v1/licence-deadline-evaluations:preview may be used to draft"})
	case errors.Is(err, domain.ErrDeadlineVersionConflict):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "version_conflict", "detail": "expected_version is stale: another evaluation of this permit exists; re-read it and retry"})
	case errors.Is(err, store.ErrLicenceKeyConflict):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "idempotency_key_conflict", "detail": err.Error()})
	case errors.Is(err, domain.ErrDeadlineEvaluationNotFound):
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "licence_deadline_evaluation_not_found"})
	default:
		h.writeStoreErr(w, r, what, err)
	}
}

// PreviewDeadlineEvaluation handles POST /v1/licence-deadline-evaluations:preview. Nothing is recorded or emitted, and
// the answer is never certified.
func (h *Handler) PreviewDeadlineEvaluation(w http.ResponseWriter, r *http.Request) {
	if !h.deadlinesReady(w, r) {
		return
	}
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenant, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	req, _, ok := h.decodeDeadlineRequest(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, r, principal, req.LegalEntityID, authz.ActionObligationRead) {
		return
	}
	now := h.deadlines.now().UTC()
	in, out, bad, err := h.gatherDeadline(r.Context(), tenant, req, now)
	if bad != nil {
		h.writeInvalidInput(w, r, bad)
		return
	}
	warn := []string{"PREVIEW ONLY: nothing was recorded or announced, and this is not a certified deadline of record."}
	rec := &domain.LicenceDeadlineEvaluation{TenantID: tenant, LegalEntityID: req.LegalEntityID, PermitID: req.PermitID, Preview: true, AsOf: now,
		ChangeReasons: []string{}, Adjustments: []domain.DeadlineAdjustment{}, Warnings: warn}
	var dep errDependency
	switch {
	case errors.As(err, &dep):
		rec.Result = domain.DeadlineNotChecked
		rec.Reasons = []domain.Gap{{Result: domain.DeadlineNotChecked, Code: domain.GapDependencyDown, Detail: "the rule pack, calendar or permits register could not answer"}}
		rec.Warnings = append(rec.Warnings, "The rules dependency is unavailable: NOTHING WAS CHECKED. A protected action would answer 503.")
		writeJSON(w, r, http.StatusOK, rec)
		return
	case err != nil:
		h.writeDeadlineErr(w, r, "PreviewDeadlineEvaluation failed", err)
		return
	}
	fillRecord(rec, in, out)
	rec.Certified = false
	if out.Result == domain.DeadlineCertified {
		rec.Result = "PREVIEW_CALCULATED"
	} else {
		rec.Warnings = append(rec.Warnings, "No certified deadline exists: "+out.Result+".")
	}
	writeJSON(w, r, http.StatusOK, rec)
}

func fillRecord(rec *domain.LicenceDeadlineEvaluation, in domain.DeadlineInputs, o *domain.DeadlineOutcome) {
	rec.Result, rec.Reasons, rec.ActionRequired, rec.Resolution, rec.ContentHash = o.Result, o.Reasons, o.Action, o.Resolution, o.ContentHash
	rec.Certified = o.Result == domain.DeadlineCertified
	if in.Permit != nil {
		v, s, e, j := in.Permit.PermitVersion, in.Permit.Status, in.Permit.ExpiryDate, in.Permit.Jurisdiction
		rec.PermitVersion, rec.PermitStatus, rec.PermitExpiryDate, rec.JurisdictionCode = &v, &s, &e, &j
	}
	if in.Decision != nil {
		id := in.Decision.ApplicabilityDecisionID
		rec.ApplicabilityDecisionID = &id
	}
	if rec.Certified {
		rh, rule, ah, as, bd, rch := o.ResolutionHash, o.Resolution.RuleHash, o.AnchorDate, o.AnchorSource, o.BaseDate, o.ReceiptHash
		rec.ResolutionHash, rec.RuleHash, rec.AnchorDate, rec.AnchorSource, rec.BaseDate, rec.ReceiptHash = &rh, &rule, &ah, &as, &bd, &rch
		rec.Adjustments, rec.DueInstant, rec.CalculationReceipt = o.Adjustments, o.DueInstant, o.Receipt
	}
	if rec.Adjustments == nil {
		rec.Adjustments = []domain.DeadlineAdjustment{}
	}
}

// CreateDeadlineEvaluation handles POST /v1/licence-deadline-evaluations.
func (h *Handler) CreateDeadlineEvaluation(w http.ResponseWriter, r *http.Request) {
	if !h.deadlinesReady(w, r) {
		return
	}
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenant, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	key, ok := h.requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	req, raw, ok := h.decodeDeadlineRequest(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, r, principal, req.LegalEntityID, authz.MustActionFor(http.MethodPost, "/v1/licence-deadline-evaluations", h.splitActions)) {
		return
	}
	hash := store.DeadlineRequestHash(raw)
	if prior, err := h.deadlines.store.FindDeadlineEvaluationByKey(r.Context(), tenant, key, hash); err != nil {
		h.writeDeadlineErr(w, r, "CreateDeadlineEvaluation: replay lookup failed", err)
		return
	} else if prior != nil {
		writeJSON(w, r, http.StatusOK, prior)
		return
	}
	now := h.deadlines.now().UTC()
	in, out, bad, err := h.gatherDeadline(r.Context(), tenant, req, now)
	if bad != nil {
		h.writeInvalidInput(w, r, bad)
		return
	}
	if err != nil {
		h.writeDeadlineErr(w, r, "CreateDeadlineEvaluation: inputs unavailable", err)
		return
	}
	rec, created, err := h.deadlines.store.RecordDeadlineEvaluation(r.Context(), tenant, domain.RecordDeadlineParams{
		LegalEntityID: req.LegalEntityID, PermitID: req.PermitID, DecisionID: req.ApplicabilityDecisionID, ExpectedVersion: req.ExpectedVersion,
		Note: req.Note, Inputs: in, Outcome: out, Request: json.RawMessage(raw), IdempotencyKey: key, RequestHash: hash,
		CorrelationID: correlationOf(r), Actor: principal})
	if err != nil {
		h.writeDeadlineErr(w, r, "CreateDeadlineEvaluation: record failed", err)
		return
	}
	if !created {
		writeJSON(w, r, http.StatusOK, rec)
		return
	}
	w.Header().Set("Location", "/v1/licence-deadline-evaluations/"+rec.EvaluationID)
	writeJSON(w, r, http.StatusCreated, rec)
}

// GetDeadlineEvaluation handles GET /v1/licence-deadline-evaluations/{evaluation_id}.
func (h *Handler) GetDeadlineEvaluation(w http.ResponseWriter, r *http.Request) {
	if !h.deadlinesReady(w, r) {
		return
	}
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenant, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "evaluation_id")
	if _, err := uuid.Parse(id); err != nil {
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "licence_deadline_evaluation_not_found"})
		return
	}
	e, err := h.deadlines.store.GetDeadlineEvaluation(r.Context(), tenant, id)
	if err != nil {
		h.writeDeadlineErr(w, r, "GetDeadlineEvaluation failed", err)
		return
	}
	if !h.authorize(w, r, principal, e.LegalEntityID, authz.ActionObligationRead) {
		return
	}
	writeJSON(w, r, http.StatusOK, e)
}

// ListDeadlineEvaluations handles GET /v1/licence-deadline-evaluations?legal_entity_id=&permit_id=&limit=.
func (h *Handler) ListDeadlineEvaluations(w http.ResponseWriter, r *http.Request) {
	if !h.deadlinesReady(w, r) {
		return
	}
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenant, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	entity := strings.TrimSpace(r.URL.Query().Get("legal_entity_id"))
	if _, err := uuid.Parse(entity); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "legal_entity_id", "detail": "legal_entity_id is required"})
		return
	}
	permit := strings.TrimSpace(r.URL.Query().Get("permit_id"))
	if permit != "" {
		if _, err := uuid.Parse(permit); err != nil {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "permit_id"})
			return
		}
	}
	limit, offset, ok := parsePaging(w, r)
	if !ok {
		return
	}
	if offset != 0 {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_offset", "detail": "deadline evaluations list by limit only"})
		return
	}
	if !h.authorize(w, r, principal, entity, authz.ActionObligationRead) {
		return
	}
	out, err := h.deadlines.store.ListDeadlineEvaluations(r.Context(), tenant, entity, permit, limit)
	if err != nil {
		h.writeDeadlineErr(w, r, "ListDeadlineEvaluations failed", err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"items": out})
}
