package apicontract

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

type wrapping struct{ http.ResponseWriter }

func (w wrapping) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type selfWrapping struct{ http.ResponseWriter }

func (w selfWrapping) Unwrap() http.ResponseWriter { return w }

func TestCaptureRequestReachesTheHandlerThroughWrappers(t *testing.T) {
	var seen, wrapped *http.Request
	h := CaptureRequest(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = RequestOf(w)
		wrapped = RequestOf(wrapping{wrapping{w}})
		if http.NewResponseController(w).Flush() != nil {
			t.Error("the capturing writer hides the real writer's Flush")
		}
	}))
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if seen != req || wrapped != req {
		t.Fatalf("seen %v, wrapped %v", seen, wrapped)
	}
	if RequestOf(httptest.NewRecorder()) != nil || RequestOf(nil) != nil || RequestOf(selfWrapping{httptest.NewRecorder()}) != nil {
		t.Fatal("a writer CaptureRequest never saw has no request")
	}
}
