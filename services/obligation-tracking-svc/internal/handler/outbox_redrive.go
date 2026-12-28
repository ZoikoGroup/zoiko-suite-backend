package handler

import (
	"context"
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

	"zoiko.io/obligation-tracking-svc/internal/authz"
	"zoiko.io/obligation-tracking-svc/internal/store"
)

// Governed redrive of quarantined outbox events (Round 2 directive Q16). The durable relay quarantines a row only when
// it can never be delivered as it is (or when the old ten-attempt cap had stranded it); an operator who has fixed the
// cause puts it back here. A redrive never re-runs a business command and never changes an event id or payload: the
// relay publishes the original row. Authorization is per legal entity and separate for each duty:
//
//	OUTBOX_PARKED_READ      list quarantined events                    (reused, access-control 000080)
//	OUTBOX_EVENT_REQUEUE    redrive ONE quarantined event              (reused, access-control 000080)
//	OUTBOX_REDRIVE_REQUEST  request a scoped redrive                   (new, access-control 000092)
//	OUTBOX_REDRIVE_APPROVE  approve or reject a bulk redrive           (new, access-control 000092)
//	OUTBOX_REDRIVE_READ     read redrive requests and their outcome    (new, access-control 000092)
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

// codeConsumerInboxNotConfirmed is the 409 error code of a refused bulk redrive (Q25).
const codeConsumerInboxNotConfirmed = "consumer_inbox_not_confirmed"

// RedriveConfig is the redrive policy. Defaults and ceilings (ZS-LEG-DEC-083 G4): direct limit 25, approval window 24h,
// at most 500 rows per redrive; configuration may only tighten them. RateLimit requests per actor per RateWindow.
type RedriveConfig struct {
	DirectLimit int
	ApprovalTTL time.Duration
	MaxRows     int
	RateLimit   int
	RateWindow  time.Duration
	// ConsumerInboxConfirmed is REDRIVE_CONSUMER_INBOX_CONFIRMED (Q25, strict true/false, default false). It is an
	// UNVERIFIED operator attestation that every consumer has an idempotency inbox, NOT a check: no consumer inbox can be
	// inspected from this service. While false, a BULK redrive is refused (409 consumer_inbox_not_confirmed). A direct
	// (single or up to DirectLimit rows) redrive and a dry run are never affected.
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

type redriveAuthorizer interface {
	CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error
}

// OutboxRedriveHandler serves the quarantine list and the governed redrive.
type OutboxRedriveHandler struct {
	authz  redriveAuthorizer
	store  store.OutboxRedriveStore
	logger *zap.Logger
	cfg    RedriveConfig
}

func NewOutboxRedriveHandler(a redriveAuthorizer, s store.OutboxRedriveStore, logger *zap.Logger, cfg RedriveConfig) *OutboxRedriveHandler {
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
		RateLimit: h.cfg.RateLimit, RateWindow: h.cfg.RateWindow, ConsumerInboxAttested: h.cfg.ConsumerInboxConfirmed}
}

func redrivePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	p := strings.TrimSpace(r.Header.Get("X-Principal-Id"))
	if p == "" {
		writeError(w, http.StatusUnauthorized, "X-Principal-Id header is required")
		return "", false
	}
	return p, true
}

// allowed fails closed: anything but an explicit grant is a refusal.
func (h *OutboxRedriveHandler) allowed(w http.ResponseWriter, r *http.Request, principal, entity, action string) bool {
	if err := h.authz.CheckAllowed(r.Context(), principal, entity, action); err != nil {
		if errors.Is(err, authz.ErrAuthorizationDenied) {
			writeError(w, http.StatusForbidden, "not authorized to perform this action")
		} else {
			writeError(w, http.StatusServiceUnavailable, "authorization service unavailable")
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
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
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
		h.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"parked": list, "count": len(list)})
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
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		writeError(w, http.StatusBadRequest, "reason is required")
		return
	}
	principal, ok := redrivePrincipal(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "outbox_event_id")
	entity, err := h.store.OutboxEventEntity(r.Context(), id)
	if err != nil {
		h.fail(w, err)
		return
	}
	if !h.allowed(w, r, principal, entity, actionOutboxEventRequeue) {
		return
	}
	x, err := h.store.RequeueOutboxEvent(r.Context(), id, req.Reason, req.EvidenceRef, principal, r.Header.Get("X-Correlation-ID"), h.policy())
	if err != nil {
		h.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, x)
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
//	409 -> nothing in the scope is quarantined and unpublished, or (code consumer_inbox_not_confirmed) the scope is BULK
//	       and REDRIVE_CONSUMER_INBOX_CONFIRMED is not true (Q25)
//	422 -> the scope names more events than one redrive may hold
func (h *OutboxRedriveHandler) RequestRedrive(w http.ResponseWriter, r *http.Request) {
	var b redriveRequestBody
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if strings.TrimSpace(b.LegalEntityID) == "" || (!b.DryRun && strings.TrimSpace(b.Reason) == "") {
		writeError(w, http.StatusBadRequest, "legal_entity_id and reason are required")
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
			h.fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, pv)
		return
	}
	rd, err := h.store.RequestRedrive(r.Context(), store.RedriveRequest{
		Scope: store.RedriveScope{LegalEntityID: b.LegalEntityID, EventType: b.EventType, EventIDs: b.EventIDs, OlderThanSeconds: b.OlderThanSeconds},
		Reason: b.Reason, EvidenceRef: b.EvidenceRef, Actor: principal, CorrelationID: r.Header.Get("X-Correlation-ID"),
	}, h.policy())
	if err != nil {
		h.fail(w, err)
		return
	}
	if rd.Status == store.RedriveStatusPending {
		writeJSON(w, http.StatusAccepted, rd)
		return
	}
	writeJSON(w, http.StatusOK, rd)
}

