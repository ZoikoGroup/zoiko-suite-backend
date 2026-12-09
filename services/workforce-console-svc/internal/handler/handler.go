package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/workforce-console-svc/internal/domain"
	svcenvelope "zoiko.io/workforce-console-svc/internal/envelope"
	svcmiddleware "zoiko.io/workforce-console-svc/internal/middleware"
	"zoiko.io/workforce-console-svc/internal/store"
)

type Store interface {
	RegisterAction(ctx context.Context, a *domain.Action, m store.Meta) (bool, error)
	GetAction(ctx context.Context, id string) (*domain.Action, error)
	ListActions(ctx context.Context, f store.ListFilter) ([]domain.Action, string, int, error)
	Summary(ctx context.Context, entityIDs []string) ([]store.SummaryRow, error)
	Assign(ctx context.Context, id string, req domain.AssignRequest, m store.Meta) (*domain.Result, error)
	Transition(ctx context.Context, id string, req domain.TransitionRequest, m store.Meta) (*domain.Result, error)
	ListReceipts(ctx context.Context, actionID string, afterSeq int64, limit int) ([]domain.Receipt, int64, error)
}

type AuthZClient interface {
	CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error
}

type Handler struct {
	store       Store
	handoffs    HandoffStore
	eligibility EligibilityChecker
	authz       AuthZClient
	log         *zap.Logger
	now         func() time.Time
}

func New(s Store, a AuthZClient, log *zap.Logger) *Handler {
	return &Handler{store: s, authz: a, log: log, now: time.Now}
}

func RegisterRoutes(r chi.Router, h *Handler) {
	r.Route("/v1/workforce", func(r chi.Router) {
		r.Get("/summary", h.Summary)
		r.Get("/actions", h.ListActions)
		r.Post("/actions", h.RegisterAction)
		r.Get("/actions/{id}", h.GetAction)
		r.Post("/actions/{id}/assign", h.AssignAction)
		r.Post("/actions/{id}/transition", h.TransitionAction)
		r.Get("/actions/{id}/audit", h.ListAudit)
		registerHandoffRoutes(r, h)
	})
}

const restrictedTitle = "Restricted action"

// ── GET /v1/workforce/summary ────────────────────────────────────────────────

type summaryResponse struct {
	AsOf            time.Time          `json:"as_of"`
	EntityIDs       []string           `json:"entity_ids"`
	Total           int                `json:"total"`
	Overdue         int                `json:"overdue"`
	ByState         map[string]int     `json:"by_state"`
	ByType          map[string]int     `json:"by_type"`
	Groups          []store.SummaryRow `json:"groups"`
	DenominatorNote string             `json:"denominator_note"`
}

func (h *Handler) Summary(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	raw := strings.Split(r.URL.Query().Get("entity_ids"), ",")
	var entities []string
	for _, e := range raw {
		if e = strings.TrimSpace(e); e != "" {
			entities = append(entities, e)
		}
	}
	if len(entities) == 0 {
		writeError(w, http.StatusBadRequest, "missing_fields", "entity_ids is required")
		return
	}
	if len(entities) > 50 {
		writeError(w, http.StatusBadRequest, "too_many_entities", "at most 50 entities per request")
		return
	}
	// Every requested entity must be authorised. A forbidden entity refuses the
	// request instead of being silently dropped, so totals never quietly cover
	// less than was asked for (AT-02, AT-03).
	for _, e := range entities {
		if err := h.authz.CheckAllowed(r.Context(), principal, e, domain.ActionView); err != nil {
			h.writeAuthzErr(w, err)
			return
		}
	}
	rows, err := h.store.Summary(r.Context(), entities)
	if err != nil {
		h.storeErr(w, err)
		return
	}
	resp := summaryResponse{
		EntityIDs:       entities,
		ByState:         map[string]int{},
		ByType:          map[string]int{},
		Groups:          rows,
		DenominatorNote: "Counts cover the workforce action register only; people counts come from employee-master-svc.",
	}
	if resp.Groups == nil {
		resp.Groups = []store.SummaryRow{}
	}
	for _, g := range rows {
		resp.Total += g.Count
		resp.Overdue += g.Overdue
		resp.ByState[g.State] += g.Count
		resp.ByType[g.ActionType] += g.Count
	}
	// The ETag covers the data, not the clock, so an unchanged register yields
	// the same tag and a conditional GET gets 304.
	body, _ := json.Marshal(resp)
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:8]) + `"`
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	resp.AsOf = h.now().UTC()
	writeJSON(w, http.StatusOK, resp)
}

