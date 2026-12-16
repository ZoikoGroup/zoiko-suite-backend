package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/store"
)

type fakeOutbox struct {
	entity     string
	entityErr  error
	requeueErr error
	listed     []store.ParkedOutboxEvent
	listEntity string
	requeued   [3]string // reason, evidence, actor
}

func (f *fakeOutbox) ListParkedOutboxEvents(_ context.Context, entity string, _, _ int) ([]store.ParkedOutboxEvent, error) {
	f.listEntity = entity
	return f.listed, nil
}
func (f *fakeOutbox) OutboxEventEntity(_ context.Context, _ string) (string, error) {
	return f.entity, f.entityErr
}
func (f *fakeOutbox) RequeueOutboxEvent(_ context.Context, id, reason, evidence, actor string) (*store.OutboxRequeue, error) {
	f.requeued = [3]string{reason, evidence, actor}
	if f.requeueErr != nil {
		return nil, f.requeueErr
	}
	return &store.OutboxRequeue{OutboxEventID: id, Reason: reason, RequestedBy: actor}, nil
}

func outboxRouter(fo *fakeOutbox, az *recordingAuthz) http.Handler {
	base := New(newStubStore(), az, &stubEvidenceReq{}, nil, zap.NewNop())
	r := chi.NewRouter()
	RegisterOutboxAdminRoutes(r, NewOutboxAdminHandler(base, fo))
	return r
}

const outboxID = "7b0f1c1e-0000-4000-8000-000000000001"

func TestOutboxAdmin_ListNeedsAnEntityAndTheReadAction(t *testing.T) {
	fo := &fakeOutbox{listed: []store.ParkedOutboxEvent{{OutboxEventID: outboxID, EventType: "x.y"}}}
	az := &recordingAuthz{}
	h := outboxRouter(fo, az)
	if rr := do(h, "GET", "/v1/admin/outbox/parked", nil); rr.Code != http.StatusBadRequest {
		t.Fatalf("no entity: %d", rr.Code)
	}
	if rr := do(h, "GET", "/v1/admin/outbox/parked?legal_entity_id=le-1", nil); rr.Code != http.StatusOK || fo.listEntity != "le-1" ||
		len(az.asked) != 1 || az.asked[0] != "OUTBOX_PARKED_READ" {
		t.Fatalf("list: %d entity=%q actions=%v", rr.Code, fo.listEntity, az.asked)
	}
	h2 := outboxRouter(&fakeOutbox{}, &recordingAuthz{deny: map[string]bool{"OUTBOX_PARKED_READ": true}})
	if rr := do(h2, "GET", "/v1/admin/outbox/parked?legal_entity_id=le-1", nil); rr.Code != http.StatusForbidden {
		t.Fatalf("denied: %d", rr.Code)
	}
}

func TestOutboxAdmin_RequeueAuthorizesOnTheEventsEntityAndMapsRefusals(t *testing.T) {
	fo := &fakeOutbox{entity: "le-7"}
	az := &recordingAuthz{}
	h := outboxRouter(fo, az)
	path := "/v1/admin/outbox/" + outboxID + "/requeue"

	if rr := do(h, "POST", path, map[string]string{"reason": "  "}); rr.Code != http.StatusBadRequest {
		t.Fatalf("blank reason: %d", rr.Code)
	}
	if len(az.asked) != 0 {
		t.Fatalf("authorization was asked before the request was valid: %v", az.asked)
	}
	if rr := do(h, "POST", path, map[string]string{"reason": "broker fixed", "evidence_ref": "INC-1"}); rr.Code != http.StatusOK ||
		az.asked[0] != "OUTBOX_EVENT_REQUEUE" || fo.requeued != [3]string{"broker fixed", "INC-1", "principal-test-01"} {
		t.Fatalf("requeue: %d actions=%v got=%v", rr.Code, az.asked, fo.requeued)
	}

	cases := []struct {
		name      string
		entityErr error
		reqErr    error
		deny      bool
		want      int
	}{
		{"unknown", store.ErrOutboxEventNotFound, nil, false, http.StatusNotFound},
		{"no entity", store.ErrOutboxEventNoEntity, nil, false, http.StatusUnprocessableEntity},
		{"not parked", nil, store.ErrOutboxEventNotParked, false, http.StatusConflict},
		{"denied", nil, nil, true, http.StatusForbidden},
	}
	for _, c := range cases {
		f := &fakeOutbox{entity: "le-7", entityErr: c.entityErr, requeueErr: c.reqErr}
		a := &recordingAuthz{deny: map[string]bool{"OUTBOX_EVENT_REQUEUE": c.deny}}
		if rr := do(outboxRouter(f, a), "POST", path, map[string]string{"reason": "r"}); rr.Code != c.want {
			t.Fatalf("%s: got %d want %d %s", c.name, rr.Code, c.want, rr.Body)
		}
		if c.deny && f.requeued != [3]string{} {
			t.Fatalf("a denied caller reached the store")
		}
	}
}