// ListRedrives lists the redrives of one legal entity: OUTBOX_REDRIVE_READ on it.
func (h *OutboxRedriveHandler) ListRedrives(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	entity := q.Get("legal_entity_id")
	if entity == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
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
		h.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"redrives": list, "count": len(list)})
}

// GetRedrive returns one redrive: OUTBOX_REDRIVE_READ on its legal entity.
func (h *OutboxRedriveHandler) GetRedrive(w http.ResponseWriter, r *http.Request) {
	principal, ok := redrivePrincipal(w, r)
	if !ok {
		return
	}
	rd, err := h.store.GetRedrive(r.Context(), chi.URLParam(r, "redrive_id"))
	if err != nil {
		h.fail(w, err)
		return
	}
	if !h.allowed(w, r, principal, rd.LegalEntityID, actionOutboxRedriveRead) {
		return
	}
	writeJSON(w, http.StatusOK, rd)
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
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
	}
	if !approve && strings.TrimSpace(b.Note) == "" {
		writeError(w, http.StatusBadRequest, "note is required to reject")
		return
	}
	principal, ok := redrivePrincipal(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "redrive_id")
	rd, err := h.store.GetRedrive(r.Context(), id)
	if err != nil {
		h.fail(w, err)
		return
	}
	if !h.allowed(w, r, principal, rd.LegalEntityID, actionOutboxRedriveApprove) {
		return
	}
	note := b.Note
	if approve && rd.Mode == store.RedriveModeBulk {
		// Q25: the attestation is checked again at approval (it may have been withdrawn since the request) and recorded
		// in the decision note, which is part of the append-only decision row and the executed event.
		if !h.cfg.ConsumerInboxConfirmed {
			writeCoded(w, http.StatusConflict, codeConsumerInboxNotConfirmed, store.ErrRedriveConsumerInboxNotConfirmed.Error())
			return
		}
		note = strings.TrimSpace(note + " [consumer_inbox_attested=true: unverified operator attestation REDRIVE_CONSUMER_INBOX_CONFIRMED, not a check]")
	}
	out, err := h.store.DecideRedrive(r.Context(), id, approve, principal, note, r.Header.Get("X-Correlation-ID"))
	if err != nil {
		h.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *OutboxRedriveHandler) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrRedriveConsumerInboxNotConfirmed):
		writeCoded(w, http.StatusConflict, codeConsumerInboxNotConfirmed, err.Error())
	case errors.Is(err, store.ErrOutboxEventNotFound), errors.Is(err, store.ErrRedriveNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrOutboxEventNotParked), errors.Is(err, store.ErrRedriveNothingEligible),
		errors.Is(err, store.ErrRedriveAlreadyDecided), errors.Is(err, store.ErrRedriveNotBulk):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, store.ErrRedriveSameActor):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, store.ErrRedriveExpired):
		writeError(w, http.StatusGone, err.Error())
	case errors.Is(err, store.ErrRedriveRateLimited):
		writeError(w, http.StatusTooManyRequests, err.Error())
	case errors.Is(err, store.ErrOutboxEventNoEntity), errors.Is(err, store.ErrRedriveTooLarge):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, store.ErrRedriveInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		h.logger.Error("outbox redrive failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "outbox redrive request failed")
	}
}