// ── GET /v1/workforce/actions ────────────────────────────────────────────────

type listResponse struct {
	Items      []domain.Action `json:"items"`
	NextCursor string          `json:"next_cursor,omitempty"`
	// Total counts every action matching the filter, not just this page.
	Total int `json:"total"`
}

func (h *Handler) ListActions(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	f := store.ListFilter{
		EntityID:  strings.TrimSpace(q.Get("entity_id")),
		Type:      strings.ToUpper(q.Get("type")),
		State:     strings.ToUpper(q.Get("state")),
		DueWindow: q.Get("due_window"),
		Owner:     q.Get("owner"),
		Cursor:    q.Get("cursor"),
	}
	if f.EntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "entity_id is required")
		return
	}
	if f.Type != "" && !domain.ActionType(f.Type).Valid() {
		writeError(w, http.StatusBadRequest, "invalid_type", "type is not a known action type")
		return
	}
	if f.State != "" && !domain.State(f.State).Valid() {
		writeError(w, http.StatusBadRequest, "invalid_state", "state is not a known action state")
		return
	}
	switch f.DueWindow {
	case "", "overdue", "due_soon", "no_due":
	default:
		writeError(w, http.StatusBadRequest, "invalid_due_window", "due_window must be overdue, due_soon or no_due")
		return
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be between 1 and 100")
			return
		}
		f.Limit = n
	}
	if err := h.authz.CheckAllowed(r.Context(), principal, f.EntityID, domain.ActionView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	items, next, total, err := h.store.ListActions(r.Context(), f)
	if errors.Is(err, store.ErrInvalidCursor) {
		writeError(w, http.StatusBadRequest, "invalid_cursor", "cursor is not valid")
		return
	}
	if err != nil {
		h.storeErr(w, err)
		return
	}
	privileged := h.canSeePrivileged(r.Context(), principal, f.EntityID)
	for i := range items {
		redactAction(&items[i], privileged)
	}
	if items == nil {
		items = []domain.Action{}
	}
	writeJSON(w, http.StatusOK, listResponse{Items: items, NextCursor: next, Total: total})
}

// ── POST /v1/workforce/actions ───────────────────────────────────────────────

func (h *Handler) RegisterAction(w http.ResponseWriter, r *http.Request) {
	var req domain.RegisterRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	meta, ok := h.meta(w, r, principal)
	if !ok {
		return
	}
	a, msg := buildAction(req)
	if msg != "" {
		writeError(w, http.StatusBadRequest, "invalid_action", msg)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principal, a.LegalEntityID, domain.ActionRegister); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	a.TenantID = svcmiddleware.TenantFromContext(r.Context())
	created, err := h.store.RegisterAction(r.Context(), a, meta)
	if err != nil {
		h.domainErr(w, err)
		return
	}
	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	redactAction(a, h.canSeePrivileged(r.Context(), principal, a.LegalEntityID))
	writeJSON(w, status, a)
}

func buildAction(req domain.RegisterRequest) (*domain.Action, string) {
	req.Title = strings.TrimSpace(req.Title)
	req.SourceRef = strings.TrimSpace(req.SourceRef)
	req.SourceService = strings.TrimSpace(req.SourceService)
	req.OwnerRole = strings.TrimSpace(req.OwnerRole)
	if req.LegalEntityID == "" || req.SourceRef == "" || req.SourceService == "" || req.Title == "" || req.OwnerRole == "" {
		return nil, "legal_entity_id, action_type, source_service, source_ref, title and owner_role are required"
	}
	if !req.ActionType.Valid() {
		return nil, "action_type must be ONBOARDING, LEAVE, ELIGIBILITY, HR_CASE or LIFECYCLE"
	}
	if len(req.Title) > 500 || len(req.SourceRef) > 255 || len(req.SourceService) > 100 || len(req.OwnerRole) > 100 {
		return nil, "title, source_ref, source_service or owner_role is too long"
	}
	privacy := req.PrivacyClass
	if privacy == "" {
		privacy = domain.PrivacyInternal
	}
	if !privacy.Valid() {
		return nil, "privacy_class must be INTERNAL, RESTRICTED or PRIVILEGED"
	}
	tz := strings.TrimSpace(req.Timezone)
	if tz == "" {
		tz = "UTC"
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return nil, "timezone must be an IANA zone such as Europe/London"
	}
	var due *time.Time
	if s := strings.TrimSpace(req.DueAt); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t, err = time.Parse("2006-01-02", s)
		}
		if err != nil {
			return nil, "due_at must be YYYY-MM-DD or RFC 3339"
		}
		t = t.UTC()
		due = &t
	}
	var emp *string
	if req.EmployeeID != nil && *req.EmployeeID != "" {
		if _, err := uuid.Parse(*req.EmployeeID); err != nil {
			return nil, "employee_id must be a UUID"
		}
		emp = req.EmployeeID
	}
	var assigned *string
	if s := strings.TrimSpace(req.AssignedTo); s != "" {
		assigned = &s
	}
	return &domain.Action{
		ActionID: uuid.NewString(), LegalEntityID: req.LegalEntityID, ActionType: req.ActionType,
		SourceService: req.SourceService, SourceRef: req.SourceRef, EmployeeID: emp, Title: req.Title,
		OwnerRole: req.OwnerRole, AssignedTo: assigned, DueAt: due, Timezone: tz, State: domain.StateOpen,
		PrivacyClass: privacy, EvidenceRefs: []string{},
	}, ""
}

