package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/authz"
	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/middleware"
	"zoiko.io/obligations-svc/internal/store"
)

// Governed redrive of quarantined outbox events (Round 2 directive Q16). The durable relay quarantines a row only when
// it can never be delivered as it is (or when the old ten-attempt cap had stranded it); an operator who has fixed the
// cause puts it back here. A redrive never re-runs a business command and never changes an event id or payload: the
// relay publishes the original row. Authorization is per legal entity and separate for each duty:
//
//	OUTBOX_PARKED_READ      list quarantined events                    (reused, access-control 000080)
//	OUTBOX_EVENT_REQUEUE    redrive ONE quarantined event              (reused, access-control 000080)
//	OUTBOX_REDRIVE_REQUEST  request a scoped redrive                   (reused, access-control 000092)
//	OUTBOX_REDRIVE_APPROVE  approve or reject a bulk redrive           (reused, access-control 000092)
//	OUTBOX_REDRIVE_READ     read redrive requests and their outcome    (reused, access-control 000092)
//
// A scoped redrive of at most DirectLimit rows (default 25) executes at once for one authorized actor. A larger one is
// BULK: maker-checker. It waits, time-bounded, for a different actor to approve it.
const (
	actionOutboxParkedRead     = "OUTBOX_PARKED_READ"
	actionOutboxEventRequeue   = "OUTBOX_EVENT_REQUEUE"
	actionOutboxRedriveRequest = "OUTBOX_REDRIVE_REQUEST"
	actionOutboxRedriveApprove = "OUTBOX_REDRIVE_APPROVE"
	actionOutboxRedriveRead    = "OUTBOX_REDRIVE_READ"
)

// RedriveConfig is the redrive policy. Defaults and ceilings (ZS-LEG-DEC-083 G4): direct limit 25, approval window 24h,
// at most 500 rows per redrive; configuration may only tighten them. RateLimit requests per actor per RateWindow.
type RedriveConfig struct {
	DirectLimit int
	ApprovalTTL time.Duration
	MaxRows     int
	RateLimit   int
	RateWindow  time.Duration
	// ConsumerInboxConfirmed (Q25): REDRIVE_CONSUMER_INBOX_CONFIRMED. An UNVERIFIED operator attestation that every
	// consumer deduplicates redriven events by event id. This service has no way to check it. Default false: a BULK
	// redrive is refused (409 consumer_inbox_not_confirmed). Dry run and single-event requeue are unaffected.
	ConsumerInboxConfirmed bool
}

// DefaultRedriveConfig is the policy used when nothing is configured.
func DefaultRedriveConfig() RedriveConfig {
	return RedriveConfig{DirectLimit: 25, ApprovalTTL: 24 * time.Hour, MaxRows: 500, RateLimit: 10, RateWindow: time.Hour}
}

// RedriveConfigFromEnv reads OUTBOX_REDRIVE_DIRECT_LIMIT (1..25), OUTBOX_REDRIVE_APPROVAL_TTL (a Go duration, 5m..24h),
// OUTBOX_REDRIVE_MAX_ROWS (direct limit..500), OUTBOX_REDRIVE_RATE_LIMIT (1..1000 requests per actor) and
// OUTBOX_REDRIVE_RATE_WINDOW (1m..24h). A value that is set but invalid is an error, never a fallback.
func RedriveConfigFromEnv() (RedriveConfig, error) {
	c := DefaultRedriveConfig()
	if v := strings.TrimSpace(os.Getenv("OUTBOX_REDRIVE_DIRECT_LIMIT")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > store.MaxDirectLimit {
			return c, fmt.Errorf("OUTBOX_REDRIVE_DIRECT_LIMIT must be an integer from 1 to 25, got %q", v)
		}
		c.DirectLimit = n
	}
	if v := strings.TrimSpace(os.Getenv("OUTBOX_REDRIVE_APPROVAL_TTL")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 5*time.Minute || d > store.MaxApprovalTTL {
			return c, fmt.Errorf("OUTBOX_REDRIVE_APPROVAL_TTL must be a duration from 5m to 24h, got %q", v)
		}
		c.ApprovalTTL = d
	}
	if v := strings.TrimSpace(os.Getenv("OUTBOX_REDRIVE_MAX_ROWS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > store.MaxBulkRows {
			return c, fmt.Errorf("OUTBOX_REDRIVE_MAX_ROWS must be an integer from 1 to 500, got %q", v)
		}
		c.MaxRows = n
	}
	if v := strings.TrimSpace(os.Getenv("OUTBOX_REDRIVE_RATE_LIMIT")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 1000 {
			return c, fmt.Errorf("OUTBOX_REDRIVE_RATE_LIMIT must be an integer from 1 to 1000, got %q", v)
		}
		c.RateLimit = n
	}
	if v := strings.TrimSpace(os.Getenv("OUTBOX_REDRIVE_RATE_WINDOW")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Minute || d > 24*time.Hour {
			return c, fmt.Errorf("OUTBOX_REDRIVE_RATE_WINDOW must be a duration from 1m to 24h, got %q", v)
		}
		c.RateWindow = d
	}
	if v := strings.TrimSpace(os.Getenv("REDRIVE_CONSUMER_INBOX_CONFIRMED")); v != "" {
		switch v {
		case "true":
			c.ConsumerInboxConfirmed = true
		case "false":
			c.ConsumerInboxConfirmed = false
		default:
			return c, fmt.Errorf("REDRIVE_CONSUMER_INBOX_CONFIRMED must be exactly true or false, got %q", v)
		}
	}
	if c.MaxRows < c.DirectLimit {
		return c, fmt.Errorf("OUTBOX_REDRIVE_MAX_ROWS (%d) cannot be below OUTBOX_REDRIVE_DIRECT_LIMIT (%d)", c.MaxRows, c.DirectLimit)
	}
	return c, nil
}

