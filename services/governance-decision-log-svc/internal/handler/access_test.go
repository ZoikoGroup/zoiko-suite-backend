package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/governance-decision-log-svc/internal/authz"
	"zoiko.io/governance-decision-log-svc/internal/handler"
)

// GET /v1/access (16 Dec 2026, walkthrough step 11): what the caller may do on
// the ledger, for the console's menu and buttons. Asking "may I" refuses
// nothing, so every check is a probe: authorization-svc keeps it in its own
// log and relays no DENY to this ledger.

// actionAuthz grants exactly the action|scope pairs in allow.
type actionAuthz struct {
	allow  map[string]bool
	err    error
	probes []string
	checks []string
}

func (a *actionAuthz) CheckAllowed(_ context.Context, _, scope, action string) error {
	a.checks = append(a.checks, action+"|"+scope)
	return a.answer(scope, action)
}

func (a *actionAuthz) ProbeAllowed(_ context.Context, _, scope, action string) error {
	a.probes = append(a.probes, action+"|"+scope)
	return a.answer(scope, action)
}

func (a *actionAuthz) answer(scope, action string) error {
	if a.err != nil {
		return a.err
	}
	if a.allow[action+"|"+scope] {
		return nil
	}
	return authz.ErrDenied
}

func getAccess(t *testing.T, az *actionAuthz, query string) (int, map[string]any) {
	t.Helper()
	r := chi.NewRouter()
	handler.RegisterRoutes(r, handler.New(&stubStore{}, az, &stubPolicyClient{}, testAuthzScopeID, zap.NewNop()))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, authed(httptest.NewRequest(http.MethodGet, "/v1/access"+query, nil)))
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body
}

const accessEntity = "eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee"

func TestAccess_NoRightsAnswersFalseAndRelaysNothing(t *testing.T) {
	az := &actionAuthz{}
	code, body := getAccess(t, az, "")
	if code != http.StatusOK {
		t.Fatalf("status %d, want 200: refused rights are an answer, not an error", code)
	}
	if body["read"] != false || body["replay"] != false || body["seal"] != false {
		t.Fatalf("body %v", body)
	}
	if len(az.checks) != 0 {
		t.Fatalf("plain checks %v: every check must be a probe, or each would reach the ledger as a refusal", az.checks)
	}
}

func TestAccess_PlatformReaderAndSealer(t *testing.T) {
	az := &actionAuthz{allow: map[string]bool{
		handler.ActionReadDecision + "|" + testAuthzScopeID: true,
		handler.ActionSealEvidence + "|" + testAuthzScopeID: true,
	}}
	_, body := getAccess(t, az, "?legal_entity_id="+accessEntity)
	if body["read"] != true || body["seal"] != true || body["replay"] != false {
		t.Fatalf("body %v", body)
	}
}

func TestAccess_EntityRightsCountForThatEntity(t *testing.T) {
	az := &actionAuthz{allow: map[string]bool{
		handler.ActionReadDecision + "|" + accessEntity:   true,
		handler.ActionReplayDecision + "|" + accessEntity: true,
	}}
	_, withEntity := getAccess(t, az, "?legal_entity_id="+accessEntity)
	if withEntity["read"] != true || withEntity["replay"] != true || withEntity["seal"] != false {
		t.Fatalf("with entity: %v", withEntity)
	}
	_, withoutEntity := getAccess(t, &actionAuthz{allow: az.allow}, "")
	if withoutEntity["read"] != false {
		t.Fatalf("without an entity only platform rights count: %v", withoutEntity)
	}
}

func TestAccess_AuthorizationDownIs503(t *testing.T) {
	code, _ := getAccess(t, &actionAuthz{err: authz.ErrUnavailable}, "")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503 (fail closed, never a guessed answer)", code)
	}
}

func TestAccess_NeedsAnIdentifiedCaller(t *testing.T) {
	r := chi.NewRouter()
	handler.RegisterRoutes(r, handler.New(&stubStore{}, &actionAuthz{}, &stubPolicyClient{}, testAuthzScopeID, zap.NewNop()))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/access", nil))
	if w.Code == http.StatusOK {
		t.Fatal("anonymous caller answered 200")
	}
}

// Replay is authorized on the decision's own entity only (ReplayDecision has
// no platform fallback), so a platform-scope replay right does not make
// replay true for an entity: the answer must match what the replay route does.
func TestAccess_ReplayFollowsTheReplayRouteRule(t *testing.T) {
	az := &actionAuthz{allow: map[string]bool{
		handler.ActionReplayDecision + "|" + testAuthzScopeID: true,
	}}
	_, withEntity := getAccess(t, az, "?legal_entity_id="+accessEntity)
	if withEntity["replay"] != false {
		t.Fatalf("platform replay right counted for an entity: %v", withEntity)
	}
	_, platformOnly := getAccess(t, &actionAuthz{allow: az.allow}, "")
	if platformOnly["replay"] != true {
		t.Fatalf("without an entity the platform scope is the scope asked: %v", platformOnly)
	}
}
