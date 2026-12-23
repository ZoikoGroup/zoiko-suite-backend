package handler

import (
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"
)

// httpErr runs an error through the permit error mapper and returns what the client would see.
func httpErr(t *testing.T, err error) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	(&PermitHandler{Handler: &Handler{logger: zap.NewNop()}}).writePermitErr(w, "x", err)
	return w
}
