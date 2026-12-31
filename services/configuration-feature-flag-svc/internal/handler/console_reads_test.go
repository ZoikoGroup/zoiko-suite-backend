package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/configuration-feature-flag-svc/internal/authz"
	"zoiko.io/configuration-feature-flag-svc/internal/domain"
	"zoiko.io/configuration-feature-flag-svc/internal/handler"
	svcmiddleware "zoiko.io/configuration-feature-flag-svc/internal/middleware"
	"zoiko.io/configuration-feature-flag-svc/internal/store"
)

// grantsAuthz grants exactly the listed actions; anything else is DENIED, and
// unavailable=true answers every check as an outage.
type grantsAuthz struct {
	grants      map[string]bool
	unavailable bool
}

func (g grantsAuthz) CheckAllowed(_ context.Context, _, _, action string) error {
	if g.unavailable {
		return authz.ErrUnavailable
	}
	if g.grants[action] {
		return nil
	}
	return authz.ErrDenied
}

type consoleStub struct{ got store.ConsoleFilter }

func (c *consoleStub) ListDefinitions(_ context.Context, f store.ConsoleFilter) ([]*store.DefinitionListItem, error) {
	c.got = f
	return []*store.DefinitionListItem{}, nil
}
func (c *consoleStub) ListChanges(_ context.Context, f store.ConsoleFilter) ([]*domain.ConfigChange, error) {
	c.got = f
	return []*domain.ConfigChange{}, nil
}
func (c *consoleStub) ListEmergencyChanges(_ context.Context, f store.ConsoleFilter) ([]*domain.EmergencyChange, error) {
	c.got = f
	return []*domain.EmergencyChange{}, nil
}
func (c *consoleStub) ListKillSwitches(_ context.Context, f store.ConsoleFilter) ([]*domain.KillSwitch, error) {
	c.got = f
	return []*domain.KillSwitch{}, nil
}
func (c *consoleStub) ListReleasePlans(_ context.Context, f store.ConsoleFilter) ([]*domain.ReleasePlan, error) {
	c.got = f
	return []*domain.ReleasePlan{}, nil
}
func (c *consoleStub) ListFlagRetirements(_ context.Context, f store.ConsoleFilter) ([]*domain.FlagRetirement, error) {
	c.got = f
	return []*domain.FlagRetirement{}, nil
}
func (c *consoleStub) ListLayerOverrides(_ context.Context, f store.ConsoleFilter) ([]*store.LayerOverride, error) {
	c.got = f
	return []*store.LayerOverride{}, nil
}
func (c *consoleStub) ListAttestations(_ context.Context, f store.ConsoleFilter) ([]*domain.RuntimeAttestation, error) {
	c.got = f
	return []*domain.RuntimeAttestation{}, nil
}
func (c *consoleStub) ListDrift(_ context.Context, f store.ConsoleFilter) ([]*domain.DriftEvent, error) {
	c.got = f
	return []*domain.DriftEvent{}, nil
}
func (c *consoleStub) Summary(_ context.Context, _ string) (*store.ConsoleSummary, error) {
	return &store.ConsoleSummary{ChangesByStatus: map[string]int{"PROPOSED": 2}}, nil
}

func consoleRouter(a authz.Client, c handler.ConsoleReader) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(&stubStore{}, a, testAuthzScopeID, testMetrics(), zap.NewNop())
	if c != nil {
		h.WithConsoleReads(c)
	}
	handler.RegisterRoutes(r, h)
	return r
}

func getConsole(r chi.Router, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, authed(httptest.NewRequest(http.MethodGet, path, nil)))
	return w
}