// ── GET /v1/workforce/actions/{id} ───────────────────────────────────────────

type permitted struct {
	NextState      domain.State `json:"next_state"`
	RequiredAction string       `json:"required_action"`
	Authorized     bool         `json:"authorized"`
}

type detailResponse struct {
	Action    *domain.Action   `json:"action"`
	Permitted []permitted      `json:"permitted_actions"`
	Audit     []domain.Receipt `json:"audit_excerpt"`
	// Note says plainly that Permitted is authorization only; the guards run
	// again, on the locked row, when the command is sent.
	Note string `json:"note"`
}

func (h *Handler) GetAction(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	a, ok := h.loadAuthorized(w, r, principal, domain.ActionView)
	if !ok {
		return
	}
	privileged := h.canSeePrivileged(r.Context(), principal, a.LegalEntityID)
	redactAction(a, privileged)
	var perms []permitted
	for _, next := range domain.NextStates(a.State) {
		req := domain.RequiredAction(a.State, next)
		perms = append(perms, permitted{
			NextState: next, RequiredAction: req,
			Authorized: h.authz.CheckAllowed(r.Context(), principal, a.LegalEntityID, req) == nil,
		})
	}
	if perms == nil {
		perms = []permitted{}
	}
	receipts, _, err := h.store.ListReceipts(r.Context(), a.ActionID, 0, 200)
	if err != nil {
		h.storeErr(w, err)
		return
	}
	if len(receipts) > 5 {
		receipts = receipts[len(receipts)-5:]
	}
	for i := range receipts {
		redactReceipt(&receipts[i], privileged, a.PrivacyClass)
	}
	if receipts == nil {
		receipts = []domain.Receipt{}
	}
	writeJSON(w, http.StatusOK, detailResponse{
		Action: a, Permitted: perms, Audit: receipts,
		Note: "permitted_actions reflects authorization only; the server re-checks the guards when a transition is sent.",
	})
}

// ── POST /v1/workforce/actions/{id}/assign ───────────────────────────────────

func (h *Handler) AssignAction(w http.ResponseWriter, r *http.Request) {
	var req domain.AssignRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	req.AssignedTo = strings.TrimSpace(req.AssignedTo)
	if req.AssignedTo == "" || req.ExpectedVersion < 1 {
		writeError(w, http.StatusBadRequest, "missing_fields", "assigned_to and expected_version are required")
		return
	}
	if len(req.Reason) > domain.MaxReasonLen {
		writeError(w, http.StatusBadRequest, "invalid_reason", "reason is too long")
		return
	}
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	meta, ok := h.meta(w, r, principal)
	if !ok {
		return
	}
	a, ok := h.loadAuthorized(w, r, principal, domain.ActionAssign)
	if !ok {
		return
	}
	res, err := h.store.Assign(r.Context(), a.ActionID, req, meta)
	if err != nil {
		h.domainErr(w, err)
		return
	}
	h.writeResult(w, r, principal, res)
}

// ── POST /v1/workforce/actions/{id}/transition ───────────────────────────────

