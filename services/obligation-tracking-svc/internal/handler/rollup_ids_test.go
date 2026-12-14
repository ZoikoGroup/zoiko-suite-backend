package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRollup_PassesSourceIDs(t *testing.T) {
	h := newTestHandler()
	st := h.store.(*stubStore)
	w := httptest.NewRecorder()
	h.ObligationRollup(w, buildRequest(http.MethodGet, "/v1/obligations/rollup?source_type=CONTRACT&source_ids=a,%20b,,c", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if got := strings.Join(st.lastRollupIDs, "|"); got != "a|b|c" {
		t.Fatalf("expected ids a|b|c, got %q", got)
	}
}

func TestRollup_TooManySourceIDsRefused(t *testing.T) {
	h := newTestHandler()
	ids := make([]string, 201)
	for i := range ids {
		ids[i] = "x"
	}
	w := httptest.NewRecorder()
	h.ObligationRollup(w, buildRequest(http.MethodGet, "/v1/obligations/rollup?source_ids="+strings.Join(ids, ","), nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 above the 200-id bound, got %d", w.Code)
	}
}
