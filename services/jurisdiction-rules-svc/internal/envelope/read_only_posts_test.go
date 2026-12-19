package envelope

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func envelopeHeaders(r *http.Request) {
	r.Header.Set(HeaderTenantID, "11111111-2222-4333-8444-555555555555")
	r.Header.Set(HeaderActorSubjectID, "caller")
	r.Header.Set(HeaderRequestID, "req-1")
	r.Header.Set(HeaderCorrelationID, "corr-1")
	r.Header.Set(HeaderSourceChannel, "api")
}

func TestReadOnlyPostNeedsNoIdempotencyKeyButOtherWritesStillDo(t *testing.T) {
	h := MiddlewareWithMode(WithReadOnlyPosts(ServicePolicy()), ModeStrict, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	for path, want := range map[string]int{
		"/v1/obligation-rules:resolve":          http.StatusOK,
		"/v1/obligation-calculations:calculate": http.StatusBadRequest,
		"/v1/admin/obligation-rules":            http.StatusBadRequest,
	} {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, nil)
		envelopeHeaders(req)
		h.ServeHTTP(rr, req)
		if rr.Code != want {
			t.Errorf("POST %s without Idempotency-Key: %d, want %d", path, rr.Code, want)
		}
	}
}
