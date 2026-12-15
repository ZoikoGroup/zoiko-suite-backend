package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/document-vault-svc/internal/domain"
	"zoiko.io/document-vault-svc/internal/handler"
	svcmiddleware "zoiko.io/document-vault-svc/internal/middleware"
	"zoiko.io/document-vault-svc/internal/store"
)

type queueStub struct {
	rows []domain.DispositionQueueEntry
	got  domain.DispositionQueueFilter
}

func (s *queueStub) ListDispositionQueue(_ context.Context, f domain.DispositionQueueFilter) (*domain.DispositionQueuePage, error) {
	s.got = f
	return &domain.DispositionQueuePage{Data: s.rows}, nil
}

func (s *queueStub) SummariseDispositionQueue(_ context.Context, now time.Time) (*domain.DispositionQueueSummary, error) {
	return &domain.DispositionQueueSummary{AsOf: now, ByQueueState: map[string]int{}, ExecutionState: domain.ExecutionNotAvailable}, nil
}

func queueRouter(t *testing.T, az *entityActionAuthz, qs handler.DispositionQueueStore) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(newStubStore(), newCounting(t), &stubResidency{}, az, newStubScanner(), zap.NewNop())
	handler.RegisterDispositionQueueRoutes(r, h, qs)
	return r
}

var queueHdr = map[string]string{"X-Principal-Id": "reviewer-1", "X-Tenant-Id": "tenant-q"}

func TestDispositionQueue_ReadsValidationAndAuthz(t *testing.T) {
	qs := &queueStub{rows: []domain.DispositionQueueEntry{{RetentionStateID: "rs-1", QueueState: domain.QueueBlocked, ExecutionState: domain.ExecutionNotAvailable}}}
	r := queueRouter(t, &entityActionAuthz{}, qs)

	w := call(r, http.MethodGet, "/v1/dispositions?queue_state=blocked&limit=10", "", queueHdr)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, domain.QueueBlocked, qs.got.QueueState, "the filter is normalised and passed to the store")
	assert.Equal(t, 10, qs.got.Limit)
	var page domain.DispositionQueuePage
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
	require.Len(t, page.Data, 1)
	assert.Equal(t, domain.ExecutionNotAvailable, page.Data[0].ExecutionState)

	for _, q := range []string{"?queue_state=EXECUTING", "?queue_state=VERIFIED_COMPLETE", "?limit=0", "?limit=999", "?cursor=junk"} {
		assert.Equal(t, http.StatusBadRequest, call(r, http.MethodGet, "/v1/dispositions"+q, "", queueHdr).Code, q)
	}
	assert.Equal(t, http.StatusUnauthorized, call(r, http.MethodGet, "/v1/dispositions", "", map[string]string{"X-Tenant-Id": "tenant-q"}).Code, "no principal")
	assert.Equal(t, http.StatusUnauthorized, call(r, http.MethodGet, "/v1/dispositions", "", map[string]string{"X-Principal-Id": "p"}).Code, "no tenant")
	assert.Equal(t, http.StatusForbidden, call(queueRouter(t, &entityActionAuthz{denyAll: true}, qs), http.MethodGet, "/v1/dispositions", "", queueHdr).Code)
	assert.Equal(t, http.StatusOK, call(r, http.MethodGet, "/v1/dispositions/summary", "", queueHdr).Code)
	assert.Equal(t, http.StatusForbidden, call(queueRouter(t, &entityActionAuthz{denyAll: true}, qs), http.MethodGet, "/v1/dispositions/summary", "", queueHdr).Code)
	_ = store.EncodeQueueCursor
}

func TestComputeQueueState_NeverAuthorisesAndHoldsBlockOnceDue(t *testing.T) {
	cases := []struct {
		state   domain.RetentionState
		blocked bool
		want    string
	}{
		{domain.RetentionWaitingForTrigger, false, domain.QueueNotDue},
		{domain.RetentionActive, true, domain.QueueNotDue}, // not due yet: listed with the blocker, not BLOCKED
		{domain.RetentionDue, false, domain.QueueEligibleForReview},
		{domain.RetentionDue, true, domain.QueueBlocked},
		{domain.RetentionReviewRequired, false, domain.QueueReviewRequired},
		{domain.RetentionReviewRequired, true, domain.QueueBlocked},
		{domain.RetentionApprovedForDisposition, false, domain.QueueApproved},
		{domain.RetentionApprovedForDisposition, true, domain.QueueBlocked}, // a hold placed after approval blocks again
	}
	for _, c := range cases {
		assert.Equal(t, c.want, domain.ComputeQueueState(c.state, c.blocked), "%s blocked=%v", c.state, c.blocked)
	}
}
