package handler

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"zoiko.io/document-vault-svc/internal/domain"
	"zoiko.io/document-vault-svc/internal/store"
)

// DispositionQueueStore is the read model behind GET /v1/dispositions, kept as its own
// narrow interface like VersionStore so it adds nothing to RetentionStore.
type DispositionQueueStore interface {
	ListDispositionQueue(ctx context.Context, f domain.DispositionQueueFilter) (*domain.DispositionQueuePage, error)
	SummariseDispositionQueue(ctx context.Context, now time.Time) (*domain.DispositionQueueSummary, error)
}

type dispositionQueueHandler struct {
	*Handler
	store DispositionQueueStore
}

// RegisterDispositionQueueRoutes mounts the queue reads next to POST /v1/dispositions.
// The queue is read-only: it reports what exists and cannot approve or execute anything.
func RegisterDispositionQueueRoutes(r chi.Router, h *Handler, qs DispositionQueueStore) {
	dq := &dispositionQueueHandler{Handler: h, store: qs}
	r.Get("/v1/dispositions", dq.List)
	r.Get("/v1/dispositions/summary", dq.Summary)
}

func (h *dispositionQueueHandler) begin(w http.ResponseWriter, r *http.Request) bool {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return false
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return false
	}
	return h.authorize(w, r, principalID, "", actionRetentionRead)
}

// List handles GET /v1/dispositions. Filters are validated so a typo is a 400 and not an
// empty queue that reads as "nothing to review".
func (h *dispositionQueueHandler) List(w http.ResponseWriter, r *http.Request) {
	if !h.begin(w, r) {
		return
	}
	q := r.URL.Query()
	f := domain.DispositionQueueFilter{QueueState: strings.ToUpper(strings.TrimSpace(q.Get("queue_state")))}
	switch f.QueueState {
	case "", domain.QueueNotDue, domain.QueueEligibleForReview, domain.QueueReviewRequired, domain.QueueBlocked, domain.QueueApproved:
	default:
		writeError(w, http.StatusBadRequest, "validation_failed", "queue_state must be NOT_DUE, ELIGIBLE_FOR_REVIEW, REVIEW_REQUIRED, BLOCKED or APPROVED")
		return
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			writeError(w, http.StatusBadRequest, "validation_failed", "limit must be between 1 and 200")
			return
		}
		f.Limit = n
	}
	if c := q.Get("cursor"); c != "" {
		ts, id, err := store.DecodeQueueCursor(c)
		if err != nil {
			writeError(w, http.StatusBadRequest, "validation_failed", "invalid cursor")
			return
		}
		f.AfterCreatedAt, f.AfterStateID = &ts, id
	}
	page, err := h.store.ListDispositionQueue(r.Context(), f)
	if err != nil {
		h.handleStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// Summary handles GET /v1/dispositions/summary.
func (h *dispositionQueueHandler) Summary(w http.ResponseWriter, r *http.Request) {
	if !h.begin(w, r) {
		return
	}
	sum, err := h.store.SummariseDispositionQueue(r.Context(), time.Now().UTC())
	if err != nil {
		h.handleStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}