func TestConsole_GovernedListVisibilityFollowsGrants(t *testing.T) {
	cases := []struct {
		name           string
		grants         map[string]bool
		status         int
		tenant, global bool
	}{
		{"both grants", map[string]bool{"CONFIGURATION_WRITE": true, "CONFIGURATION_GLOBAL_WRITE": true}, 200, true, true},
		{"tenant writer only", map[string]bool{"CONFIGURATION_WRITE": true}, 200, true, false},
		{"global writer only", map[string]bool{"CONFIGURATION_GLOBAL_WRITE": true}, 200, false, true},
		{"no grant", map[string]bool{}, 403, false, false},
	}
	for _, c := range cases {
		for _, path := range []string{"/v1/config/changes", "/v1/emergency-changes", "/v1/runtime/attestations", "/v1/runtime/drift"} {
			stub := &consoleStub{}
			w := getConsole(consoleRouter(grantsAuthz{grants: c.grants}, stub), path)
			if w.Code != c.status {
				t.Fatalf("%s %s: want %d, got %d %s", c.name, path, c.status, w.Code, w.Body.String())
			}
			if c.status == 200 && (stub.got.IncludeTenant != c.tenant || stub.got.IncludeGlobal != c.global) {
				t.Errorf("%s %s: halves tenant=%v global=%v, want %v %v", c.name, path,
					stub.got.IncludeTenant, stub.got.IncludeGlobal, c.tenant, c.global)
			}
			if c.status == 200 && stub.got.CallerTenantID != testTenant {
				t.Errorf("%s: caller tenant %q", path, stub.got.CallerTenantID)
			}
		}
	}
}

func TestConsole_GovernedListFailsClosedWhenAuthzIsDown(t *testing.T) {
	w := getConsole(consoleRouter(grantsAuthz{unavailable: true}, &consoleStub{}), "/v1/config/changes")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("want 503, got %d", w.Code)
	}
}

func TestConsole_OpenListsNeedNoGrantAndSeeBothHalves(t *testing.T) {
	for _, path := range []string{"/v1/config/definitions", "/v1/kill-switches?active=true", "/v1/release-plans?key=a.b",
		"/v1/flag-retirements", "/v1/config/overrides?key=a.b&environment=staging"} {
		stub := &consoleStub{}
		w := getConsole(consoleRouter(grantsAuthz{}, stub), path)
		if w.Code != 200 || !stub.got.IncludeTenant || !stub.got.IncludeGlobal {
			t.Fatalf("%s: got %d halves %v/%v", path, w.Code, stub.got.IncludeTenant, stub.got.IncludeGlobal)
		}
	}
}

func TestConsole_FiltersAndLimit(t *testing.T) {
	stub := &consoleStub{}
	r := consoleRouter(grantsAuthz{grants: map[string]bool{"CONFIGURATION_WRITE": true}}, stub)
	if w := getConsole(r, "/v1/config/changes?status=proposed&environment=staging&limit=7"); w.Code != 200 {
		t.Fatalf("got %d", w.Code)
	}
	if stub.got.Status != "proposed" || stub.got.Environment != "staging" || stub.got.Limit != 7 {
		t.Fatalf("filter not forwarded: %+v", stub.got)
	}
	for _, bad := range []string{"0", "501", "x"} {
		if w := getConsole(r, "/v1/config/changes?limit="+bad); w.Code != http.StatusBadRequest {
			t.Errorf("limit=%s: want 400, got %d", bad, w.Code)
		}
	}
	if w := getConsole(r, "/v1/kill-switches?active=true"); w.Code != 200 || !stub.got.ActiveOnly {
		t.Errorf("active=true not forwarded")
	}
}

func TestConsole_SummaryAndUnwired(t *testing.T) {
	w := getConsole(consoleRouter(grantsAuthz{}, &consoleStub{}), "/v1/config/summary")
	var s store.ConsoleSummary
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &s) != nil || s.ChangesByStatus["PROPOSED"] != 2 {
		t.Fatalf("summary: %d %s", w.Code, w.Body.String())
	}
	if w := getConsole(consoleRouter(grantsAuthz{}, nil), "/v1/config/definitions"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unwired: want 503, got %d", w.Code)
	}
}

// Static console paths must not swallow the existing single-record routes.
func TestConsole_RoutesDoNotShadowRecordReads(t *testing.T) {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(&stubStore{getDefinitionResult: &domain.ConfigDefinition{Key: "some.key", RecordVersion: 2}},
		grantsAuthz{}, testAuthzScopeID, testMetrics(), zap.NewNop()).WithConsoleReads(&consoleStub{})
	handler.RegisterRoutes(r, h)
	w := getConsole(r, "/v1/config/definitions/some.key")
	var d domain.ConfigDefinition
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &d) != nil || d.Key != "some.key" {
		t.Fatalf("definition read shadowed: %d %s", w.Code, w.Body.String())
	}
}