func (h *Handler) TransitionAction(w http.ResponseWriter, r *http.Request) {
	var req domain.TransitionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	req.NextState = domain.State(strings.ToUpper(string(req.NextState)))
	if !req.NextState.Valid() || req.ExpectedVersion < 1 {
		writeError(w, http.StatusBadRequest, "missing_fields", "next_state and expected_version are required")
		return
	}
	if len(req.Reason) > domain.MaxReasonLen {
		writeError(w, http.StatusBadRequest, "invalid_reason", "reason is too long")
		return
	}
	if len(req.EvidenceRef) > domain.MaxEvidenceRefLen {
		writeError(w, http.StatusBadRequest, "invalid_evidence", "evidence_ref is too long")
		return
	}
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	meta, ok := h.meta(w, r, principal)
	if !ok {
		return
	}
	// Authorization first, on the entity the action belongs to. Button
	// visibility is never authorization (spec section 04).
	a, ok := h.loadAuthorized(w, r, principal, domain.ActionView)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principal, a.LegalEntityID, domain.RequiredAction(a.State, req.NextState)); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	// Mandatory onboarding prerequisite (AT-10, D04), after authorization and
	// before anything is recorded.
	if !h.checkEligibility(w, r, a, req.NextState, meta.CorrelationID) {
		return
	}
	res, err := h.store.Transition(r.Context(), a.ActionID, req, meta)
	if err != nil {
		h.domainErr(w, err)
		return
	}
	h.writeResult(w, r, principal, res)
}

func (h *Handler) writeResult(w http.ResponseWriter, r *http.Request, principal string, res *domain.Result) {
	privileged := h.canSeePrivileged(r.Context(), principal, res.Action.LegalEntityID)
	redactAction(&res.Action, privileged)
	redactReceipt(&res.Receipt, privileged, res.Action.PrivacyClass)
	writeJSON(w, http.StatusOK, res)
}

// ── GET /v1/workforce/actions/{id}/audit ─────────────────────────────────────

type auditResponse struct {
	Items      []domain.Receipt `json:"items"`
	NextCursor string           `json:"next_cursor,omitempty"`
}

func (h *Handler) ListAudit(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	a, ok := h.loadAuthorized(w, r, principal, domain.ActionView)
	if !ok {
		return
	}
	var after int64
	if c := r.URL.Query().Get("cursor"); c != "" {
		n, err := strconv.ParseInt(c, 10, 64)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "invalid_cursor", "cursor is not valid")
			return
		}
		after = n
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be between 1 and 200")
			return
		}
		limit = n
	}
	items, next, err := h.store.ListReceipts(r.Context(), a.ActionID, after, limit)
	if err != nil {
		h.storeErr(w, err)
		return
	}
	privileged := h.canSeePrivileged(r.Context(), principal, a.LegalEntityID)
	for i := range items {
		redactReceipt(&items[i], privileged, a.PrivacyClass)
	}
	if items == nil {
		items = []domain.Receipt{}
	}
	resp := auditResponse{Items: items}
	if next > 0 {
		resp.NextCursor = strconv.FormatInt(next, 10)
	}
	writeJSON(w, http.StatusOK, resp)
}

// ── helpers ──────────────────────────────────────────────────────────────────

// loadAuthorized reads the action then authorizes `action` on ITS entity. An id
// from another tenant is a 404 (row level security hides it), never a 403 that
// would confirm it exists.
func (h *Handler) loadAuthorized(w http.ResponseWriter, r *http.Request, principal, action string) (*domain.Action, bool) {
	a, err := h.store.GetAction(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.domainErr(w, err)
		return nil, false
	}
	if err := h.authz.CheckAllowed(r.Context(), principal, a.LegalEntityID, action); err != nil {
		h.writeAuthzErr(w, err)
		return nil, false
	}
	return a, true
}

func (h *Handler) canSeePrivileged(ctx context.Context, principal, entity string) bool {
	return h.authz.CheckAllowed(ctx, principal, entity, domain.ActionViewPrivileged) == nil
}

func redactAction(a *domain.Action, privileged bool) {
	if a.PrivacyClass != domain.PrivacyPrivileged || privileged {
		return
	}
	a.Title = restrictedTitle
	a.EmployeeID = nil
	a.SourceRef = ""
	a.EvidenceRefs = []string{}
	a.Redacted = true
}

func redactReceipt(rc *domain.Receipt, privileged bool, class domain.PrivacyClass) {
	if class != domain.PrivacyPrivileged || privileged {
		return
	}
	rc.Reason = nil
	rc.EvidenceRef = nil
	rc.Redacted = true
}

func (h *Handler) requirePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	p := r.Header.Get("X-Principal-Id")
	if p == "" {
		writeError(w, http.StatusUnauthorized, "identity_missing", string(domain.ErrIdentityMissing))
		return "", false
	}
	if svcmiddleware.TenantFromContext(r.Context()) == "" {
		writeError(w, http.StatusUnauthorized, "identity_missing", string(domain.ErrIdentityMissing))
		return "", false
	}
	return p, true
}