// redriveError writes the service's RFC 9457 problem (writeJSON renders a map with an "error" code as one).
func redriveError(w http.ResponseWriter, r *http.Request, status int, detail string) {
	code := map[int]string{
		http.StatusBadRequest: "invalid_request", http.StatusUnauthorized: "identity_missing", http.StatusForbidden: "forbidden",
		http.StatusNotFound: "not_found", http.StatusConflict: "conflict", http.StatusGone: "redrive_expired",
		http.StatusUnprocessableEntity: "unprocessable", http.StatusTooManyRequests: "rate_limited", http.StatusServiceUnavailable: "authorization_unavailable",
	}[status]
	if code == "" {
		code = "internal_error"
	}
	writeJSON(w, r, status, map[string]any{"error": code, "detail": detail})
}

// OutboxRedriveHandler serves the quarantine list and the governed redrive.
type OutboxRedriveHandler struct {
	authz  authz.Client
	store  store.OutboxRedriveStore
	logger *zap.Logger
	cfg    RedriveConfig
}

func NewOutboxRedriveHandler(a authz.Client, s store.OutboxRedriveStore, logger *zap.Logger, cfg RedriveConfig) *OutboxRedriveHandler {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &OutboxRedriveHandler{authz: a, store: s, logger: logger, cfg: cfg}
}

func RegisterOutboxRedriveRoutes(r chi.Router, h *OutboxRedriveHandler) {
	r.Get("/v1/admin/outbox/parked", h.ListParked)
	r.Post("/v1/admin/outbox/redrives", h.RequestRedrive)
	r.Get("/v1/admin/outbox/redrives", h.ListRedrives)
	r.Get("/v1/admin/outbox/redrives/{redrive_id}", h.GetRedrive)
	r.Post("/v1/admin/outbox/redrives/{redrive_id}/approve", h.ApproveRedrive)
	r.Post("/v1/admin/outbox/redrives/{redrive_id}/reject", h.RejectRedrive)
	r.Post("/v1/admin/outbox/{outbox_event_id}/requeue", h.Requeue)
}

func (h *OutboxRedriveHandler) policy() store.RedrivePolicy {
	return store.RedrivePolicy{DirectLimit: h.cfg.DirectLimit, ApprovalTTL: h.cfg.ApprovalTTL, MaxRows: h.cfg.MaxRows,
		RateLimit: h.cfg.RateLimit, RateWindow: h.cfg.RateWindow, ConsumerInboxConfirmed: h.cfg.ConsumerInboxConfirmed}
}

func redrivePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	p := strings.TrimSpace(r.Header.Get("X-Principal-Id"))
	if p == "" {
		redriveError(w, r, http.StatusUnauthorized, "X-Principal-Id header is required")
		return "", false
	}
	if middleware.TenantFromContext(r.Context()) == "" {
		writeJSON(w, r, http.StatusUnauthorized, map[string]any{"error": "tenant_missing"})
		return "", false
	}
	return p, true
}

// allowed fails closed: anything but an explicit grant is a refusal.
func (h *OutboxRedriveHandler) allowed(w http.ResponseWriter, r *http.Request, principal, entity, action string) bool {
	if err := h.authz.CheckAllowed(r.Context(), principal, entity, r.Header.Get("X-Tenant-Id"), action, r.Header.Get("X-Correlation-ID")); err != nil {
		if errors.Is(err, domain.ErrAuthorizationDenied) {
			redriveError(w, r, http.StatusForbidden, "not authorized to perform this action")
		} else {
			redriveError(w, r, http.StatusServiceUnavailable, "authorization service unavailable")
		}
		return false
	}
	return true
}

