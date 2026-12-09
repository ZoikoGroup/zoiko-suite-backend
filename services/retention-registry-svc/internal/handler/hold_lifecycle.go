package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/retention-registry-svc/internal/domain"
	svcenvelope "zoiko.io/retention-registry-svc/internal/envelope"
	"zoiko.io/retention-registry-svc/internal/events"
	"zoiko.io/retention-registry-svc/internal/outbox"
)

// Actions for the hold lifecycle. LEGAL_HOLD_APPROVE is new (access-control-svc
// migration 000070); the rest reuse the registered LEGAL_HOLD_* actions.
const (
	LegalHoldApprove = "LEGAL_HOLD_APPROVE"
	LegalHoldManage  = "LEGAL_HOLD_MANAGE"
)

func correlationFrom(r *http.Request) string {
	correlationID := r.Header.Get("X-Correlation-ID")
	if env, ok := svcenvelope.FromContext(r.Context()); ok && env.CorrelationID != "" {
		correlationID = env.CorrelationID
	}
	return correlationID
}

// holdOutbox builds the outbox event for a change to a hold.
func holdOutbox(eventType string, hld *domain.LegalHold, principalID, correlationID string) outbox.Event {
	tenant := ""
	if hld.TenantID != nil {
		tenant = *hld.TenantID
	}
	return outbox.Event{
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
			TenantID:      tenant,
			ActorID:       principalID,
			CorrelationID: correlationID,
			OccurredAt:    time.Now().UTC(),
			Payload:       hld,
		},
		CorrelationID: correlationID,
		TenantID:      hld.TenantID,
	}
}

// holdCommandRequest is the optional body of a lifecycle command.
type holdCommandRequest struct {
	Reason           string `json:"reason"`
	ExpectedRevision *int   `json:"expected_revision"`
}

func decodeOptional(r *http.Request, v any) error {
	if r.ContentLength == 0 {
		return nil
	}
	return json.NewDecoder(r.Body).Decode(v)
}

func (h *Handler) writeHoldErr(w http.ResponseWriter, what string, err error) {
	switch {
	case errors.Is(err, domain.ErrLegalHoldNotFound):
		writeError(w, http.StatusNotFound, "legal hold not found")
	case errors.Is(err, domain.ErrTenantMissing):
		writeError(w, http.StatusUnauthorized, "X-Tenant-Id header is required")
	case errors.Is(err, domain.ErrHoldWrongState):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrHoldStaleRevision):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrHoldSelfDecision):
		writeError(w, http.StatusForbidden, "maker-checker violation: "+err.Error())
	case errors.Is(err, domain.ErrHoldReasonRequired):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		h.logger.Error(what, zap.Error(err))
		writeError(w, http.StatusInternalServerError, what)
	}
}

// loadHoldForCommand does the steps every hold command shares, in the order the
// release route established: the tenant-scoped fetch first (another tenant's hold
// is a 404), then authorization against that hold's own scope.
func (h *Handler) loadHoldForCommand(w http.ResponseWriter, r *http.Request, action string) (*domain.LegalHold, string, string, bool) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return nil, "", "", false
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return nil, "", "", false
	}
	hld, err := h.store.FindLegalHoldByID(r.Context(), chi.URLParam(r, "id"), tenantID)
	if err != nil {
		h.writeHoldErr(w, "failed to fetch legal hold", err)
		return nil, "", "", false
	}
	scope := ""
	if hld.TenantID != nil {
		scope = *hld.TenantID
	}
	if !h.authorize(w, r, principalID, scope, action) {
		return nil, "", "", false
	}
	return hld, tenantID, principalID, true
}

// holdCommand builds the handler for one lifecycle command.
func (h *Handler) holdCommand(cmd domain.HoldCommand, action, eventType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req holdCommandRequest
		if err := decodeOptional(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		existing, tenantID, principalID, ok := h.loadHoldForCommand(w, r, action)
		if !ok {
			return
		}
		correlationID := correlationFrom(r)
		updated, err := h.store.TransitionLegalHold(r.Context(), domain.TransitionInput{
			ID: existing.LegalHoldID, CallerTenantID: tenantID, Command: cmd, Actor: principalID,
			Reason: req.Reason, ExpectedRevision: req.ExpectedRevision,
		}, correlationID, holdOutbox(eventType, existing, principalID, correlationID))
		if err != nil {
			h.writeHoldErr(w, "failed to "+strings.ToLower(string(cmd))+" legal hold", err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

type reviewRequest struct {
	Outcome          string  `json:"outcome"`
	Note             string  `json:"note"`
	NextReviewAt     *string `json:"next_review_at"`
	ExpectedRevision *int    `json:"expected_revision"`
}

// ReviewLegalHold handles POST /v1/legal-holds/{id}/review. It records the review
// and moves the review dates; it never changes protection.
func (h *Handler) ReviewLegalHold(w http.ResponseWriter, r *http.Request) {
	var req reviewRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if !domain.ValidReviewOutcome(req.Outcome) {
		writeError(w, http.StatusBadRequest, "outcome must be CONFIRM, EXTEND, NARROW, RELEASE_REQUESTED or LEGAL_DECISION_PENDING")
		return
	}
	note, ok := domain.NormaliseText(req.Note)
	if !ok {
		writeError(w, http.StatusBadRequest, "note is required: record the counsel rationale")
		return
	}
	var next *time.Time
	if req.NextReviewAt != nil {
		t, err := time.Parse(time.RFC3339, *req.NextReviewAt)
		if err != nil {
			writeError(w, http.StatusBadRequest, "next_review_at must be RFC3339")
			return
		}
		if !t.After(time.Now()) {
			writeError(w, http.StatusBadRequest, "next_review_at must be in the future")
			return
		}
		next = &t
	}
	existing, tenantID, principalID, ok := h.loadHoldForCommand(w, r, LegalHoldManage)
	if !ok {
		return
	}
	correlationID := correlationFrom(r)
	updated, err := h.store.ReviewLegalHold(r.Context(), domain.ReviewInput{
		ID: existing.LegalHoldID, CallerTenantID: tenantID, Actor: principalID,
		Outcome: req.Outcome, Note: note, NextReviewAt: next, ExpectedRevision: req.ExpectedRevision,
	}, correlationID, holdOutbox("legal_hold.reviewed", existing, principalID, correlationID))
	if err != nil {
		h.writeHoldErr(w, "failed to record legal hold review", err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// ListHoldEvents handles GET /v1/legal-holds/{id}/events.
func (h *Handler) ListHoldEvents(w http.ResponseWriter, r *http.Request) {
	existing, tenantID, _, ok := h.loadHoldForCommand(w, r, LegalHoldRead)
	if !ok {
		return
	}
	evts, err := h.store.ListHoldEvents(r.Context(), existing.LegalHoldID, tenantID)
	if err != nil {
		h.writeHoldErr(w, "failed to list legal hold events", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": evts, "total": len(evts)})
}

// HoldSummary handles GET /v1/legal-holds/summary: the register's counters from one
// scoped read. There is deliberately no "disposition blocked" counter: this service
// does not hold the disposition queue, so it has no honest number for it.
func (h *Handler) HoldSummary(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, r, principalID, tenantID, LegalHoldRead) {
		return
	}
	sum, err := h.store.SummariseHolds(r.Context(), tenantID, time.Now().UTC())
	if err != nil {
		h.writeHoldErr(w, "failed to summarise legal holds", err)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}
