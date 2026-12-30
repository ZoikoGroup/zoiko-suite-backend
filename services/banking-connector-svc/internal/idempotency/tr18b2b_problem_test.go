package idempotency

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/zap"
)

// TR-18b2b (B18): the middleware's own refusals are RFC 9457 problems, and a
// replay labels a stored answer as it was first sent.

func problemBody(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if ct := w.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("Content-Type = %q, want application/problem+json: %s", ct, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("not JSON: %v: %s", err, w.Body.String())
	}
	return body
}

func TestTR18b2b_RefusalsAreProblems(t *testing.T) {
	next := &countingHandler{status: http.StatusCreated}
	handler := Middleware(newMemoryStore(), zap.NewNop())(next)
	send(handler, http.MethodPost, "key-1", "p1", `{"name":"x"}`)

	req := httptest.NewRequest(http.MethodPost, "/v1/things", strings.NewReader(`{"name":"DIFFERENT"}`))
	req.Header.Set("X-Tenant-Id", "tenant-a")
	req.Header.Set("X-Principal-Id", "p1")
	req.Header.Set("Idempotency-Key", "key-1")
	req.Header.Set("X-Correlation-ID", "corr-9")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	body := problemBody(t, w)
	want := map[string]any{
		"status": float64(409), "code": "idempotency_mismatch", "error": "idempotency_mismatch",
		"detail": "this Idempotency-Key was already used for a different request", "correlation_id": "corr-9",
		"type": "https://api.zoikosuite.com/problems/idempotency-mismatch", "title": "Conflict", "retryable": false,
	}
	for k, v := range want {
		if body[k] != v {
			t.Errorf("%s = %v, want %v", k, body[k], v)
		}
	}
	if _, ok := body["message"]; ok {
		t.Errorf("the sentence moved to detail; message must be gone: %v", body)
	}
}

type failingStore struct{ memoryStore }

func (*failingStore) Claim(context.Context, string, string, string, string) (*Record, error) {
	return nil, errors.New("db down")
}

func TestTR18b2b_StoreOutageIsARetryableProblem(t *testing.T) {
	next := &countingHandler{status: http.StatusCreated}
	w := send(Middleware(&failingStore{}, zap.NewNop())(next), http.MethodPost, "key-1", "p1", `{}`)
	body := problemBody(t, w)
	if w.Code != http.StatusServiceUnavailable || body["code"] != "store_unavailable" || body["retryable"] != true || next.runs != 0 {
		t.Fatalf("%d %v runs=%d", w.Code, body, next.runs)
	}
}

func TestTR18b2b_InFlightIsAProblem(t *testing.T) {
	store := newMemoryStore()
	_, _ = store.Claim(context.Background(), "tenant-a", "POST /v1/things", "key-1", fingerprintOf("p1", []byte(`{}`)))
	w := send(Middleware(store, zap.NewNop())(&countingHandler{status: http.StatusCreated}), http.MethodPost, "key-1", "p1", `{}`)
	if body := problemBody(t, w); w.Code != http.StatusConflict || body["code"] != "idempotency_in_flight" {
		t.Fatalf("%d %v", w.Code, body)
	}
}

// problemHandler refuses the way the handlers now do.
type problemHandler struct{ runs int }

func (p *problemHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.runs++
	writeError(w, r, http.StatusUnprocessableEntity, "bank_account_entity_mismatch", "not this entity's account")
}

// A stored refusal (422 is not transient, so it is stored) replays as the
// problem document it was, with the same body.
func TestTR18b2b_AStoredProblemReplaysAsAProblem(t *testing.T) {
	next := &problemHandler{}
	handler := Middleware(newMemoryStore(), zap.NewNop())(next)
	first := send(handler, http.MethodPost, "key-1", "p1", `{}`)
	second := send(handler, http.MethodPost, "key-1", "p1", `{}`)
	if next.runs != 1 || second.Code != http.StatusUnprocessableEntity || second.Body.String() != first.Body.String() ||
		second.Header().Get("X-Idempotent-Replay") != "true" {
		t.Fatalf("runs=%d %d %q vs %q", next.runs, second.Code, second.Body.String(), first.Body.String())
	}
	problemBody(t, first)
	problemBody(t, second)
}

func TestTR18b2b_StoredContentType(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"problem", 404, `{"type":"https://api.zoikosuite.com/problems/connection-not-found","status":404}`, "application/problem+json"},
		{"refusal stored before B18", 404, `{"error":"bank connection not found"}`, "application/json"},
		{"success", 201, `{"type":"x","status":201}`, "application/json"},
		{"status disagrees with the record", 404, `{"type":"x","status":422}`, "application/json"},
		{"no type", 404, `{"status":404}`, "application/json"},
		{"not JSON", 404, `oops`, "application/json"},
		{"empty", 422, ``, "application/json"},
	} {
		if got := storedContentType(&Record{ResponseStatus: c.status, ResponseBody: []byte(c.body)}); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