// ListParked returns the quarantined events of one legal entity, oldest first: OUTBOX_PARKED_READ on that entity.
func (h *OutboxRedriveHandler) ListParked(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	entity := q.Get("legal_entity_id")
	if entity == "" {
		redriveError(w, r, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	principal, ok := redrivePrincipal(w, r)
	if !ok || !h.allowed(w, r, principal, entity, actionOutboxParkedRead) {
		return
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	list, err := h.store.ListParkedOutboxEvents(r.Context(), entity, q.Get("event_type"), limit, offset)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]interface{}{"parked": list, "count": len(list)})
}

type requeueRequest struct {
	Reason      string `json:"reason"`
	EvidenceRef string `json:"evidence_ref"`
}

// Requeue redrives ONE quarantined event: OUTBOX_EVENT_REQUEUE on the event's legal entity, by one actor. A reason is
// required and the redrive is recorded append-only.
//
//	200 -> the recorded requeue
//	400 -> reason missing
//	403 -> not authorized for the event's entity
//	404 -> no such event (or another tenant's)
//	409 -> the event is not quarantined (already published, or the relay is still retrying it)
//	422 -> the event names no legal entity, so it cannot be authorized
func (h *OutboxRedriveHandler) Requeue(w http.ResponseWriter, r *http.Request) {
	var req requeueRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		redriveError(w, r, http.StatusBadRequest, "invalid request body")
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		redriveError(w, r, http.StatusBadRequest, "reason is required")
		return
	}
	principal, ok := redrivePrincipal(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "outbox_event_id")
	entity, err := h.store.OutboxEventEntity(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if !h.allowed(w, r, principal, entity, actionOutboxEventRequeue) {
		return
	}
	x, err := h.store.RequeueOutboxEvent(r.Context(), id, req.Reason, req.EvidenceRef, principal, r.Header.Get("X-Correlation-ID"), h.policy())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, x)
}

type redriveRequestBody struct {
	LegalEntityID    string   `json:"legal_entity_id"`
	EventType        string   `json:"event_type"`
	EventIDs         []string `json:"event_ids"`
	OlderThanSeconds int64    `json:"older_than_seconds"`
	Reason           string   `json:"reason"`
	EvidenceRef      string   `json:"evidence_ref"`
	// DryRun previews the selection (read only, nothing recorded, reason not required).
	DryRun bool `json:"dry_run"`
}

// RequestRedrive requests a scoped redrive: OUTBOX_REDRIVE_REQUEST on the named legal entity. With "dry_run": true it
// is a read-only preview of the rows that would be frozen and the mode that would apply (200, a RedrivePreview).
//
//	429 -> this actor has reached the redrive request rate limit
//	200 -> at most the direct limit: executed now by this one actor
//	202 -> more than the direct limit: recorded, waiting (until expires_at) for a different actor's approval
//	400 -> legal_entity_id or reason missing, or a malformed scope
//	403 -> not authorized
//	409 -> nothing in the scope is quarantined and unpublished
//	422 -> the scope names more events than one redrive may hold
func (h *OutboxRedriveHandler) RequestRedrive(w http.ResponseWriter, r *http.Request) {
	var b redriveRequestBody
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
		redriveError(w, r, http.StatusBadRequest, "invalid request body")
		return
	}
	if strings.TrimSpace(b.LegalEntityID) == "" || (!b.DryRun && strings.TrimSpace(b.Reason) == "") {
		redriveError(w, r, http.StatusBadRequest, "legal_entity_id and reason are required")
		return
	}
	principal, ok := redrivePrincipal(w, r)
	if !ok || !h.allowed(w, r, principal, b.LegalEntityID, actionOutboxRedriveRequest) {
		return
	}
	if b.DryRun {
		pv, err := h.store.PreviewRedrive(r.Context(), store.RedriveRequest{
			Scope:  store.RedriveScope{LegalEntityID: b.LegalEntityID, EventType: b.EventType, EventIDs: b.EventIDs, OlderThanSeconds: b.OlderThanSeconds},
			Reason: b.Reason, EvidenceRef: b.EvidenceRef, Actor: principal, CorrelationID: r.Header.Get("X-Correlation-ID"),
		}, h.policy())
		if err != nil {
			h.fail(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, pv)
		return
	}
	rd, err := h.store.RequestRedrive(r.Context(), store.RedriveRequest{
		Scope: store.RedriveScope{LegalEntityID: b.LegalEntityID, EventType: b.EventType, EventIDs: b.EventIDs, OlderThanSeconds: b.OlderThanSeconds},
		Reason: b.Reason, EvidenceRef: b.EvidenceRef, Actor: principal, CorrelationID: r.Header.Get("X-Correlation-ID"),
	}, h.policy())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if rd.Status == store.RedriveStatusPending {
		writeJSON(w, r, http.StatusAccepted, rd)
		return
	}
	writeJSON(w, r, http.StatusOK, rd)
}

