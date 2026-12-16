package handler

// LEG-12 register feed (migration 000019).
//
//	POST /v1/register-feed/rules                       map a register event type to a jurisdiction obligation code   (OBLIGATION_DEFINITION_MANAGE)
//	GET  /v1/register-feed/rules                       list rules (active unless include_retired=true)                (OBLIGATION_DEFINITION_READ)
//	POST /v1/register-feed/rules/{rule_id}/retire      retire a rule; the rows it produced stay                       (OBLIGATION_DEFINITION_MANAGE)
//	GET  /v1/register-feed/intake?legal_entity_id=     what became of each register event                             (OBLIGATION_READ on the entity)
//	GET  /v1/obligation-calendar/register-feed?legal_entity_id=
//	                                                   the calendar's gaps: register events that are NOT deadlines yet,
//	                                                   with why, and per-outcome counts                               (OBLIGATION_READ on the entity)
//	POST /v1/register-feed:reevaluate                  ask again for the gaps of one entity (content may have arrived) (OBLIGATION_CLOCK_CREATE on the entity)
//
// The intake itself is a Kafka consumer (internal/feed); these routes configure and read it. No route sends a due
// date: a due date exists only as the answer of jurisdiction-rules-svc.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/authz"
	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/envelope"
	"zoiko.io/obligations-svc/internal/feed"
	"zoiko.io/obligations-svc/internal/jurisdiction"
	"zoiko.io/obligations-svc/internal/middleware"
	"zoiko.io/obligations-svc/internal/store"
)

// FeedStore is the register-feed persistence the routes need.
type FeedStore interface {
	CreateFeedRule(ctx ctxT, tenantID string, req domain.CreateFeedRuleRequest, actor string) (*domain.FeedRule, error)
	ListFeedRules(ctx ctxT, tenantID, eventType string, includeRetired bool) ([]*domain.FeedRule, error)
	RetireFeedRule(ctx ctxT, tenantID, ruleID, actor, reason string) (*domain.FeedRule, error)
	ListFeedIntake(ctx ctxT, tenantID string, f domain.FeedIntakeFilter) ([]*domain.FeedIntake, error)
	FeedIntakeCounts(ctx ctxT, tenantID, legalEntityID string) (map[string]int, error)
}

type feedDeps struct {
	store  FeedStore
	intake *feed.Intake
}

// WithRegisterFeed enables the register-feed routes. Without it they answer 503.
func (h *Handler) WithRegisterFeed(s FeedStore, in *feed.Intake) *Handler {
	h.feed = &feedDeps{store: s, intake: in}
	return h
}

// RegisterRegisterFeedRoutes mounts the register-feed routes.
func RegisterRegisterFeedRoutes(r chi.Router, h *Handler) {
	r.Post("/v1/register-feed/rules", h.CreateFeedRule)
	r.Get("/v1/register-feed/rules", h.ListFeedRules)
	r.Post("/v1/register-feed/rules/{rule_id}/retire", h.RetireFeedRule)
	r.Get("/v1/register-feed/intake", h.ListFeedIntake)
	r.Get("/v1/obligation-calendar/register-feed", h.RegisterFeedGaps)
	r.Post("/v1/register-feed:reevaluate", h.ReevaluateFeed)
}

func (h *Handler) feedReady(w http.ResponseWriter, r *http.Request) bool {
	if h.feed == nil || h.feed.store == nil {
		writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "register_feed_unavailable"})
		return false
	}
	return true
}

func (h *Handler) feedCaller(w http.ResponseWriter, r *http.Request) (principal, tenant string, ok bool) {
	if principal, ok = h.requirePrincipal(w, r); !ok {
		return "", "", false
	}
	if tenant, ok = h.requireTenant(w, r); !ok {
		return "", "", false
	}
	return principal, tenant, true
}

func (h *Handler) writeFeedErr(w http.ResponseWriter, r *http.Request, what string, err error) {
	switch {
	case errors.Is(err, store.ErrFeedRuleNotFound):
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "register_feed_rule_not_found"})
	case errors.Is(err, store.ErrFeedRuleRetired):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "register_feed_rule_retired"})
	case errors.Is(err, domain.ErrFeedRuleInvalid):
		writeJSON(w, r, http.StatusUnprocessableEntity, map[string]string{"error": "register_feed_refused", "detail": err.Error()})
	case errors.Is(err, store.ErrFeedIntakeNotFound):
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "register_feed_intake_not_found"})
	default:
		h.writeStoreErr(w, r, what, err)
	}
}

