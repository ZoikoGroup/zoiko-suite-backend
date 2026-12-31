package handler

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"zoiko.io/board-resolutions-svc/internal/domain"
)

func TestInvalidFieldTellsTheCallerWhichRuleRefused(t *testing.T) {
	h := &Handler{}
	w := httptest.NewRecorder()
	h.writeStoreErr(w, "record", fmt.Errorf("%w: binding_kind must be PRINCIPAL or REPRESENTATIVE", domain.ErrInvalidField))
	if w.Code != 400 || !strings.Contains(w.Body.String(), "binding_kind must be PRINCIPAL or REPRESENTATIVE") {
		t.Fatalf("got %d %s, want 400 naming the rule", w.Code, w.Body.String())
	}
}

func TestBareInvalidFieldStaysGeneric(t *testing.T) {
	h := &Handler{}
	w := httptest.NewRecorder()
	h.writeStoreErr(w, "record", domain.ErrInvalidField)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "a submitted field is not a valid value") {
		t.Fatalf("got %d %s", w.Code, w.Body.String())
	}
}

func TestSelfApprovalRefusalCarriesAStableCode(t *testing.T) {
	w := httptest.NewRecorder()
	writeSelfApprovalRefused(w)
	if w.Code != 403 || !strings.Contains(w.Body.String(), `"code":"self_approval_not_allowed"`) {
		t.Fatalf("got %d %s", w.Code, w.Body.String())
	}
}