// ListRedrives lists the redrives of one legal entity: OUTBOX_REDRIVE_READ on it.
func (h *OutboxRedriveHandler) ListRedrives(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	entity := q.Get("legal_entity_id")
	if entity == "" {
		redriveError(w, r, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	principal, ok := redrivePrincipal(w, r)
	if !ok || !h.allowed(w, r, principal, entity, actionOutboxRedriveRead) {
		return
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	list, err := h.store.ListRedrives(r.Context(), entity, q.Get("status"), limit, offset)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]interface{}{"redrives": list, "count": len(list)})
}

// GetRedrive returns one redrive: OUTBOX_REDRIVE_READ on its legal entity.
func (h *OutboxRedriveHandler) GetRedrive(w http.ResponseWriter, r *http.Request) {
	principal, ok := redrivePrincipal(w, r)
	if !ok {
		return
	}
	rd, err := h.store.GetRedrive(r.Context(), chi.URLParam(r, "redrive_id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if !h.allowed(w, r, principal, rd.LegalEntityID, actionOutboxRedriveRead) {
		return
	}
	writeJSON(w, r, http.StatusOK, rd)
}

type redriveDecisionBody struct {
	Note string `json:"note"`
}

// ApproveRedrive approves, and so executes, a BULK redrive: OUTBOX_REDRIVE_APPROVE on its legal entity. The approver
// must differ from the requester (403) and the request must not have expired (410).
func (h *OutboxRedriveHandler) ApproveRedrive(w http.ResponseWriter, r *http.Request) { h.decide(w, r, true) }

// RejectRedrive rejects a BULK redrive; a note is required.
func (h *OutboxRedriveHandler) RejectRedrive(w http.ResponseWriter, r *http.Request) { h.decide(w, r, false) }

func (h *OutboxRedriveHandler) decide(w http.ResponseWriter, r *http.Request, approve bool) {
	var b redriveDecisionBody
	if r.Body != nil && r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			redriveError(w, r, http.StatusBadRequest, "invalid request body")
			return
		}
	}
	if !approve && strings.TrimSpace(b.Note) == "" {
		redriveError(w, r, http.StatusBadRequest, "note is required to reject")
		return
	}
	principal, ok := redrivePrincipal(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "redrive_id")
	rd, err := h.store.GetRedrive(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if !h.allowed(w, r, principal, rd.LegalEntityID, actionOutboxRedriveApprove) {
		return
	}
	out, err := h.store.DecideRedrive(r.Context(), id, approve, principal, b.Note, r.Header.Get("X-Correlation-ID"), h.policy())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, out)
}

func (h *OutboxRedriveHandler) fail(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrRedriveConsumerInboxNotConfirmed):
		writeJSON(w, r, http.StatusConflict, map[string]any{"error": "consumer_inbox_not_confirmed", "detail": err.Error()})
	case errors.Is(err, store.ErrOutboxEventNotFound), errors.Is(err, store.ErrRedriveNotFound):
		redriveError(w, r, http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrOutboxEventNotParked), errors.Is(err, store.ErrRedriveNothingEligible),
		errors.Is(err, store.ErrRedriveAlreadyDecided), errors.Is(err, store.ErrRedriveNotBulk):
		redriveError(w, r, http.StatusConflict, err.Error())
	case errors.Is(err, store.ErrRedriveSameActor):
		redriveError(w, r, http.StatusForbidden, err.Error())
	case errors.Is(err, store.ErrRedriveExpired):
		redriveError(w, r, http.StatusGone, err.Error())
	case errors.Is(err, store.ErrRedriveRateLimited):
		redriveError(w, r, http.StatusTooManyRequests, err.Error())
	case errors.Is(err, domain.ErrTenantMissing):
		writeJSON(w, r, http.StatusUnauthorized, map[string]any{"error": "tenant_missing"})
	case errors.Is(err, store.ErrOutboxEventNoEntity), errors.Is(err, store.ErrRedriveTooLarge):
		redriveError(w, r, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, store.ErrRedriveInvalid):
		redriveError(w, r, http.StatusBadRequest, err.Error())
	default:
		h.logger.Error("outbox redrive failed", zap.Error(err))
		redriveError(w, r, http.StatusInternalServerError, "outbox redrive request failed")
	}
}
