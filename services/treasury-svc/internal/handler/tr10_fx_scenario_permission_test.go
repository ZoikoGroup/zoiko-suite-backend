package handler_test

// Tracker TR-10 (treasury A33): running an FX scenario needs BNK-10's own
// permission, fx.scenario.run (TREASURY_FX_SCENARIO_RUN), not the positions
// view.

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// grantsAuthz allows only the actions it grants.
type grantsAuthz struct {
	grants map[string]bool
	asked  []string
}

func (a *grantsAuthz) CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error {
	a.asked = append(a.asked, actionType)
	if a.grants[actionType] {
		return nil
	}
	return domain.ErrAuthorizationDenied
}

func runScenario(t *testing.T, a *grantsAuthz) int {
	t.Helper()
	s := newMockStore()
	h := newTestHandler(s, a, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	body := []byte(`{"legal_entity_id":"ent-123","exposure_currency":"EUR","functional_currency":"USD","hypothetical_rate":1.20}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/treasury/fx/scenario", bytes.NewReader(body))
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	return rr.Code
}

func TestTR10_TheScenarioNeedsItsOwnPermission(t *testing.T) {
	viewOnly := &grantsAuthz{grants: map[string]bool{"TREASURY_POSITIONS_VIEW": true}}
	if code := runScenario(t, viewOnly); code != http.StatusForbidden {
		t.Fatalf("positions view only: %d, want 403", code)
	}
	if len(viewOnly.asked) != 1 || viewOnly.asked[0] != "TREASURY_FX_SCENARIO_RUN" {
		t.Fatalf("asked for %v", viewOnly.asked)
	}
	// With the permission it passes authorization (the scenario then needs a
	// recorded rate, which this store does not have: 412, not 403).
	runner := &grantsAuthz{grants: map[string]bool{"TREASURY_FX_SCENARIO_RUN": true}}
	if code := runScenario(t, runner); code == http.StatusForbidden {
		t.Fatalf("with fx.scenario.run: %d", code)
	}
}
