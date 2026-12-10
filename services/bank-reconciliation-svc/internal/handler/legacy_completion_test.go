package handler_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/close"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/handler"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
)

// BR-17i, CTO directive D6.2: the legacy completion route's mode and deprecation metadata.

const legacyPath = "/v1/bank-accounts/b1/statements/2026-07-01/complete?legal_entity_id=e1"

func legacyRouter(s *stubStore, mode string, deprecatedAt time.Time) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(s, &stubAuthZ{}, &stubLedger{}, nil, close.Client(&stubClose{}), zap.NewNop()).
		WithBookSource(&stubBook{}).WithAccountRegistry(&stubRegistry{}).WithLegacyCompletion(mode, deprecatedAt)
	handler.RegisterRoutes(r, h)
	return r
}

func TestLegacyComplete_BlockModeRefusesAndPointsAtTheRunWorkflow(t *testing.T) {
	s := newStubStore()
	rec := doRequest(legacyRouter(s, "block", time.Time{}), http.MethodPost, legacyPath, nil, "principal-1")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "legacy_completion_disabled") {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Header().Get("Link"), `</v1/reconciliation-runs>; rel="successor-version"`) {
		t.Errorf("Link = %q, want the successor-version relation", rec.Header().Get("Link"))
	}
	if len(s.certificates) != 0 {
		t.Error("a blocked completion must write nothing")
	}
}

func TestLegacyComplete_BlockModeStillNeedsAuthorizationFirst(t *testing.T) {
	r := legacyRouter(newStubStore(), "block", time.Time{})
	if rec := doRequest(r, http.MethodPost, legacyPath, nil, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no principal: got %d", rec.Code)
	}
}

func TestLegacyComplete_AllowAndGuardedKeepWorking(t *testing.T) {
	for _, mode := range []string{"allow", "guarded", ""} {
		rec := doRequest(legacyRouter(newStubStore(), mode, time.Time{}), http.MethodPost, legacyPath, nil, "principal-1")
		if rec.Code != http.StatusOK {
			t.Errorf("mode %q: got %d %s", mode, rec.Code, rec.Body.String())
		}
	}
}

func TestLegacyComplete_DeprecationHeaderOnlyWhenADateIsConfigured(t *testing.T) {
	at := time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)
	rec := doRequest(legacyRouter(newStubStore(), "allow", at), http.MethodPost, legacyPath, nil, "principal-1")
	if got := rec.Header().Get("Deprecation"); got != "@1799971200" {
		t.Errorf("Deprecation = %q, want the RFC 9745 date @1799971200", got)
	}
	if rec.Header().Get("Sunset") != "" {
		t.Error("no Sunset until a date is agreed")
	}

	// Errors carry it too, so a failing caller still learns the route is going away.
	s := newStubStore()
	s.countUnmatched = 1
	rec = doRequest(legacyRouter(s, "allow", at), http.MethodPost, legacyPath, nil, "principal-1")
	if rec.Code != http.StatusUnprocessableEntity || rec.Header().Get("Deprecation") == "" {
		t.Errorf("error response: got %d, Deprecation %q", rec.Code, rec.Header().Get("Deprecation"))
	}

	rec = doRequest(legacyRouter(newStubStore(), "allow", time.Time{}), http.MethodPost, legacyPath, nil, "principal-1")
	if rec.Header().Get("Deprecation") != "" || rec.Header().Get("Sunset") != "" {
		t.Error("an unset date sends no deprecation metadata")
	}
}

func TestLegacyComplete_RunInUseIsAConflict(t *testing.T) {
	s := newStubStore()
	s.certifyErr = domain.ErrLegacyCompletionRunInUse
	rec := doRequest(legacyRouter(s, "guarded", time.Time{}), http.MethodPost, legacyPath, nil, "principal-1")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "run_workflow_in_use") {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
}