// CreateFeedRule handles POST /v1/register-feed/rules.
func (h *Handler) CreateFeedRule(w http.ResponseWriter, r *http.Request) {
	if !h.feedReady(w, r) {
		return
	}
	principal, tenant, ok := h.feedCaller(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, r, principal, authz.PlatformScope, authz.ActionObligationDefinitionManage) {
		return
	}
	var req domain.CreateFeedRuleRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if field, why := req.Validate(); field != "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": field, "detail": why})
		return
	}
	if _, err := uuid.Parse(req.ObligationDefinitionID); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "obligation_definition_id"})
		return
	}
	def, err := h.store.GetDefinition(r.Context(), req.ObligationDefinitionID)
	if err != nil {
		h.writeStoreErr(w, r, "CreateFeedRule: definition lookup failed", err)
		return
	}
	if def.DefinitionStatus != "ACTIVE" {
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "obligation_definition_retired"})
		return
	}
	rule, err := h.feed.store.CreateFeedRule(r.Context(), tenant, req, principal)
	if err != nil {
		h.writeFeedErr(w, r, "CreateFeedRule failed", err)
		return
	}
	w.Header().Set("Location", "/v1/register-feed/rules/"+rule.RuleID)
	writeJSON(w, r, http.StatusCreated, rule)
}

// ListFeedRules handles GET /v1/register-feed/rules.
func (h *Handler) ListFeedRules(w http.ResponseWriter, r *http.Request) {
	if !h.feedReady(w, r) {
		return
	}
	principal, tenant, ok := h.feedCaller(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, r, principal, authz.PlatformScope, authz.ActionObligationDefinitionRead) {
		return
	}
	rules, err := h.feed.store.ListFeedRules(r.Context(), tenant, strings.TrimSpace(r.URL.Query().Get("event_type")), r.URL.Query().Get("include_retired") == "true")
	if err != nil {
		h.writeFeedErr(w, r, "ListFeedRules failed", err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"rules": rules, "count": len(rules)})
}

// RetireFeedRule handles POST /v1/register-feed/rules/{rule_id}/retire.
func (h *Handler) RetireFeedRule(w http.ResponseWriter, r *http.Request) {
	if !h.feedReady(w, r) {
		return
	}
	principal, tenant, ok := h.feedCaller(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, r, principal, authz.PlatformScope, authz.ActionObligationDefinitionManage) {
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": "reason"})
		return
	}
	rule, err := h.feed.store.RetireFeedRule(r.Context(), tenant, chi.URLParam(r, "rule_id"), principal, strings.TrimSpace(req.Reason))
	if err != nil {
		h.writeFeedErr(w, r, "RetireFeedRule failed", err)
		return
	}
	writeJSON(w, r, http.StatusOK, rule)
}

func (h *Handler) feedEntity(w http.ResponseWriter, r *http.Request, principal string, action string) (string, bool) {
	entity := strings.TrimSpace(r.URL.Query().Get("legal_entity_id"))
	if entity == "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": "legal_entity_id query parameter required for authorization"})
		return "", false
	}
	if _, err := uuid.Parse(entity); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "legal_entity_id"})
		return "", false
	}
	if !h.authorize(w, r, principal, entity, action) {
		return "", false
	}
	return entity, true
}

// ListFeedIntake handles GET /v1/register-feed/intake?legal_entity_id=&outcome=&gaps_only=true.
func (h *Handler) ListFeedIntake(w http.ResponseWriter, r *http.Request) {
	if !h.feedReady(w, r) {
		return
	}
	principal, tenant, ok := h.feedCaller(w, r)
	if !ok {
		return
	}
	entity, ok := h.feedEntity(w, r, principal, authz.ActionObligationRead)
	if !ok {
		return
	}
	f := domain.FeedIntakeFilter{LegalEntityID: entity, GapsOnly: r.URL.Query().Get("gaps_only") == "true"}
	if o := r.URL.Query().Get("outcome"); o != "" {
		if !domain.FeedOutcomes[o] {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "outcome"})
			return
		}
		f.Outcome = o
	}
	limit, _, ok := parsePaging(w, r)
	if !ok {
		return
	}
	f.Limit = limit
	rows, err := h.feed.store.ListFeedIntake(r.Context(), tenant, f)
	if err != nil {
		h.writeFeedErr(w, r, "ListFeedIntake failed", err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"intake": rows, "count": len(rows)})
}

// RegisterFeedGaps handles GET /v1/obligation-calendar/register-feed: the register events of one entity that are not
// deadlines, each with the reason, plus the count of every outcome. The calendar itself (GET /v1/obligation-calendar)
// stays a plain list of clocks; this is its companion, so a missing rule is shown and never read as "nothing due".
func (h *Handler) RegisterFeedGaps(w http.ResponseWriter, r *http.Request) {
	if !h.feedReady(w, r) {
		return
	}
	principal, tenant, ok := h.feedCaller(w, r)
	if !ok {
		return
	}
	entity, ok := h.feedEntity(w, r, principal, authz.ActionObligationRead)
	if !ok {
		return
	}
	limit, _, ok := parsePaging(w, r)
	if !ok {
		return
	}
	rows, err := h.feed.store.ListFeedIntake(r.Context(), tenant, domain.FeedIntakeFilter{LegalEntityID: entity, GapsOnly: true, Limit: limit})
	if err != nil {
		h.writeFeedErr(w, r, "RegisterFeedGaps failed", err)
		return
	}
	counts, err := h.feed.store.FeedIntakeCounts(r.Context(), tenant, entity)
	if err != nil {
		h.writeFeedErr(w, r, "RegisterFeedGaps counts failed", err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"legal_entity_id": entity, "gaps": rows, "gap_count": len(rows), "outcome_counts": counts,
		"note": "a gap is a register event with no certified due date; it is not a deadline until jurisdiction-rules-svc calculates one"})
}