// meta gathers what every command must carry. The idempotency key is required
// on every state-changing call: replay protection is not optional (INV-08).
func (h *Handler) meta(w http.ResponseWriter, r *http.Request, principal string) (store.Meta, bool) {
	env := svcenvelope.MustFromContext(r.Context())
	key := env.IdempotencyKey
	if key == "" {
		key = strings.TrimSpace(r.Header.Get(svcenvelope.HeaderIdempotencyKey))
	}
	if key == "" {
		writeError(w, http.StatusBadRequest, "idempotency_key_required", "send an Idempotency-Key header on every state-changing call")
		return store.Meta{}, false
	}
	if len(key) > 255 {
		writeError(w, http.StatusBadRequest, "invalid_idempotency_key", "Idempotency-Key is too long")
		return store.Meta{}, false
	}
	cid := r.Header.Get("X-Correlation-ID")
	if cid == "" {
		cid = uuid.NewString()
	}
	return store.Meta{Actor: principal, CorrelationID: cid, IdempotencyKey: key}, true
}

func (h *Handler) writeAuthzErr(w http.ResponseWriter, err error) {
	if errors.Is(err, domain.ErrAuthorizationDenied) {
		writeError(w, http.StatusForbidden, "forbidden", err.Error())
		return
	}
	writeError(w, http.StatusServiceUnavailable, "authz_unavailable", err.Error())
}

func (h *Handler) storeErr(w http.ResponseWriter, err error) {
	h.log.Error("workforce store error", zap.Error(err))
	writeError(w, http.StatusServiceUnavailable, "store_unavailable", "the register could not be read or written")
}

// domainErr maps a rule refusal to its status. Messages are the fixed domain
// strings only, never database text or record content (AT-16).
func (h *Handler) domainErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, "action_not_found", err.Error())
	case errors.Is(err, domain.ErrVersionConflict):
		writeError(w, http.StatusConflict, "version_conflict", err.Error())
	case errors.Is(err, domain.ErrInvalidTransition):
		writeError(w, http.StatusConflict, "invalid_transition", err.Error())
	case errors.Is(err, domain.ErrTerminal):
		writeError(w, http.StatusConflict, "action_final", err.Error())
	case errors.Is(err, domain.ErrSeparationOfDuties):
		writeError(w, http.StatusForbidden, "separation_of_duties", err.Error())
	case errors.Is(err, domain.ErrNotAssigned):
		writeError(w, http.StatusForbidden, "not_assigned", err.Error())
	case errors.Is(err, domain.ErrReasonRequired):
		writeError(w, http.StatusUnprocessableEntity, "reason_required", err.Error())
	case errors.Is(err, domain.ErrEvidenceRequired):
		writeError(w, http.StatusUnprocessableEntity, "evidence_required", err.Error())
	case errors.Is(err, domain.ErrIdempotencyReuse):
		writeError(w, http.StatusUnprocessableEntity, "idempotency_key_reuse", err.Error())
	case errors.Is(err, domain.ErrIdentityMissing):
		writeError(w, http.StatusUnauthorized, "identity_missing", err.Error())
	case errors.Is(err, domain.ErrHandoffNotFound):
		writeError(w, http.StatusNotFound, "handoff_not_found", err.Error())
	case errors.Is(err, domain.ErrActionNotCompleted):
		writeError(w, http.StatusConflict, "action_not_completed", err.Error())
	case errors.Is(err, domain.ErrHandoffExists):
		writeError(w, http.StatusConflict, "handoff_exists", err.Error())
	case errors.Is(err, domain.ErrHandoffTransition):
		writeError(w, http.StatusConflict, "handoff_invalid_transition", err.Error())
	case errors.Is(err, domain.ErrSelfAcknowledge):
		writeError(w, http.StatusForbidden, "separation_of_duties", err.Error())
	case errors.Is(err, domain.ErrNotHandoffType):
		writeError(w, http.StatusUnprocessableEntity, "not_handoff_type", err.Error())
	case errors.Is(err, domain.ErrNoEmployeeLink):
		writeError(w, http.StatusUnprocessableEntity, "no_employee_link", err.Error())
	case errors.Is(err, domain.ErrNoCompletionRecord):
		writeError(w, http.StatusUnprocessableEntity, "no_completion_record", err.Error())
	case errors.Is(err, domain.ErrSourceEventMismatch):
		writeError(w, http.StatusUnprocessableEntity, "source_event_mismatch", err.Error())
	case errors.Is(err, domain.ErrInvalidAcknowledge):
		writeError(w, http.StatusBadRequest, "invalid_acknowledgement", err.Error())
	default:
		h.storeErr(w, err)
	}
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error_code": code, "error_message": msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