// ReevaluateFeed handles POST /v1/register-feed:reevaluate {"legal_entity_id": "..."}.
func (h *Handler) ReevaluateFeed(w http.ResponseWriter, r *http.Request) {
	if !h.feedReady(w, r) {
		return
	}
	if h.feed.intake == nil {
		writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "register_feed_unavailable"})
		return
	}
	principal, tenant, ok := h.feedCaller(w, r)
	if !ok {
		return
	}
	var req struct {
		LegalEntityID string `json:"legal_entity_id"`
		Limit         int    `json:"limit"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if _, err := uuid.Parse(req.LegalEntityID); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "legal_entity_id"})
		return
	}
	if !h.authorize(w, r, principal, req.LegalEntityID, authz.ActionClockCreate) {
		return
	}
	if req.Limit <= 0 || req.Limit > 200 {
		req.Limit = 100
	}
	res, err := h.feed.intake.Reevaluate(r.Context(), tenant, req.LegalEntityID, principal, req.Limit)
	if err != nil {
		h.writeFeedErr(w, r, "ReevaluateFeed failed", err)
		return
	}
	writeJSON(w, r, http.StatusOK, res)
}

// ── the in-process evaluator ─────────────────────────────────────────────────

// FeedEvaluator reaches POST /v1/obligations/evaluate without a network hop and without the identity gate: the
// request is the system worker's own, made as the service principal for the event's tenant. Every rule of the
// handler (definition, entity registry, authorization of the principal, jurisdiction calculation) still applies.
type FeedEvaluator struct {
	h         *Handler
	principal string
}

// NewFeedEvaluator builds the evaluator the intake uses.
func (h *Handler) NewFeedEvaluator(principal string) *FeedEvaluator {
	return &FeedEvaluator{h: h, principal: principal}
}

// Evaluate implements feed.Evaluator.
func (e *FeedEvaluator) Evaluate(ctx context.Context, in feed.Evaluation) (feed.EvalResult, error) {
	if e.h.clocks == nil {
		return feed.EvalResult{}, errors.New("clocks are not enabled")
	}
	eventTime := in.EventTime.UTC()
	if now := e.h.clocks.now(); eventTime.After(now) {
		eventTime = now
	}
	body, _ := json.Marshal(map[string]any{
		"obligation": map[string]any{
			"obligation_definition_id": in.Rule.ObligationDefinitionID,
			"legal_entity_id":          in.LegalEntityID,
			"obligation_code":          in.Rule.RuleObligationCode,
			"created_by_principal_id":  e.principal,
		},
		"clock": map[string]any{
			"clock_class": in.Rule.ClockClass, "jurisdiction_code": in.JurisdictionCode, "rule_obligation_code": in.Rule.RuleObligationCode,
			"facts": in.Facts, "due_soon_days": in.Rule.DueSoonDays,
			"trigger": map[string]any{"event_id": in.EventID, "event_type": in.EventType, "event_time": eventTime.Format(time.RFC3339Nano),
				"source_object_type": in.SourceObjectType, "source_object_id": in.SourceObjectID},
		},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/obligations/evaluate", bytes.NewReader(body))
	if err != nil {
		return feed.EvalResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Principal-Id", e.principal)
	req.Header.Set("X-Tenant-Id", in.TenantID)
	req.Header.Set("X-Legal-Entity-Id", in.LegalEntityID)
	req.Header.Set("X-Correlation-ID", in.CorrelationID)
	req.Header.Set("Idempotency-Key", in.IdempotencyKey)
	env := envelope.Parse(req)
	ctx = envelope.WithEnvelope(ctx, env)
	ctx = middleware.WithTenant(ctx, in.TenantID)
	ctx = jurisdiction.WithSystemIdentity(ctx, jurisdiction.SystemIdentity{PrincipalID: e.principal, TenantID: in.TenantID})
	rec := httptest.NewRecorder()
	e.h.EvaluateObligation(rec, req.WithContext(ctx))
	raw, _ := io.ReadAll(rec.Body)
	var wire struct {
		Error      string `json:"error"`
		Code       string `json:"code"` // the problem+json form of error
		Detail     string `json:"detail"`
		Outcome    string `json:"outcome"`
		DecisionID string `json:"decision_id"`
		Obligation struct {
			ObligationID string `json:"obligation_id"`
		} `json:"obligation"`
		Clock struct {
			ClockID string `json:"clock_id"`
		} `json:"clock"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		e.h.log.Error("register feed: evaluate answered something unreadable", zap.Int("status", rec.Code), zap.Error(err))
		return feed.EvalResult{Status: http.StatusServiceUnavailable, Error: "unreadable_answer"}, nil
	}
	if wire.Error == "" {
		wire.Error = strings.ToLower(wire.Code)
	}
	return feed.EvalResult{Status: rec.Code, Error: wire.Error, Detail: wire.Detail, Outcome: wire.Outcome, DecisionID: wire.DecisionID,
		ObligationID: wire.Obligation.ObligationID, ClockID: wire.Clock.ClockID}, nil
}
