package handler_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/handler"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
)

// BR-13: ZS-API-001 §9. A replay-capable command needs an Idempotency-Key; a key already completed with the same
// request replays its original result; with a different request it is a 409.
func idemRequest(r http.Handler, path, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", testTenant)
	req.Header.Set("X-Principal-Id", "p1")
	req.Header.Set("If-Match", `"1"`)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestIdempotency_KeyRequiredAndWellFormed(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{}, &stubLedger{})
	const path = "/v1/reconciliation-runs/r1/bind-policy"
	if rec := idemRequest(r, path, "", `{"policy_id":"p"}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "idempotency_key_required") {
		t.Fatalf("missing key: %d %s", rec.Code, rec.Body.String())
	}
	for _, bad := range []string{"has space", strings.Repeat("a", 256), "line\nbreak", "emoji-☃", "a,b"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"policy_id":"p"}`))
		req.Header.Set("X-Tenant-Id", testTenant)
		req.Header.Set("X-Principal-Id", "p1")
		req.Header.Set("If-Match", `"1"`)
		req.Header["Idempotency-Key"] = []string{bad}
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_idempotency_key") {
			t.Fatalf("key %q: %d %s", bad, rec.Code, rec.Body.String())
		}
	}
	for _, good := range []string{"01J6Z3Y8K2N4Q", "7f9c2b1e-4d3a-4c1b-9f00-123456789abc", "client:42/retry~3"} {
		if rec := idemRequest(r, path, good, `{"policy_id":"p"}`); rec.Code != http.StatusOK {
			t.Fatalf("key %q refused: %d %s", good, rec.Code, rec.Body.String())
		}
	}
}

func TestIdempotency_ReplayConflictAndFirstAttempt(t *testing.T) {
	const path = "/v1/reconciliation-runs/r1/bind-policy"
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, &stubLedger{})
	s.commands = map[string]*domain.CommandRecord{}

	// First attempt: runs, and the claim reaches the store.
	first := idemRequest(r, path, "key-1", `{"policy_id":"pol-1"}`)
	if first.Code != http.StatusOK {
		t.Fatalf("first attempt: %d %s", first.Code, first.Body.String())
	}

	// The store now holds a completed record for the same request: it is replayed, not run again.
	s.commands["key-1"] = &domain.CommandRecord{RequestHash: hashOf(t, r, path, `{"policy_id":"pol-1"}`), Status: 201, Body: []byte(`{"original":true}`)}
	s.bindPolicyErr = domain.ErrRunInvalidTransition // proves the handler did not run again
	rep := idemRequest(r, path, "key-1", `{ "policy_id" : "pol-1" }`)
	if rep.Code != 201 || rep.Header().Get("Idempotent-Replayed") != "true" || !strings.Contains(rep.Body.String(), `"original":true`) {
		t.Fatalf("replay: %d %q headers %v", rep.Code, rep.Body.String(), rep.Header())
	}
	// Same key, different request.
	conflict := idemRequest(r, path, "key-1", `{"policy_id":"pol-2"}`)
	if conflict.Code != http.StatusConflict || !strings.Contains(conflict.Body.String(), "idempotency_key_reuse_conflict") {
		t.Fatalf("different body under the same key: %d %s", conflict.Code, conflict.Body.String())
	}
	// Same key on another resource is a different request too.
	other := idemRequest(r, "/v1/reconciliation-runs/r2/bind-policy", "key-1", `{"policy_id":"pol-1"}`)
	if other.Code != http.StatusConflict {
		t.Fatalf("same key, other run: %d %s", other.Code, other.Body.String())
	}
}

// hashOf asks the middleware for the fingerprint it computes, by sending the request to a store that records it.
func hashOf(t *testing.T, _ http.Handler, path, body string) string {
	t.Helper()
	var got string
	s := newStubStore()
	s.onLookup = func(c domain.IdempotencyClaim) { got = c.RequestHash }
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, &stubLedger{})
	idemRequest(r, path, "probe", body)
	if got == "" {
		t.Fatal("the store was never asked about the key")
	}
	return got
}

func TestIdempotency_FingerprintIsSemantic(t *testing.T) {
	const path = "/v1/reconciliation-runs/r1/bind-policy"
	a := hashOf(t, nil, path, `{"policy_id":"p","extra":5000}`)
	for name, body := range map[string]string{
		"whitespace":    `{ "policy_id" : "p" , "extra" : 5000 }`,
		"key order":     `{"extra":5000,"policy_id":"p"}`,
		"number format": `{"policy_id":"p","extra":5000.00}`,
		"exponent":      `{"policy_id":"p","extra":5e3}`,
	} {
		if got := hashOf(t, nil, path, body); got != a {
			t.Errorf("%s changed the fingerprint", name)
		}
	}
	for name, body := range map[string]string{
		"other value":   `{"policy_id":"q","extra":5000}`,
		"other amount":  `{"policy_id":"p","extra":5001}`,
		"missing field": `{"policy_id":"p"}`,
		"string amount": `{"policy_id":"p","extra":"5000"}`,
	} {
		if got := hashOf(t, nil, path, body); got == a {
			t.Errorf("%s left the fingerprint unchanged", name)
		}
	}
	if hashOf(t, nil, "/v1/reconciliation-runs/r2/bind-policy", `{"policy_id":"p","extra":5000}`) == a {
		t.Error("another resource id left the fingerprint unchanged")
	}
}

func TestIdempotency_StoreFailureFailsClosed(t *testing.T) {
	s := newStubStore()
	s.commandErr = http.ErrAbortHandler
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, &stubLedger{})
	rec := idemRequest(r, "/v1/reconciliation-runs/r1/bind-policy", "k", `{"policy_id":"p"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d, want 503 (no command may run without replay protection)", rec.Code)
	}
}

// A concurrent first attempt that lost the race in the store gets the winner's result.
func TestIdempotency_StoreReplayIsAnswered(t *testing.T) {
	s := newStubStore()
	s.bindPolicyErr = &domain.IdempotentReplay{Status: 200, Body: []byte(`{"winner":true}`)}
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, &stubLedger{})
	rec := idemRequest(r, "/v1/reconciliation-runs/r1/bind-policy", "k", `{"policy_id":"p"}`)
	if rec.Code != 200 || rec.Header().Get("Idempotent-Replayed") != "true" || !strings.Contains(rec.Body.String(), "winner") {
		t.Fatalf("got %d %s %v", rec.Code, rec.Body.String(), rec.Header())
	}
	s.bindPolicyErr = domain.ErrIdempotencyKeyConflict
	rec = idemRequest(r, "/v1/reconciliation-runs/r1/bind-policy", "k", `{"policy_id":"p"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "idempotency_key_reuse_conflict") {
		t.Fatalf("conflict from the store: %d %s", rec.Code, rec.Body.String())
	}
}

// The same unwinding works through the specific error writers of the other commands, not only the generic one.
func TestIdempotency_StoreReplayThroughTheGroupAndFreezeWriters(t *testing.T) {
	replay := &domain.IdempotentReplay{Status: 200, Body: []byte(`{"winner":true}`)}
	s := newStubStore()
	groupLines(s)
	s.matchGroup = proposedGroup(domain.MatchGroupProposed)
	s.group.decideErr = replay
	rec := idemRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{}, twoJournals()), "/v1/match-groups/g-1/confirm", "k", "{}")
	if rec.Code != 200 || rec.Header().Get("Idempotent-Replayed") != "true" || !strings.Contains(rec.Body.String(), "winner") {
		t.Fatalf("group confirm: %d %s %v", rec.Code, rec.Body.String(), rec.Header())
	}
	s.group.decideErr = domain.ErrIdempotencyKeyConflict
	rec = idemRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{}, twoJournals()), "/v1/match-groups/g-1/confirm", "k", "{}")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "idempotency_key_reuse_conflict") {
		t.Fatalf("group confirm conflict: %d %s", rec.Code, rec.Body.String())
	}
}

// capturingAuthz records every check and can be told to refuse (CTO directive D7).
type capturingAuthz struct {
	err   error
	calls [][2]string
}

func (a *capturingAuthz) CheckAllowed(_ context.Context, _, entity, action string) error {
	a.calls = append(a.calls, [2]string{entity, action})
	return a.err
}

func replayRouter(s *stubStore, a *capturingAuthz) http.Handler {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(s, a, &stubLedger{}, nil, &stubClose{}, zap.NewNop()).WithBookSource(&stubBook{}).WithAccountRegistry(&stubRegistry{})
	handler.RegisterRoutes(r, h)
	return r
}

// CTO directive D7: the checks a keyed command passes are recorded with its claim, and a replay repeats them.
func TestIdempotency_ReplayRechecksAuthorization(t *testing.T) {
	const path = "/v1/reconciliation-runs/r1/bind-policy"
	s := newStubStore()
	s.commands = map[string]*domain.CommandRecord{}
	var claim domain.IdempotencyClaim
	s.onLookup = func(c domain.IdempotencyClaim) { claim = c }
	a := &capturingAuthz{}
	r := replayRouter(s, a)

	if rec := idemRequest(r, path, "key-d7", `{"policy_id":"pol-1"}`); rec.Code != http.StatusOK {
		t.Fatalf("first attempt: %d %s", rec.Code, rec.Body.String())
	}
	got := claim.Authz.Snapshot()
	if len(got) == 0 {
		t.Fatal("the checks the command passed were not recorded with the claim")
	}
	for _, c := range got {
		if c.LegalEntityID == "" || c.Action == "" {
			t.Fatalf("incomplete recorded check: %+v", c)
		}
	}

	hash := claim.RequestHash
	s.commands["key-d7"] = &domain.CommandRecord{RequestHash: hash, Status: 201, Body: []byte(`{"secret":"original"}`), AuthzChecks: got}

	// Still permitted: replayed, and the recorded (entity, action) pairs were asked again.
	a.calls = nil
	rep := idemRequest(r, path, "key-d7", `{"policy_id":"pol-1"}`)
	if rep.Code != 201 || rep.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("permitted replay: %d %s", rep.Code, rep.Body.String())
	}
	if len(a.calls) != len(got) || a.calls[0][0] != got[0].LegalEntityID || a.calls[0][1] != got[0].Action {
		t.Fatalf("replay rechecked %v, want %v", a.calls, got)
	}

	// Permission withdrawn: refused, and the stored result is not exposed.
	a.err = domain.ErrAuthorizationDenied
	denied := idemRequest(r, path, "key-d7", `{"policy_id":"pol-1"}`)
	if denied.Code != http.StatusForbidden || strings.Contains(denied.Body.String(), "secret") || denied.Header().Get("Idempotent-Replayed") != "" {
		t.Fatalf("withdrawn permission: %d %s", denied.Code, denied.Body.String())
	}
	// Authorization unavailable: fail closed.
	a.err = domain.ErrAuthorizationServiceUnavailable
	down := idemRequest(r, path, "key-d7", `{"policy_id":"pol-1"}`)
	if down.Code != http.StatusServiceUnavailable || strings.Contains(down.Body.String(), "secret") {
		t.Fatalf("authz down: %d %s", down.Code, down.Body.String())
	}

	// A claim written before migration 000040 has no recorded checks and replays as before.
	a.err = domain.ErrAuthorizationDenied
	s.commands["key-d7"] = &domain.CommandRecord{RequestHash: hash, Status: 201, Body: []byte(`{"secret":"original"}`)}
	legacy := idemRequest(r, path, "key-d7", `{"policy_id":"pol-1"}`)
	if legacy.Code != 201 {
		t.Fatalf("legacy claim: %d", legacy.Code)
	}
}

// CTO directive D7: a key answered from the archive is never executed again; an expired payload is a defined 409.
func TestIdempotency_ArchivedKeys(t *testing.T) {
	const path = "/v1/reconciliation-runs/r1/bind-policy"
	s := newStubStore()
	s.commands = map[string]*domain.CommandRecord{}
	a := &capturingAuthz{}
	r := replayRouter(s, a)
	hash := hashOf(t, r, path, `{"policy_id":"pol-1"}`)
	s.bindPolicyErr = domain.ErrRunInvalidTransition // proves the handler never runs

	s.commands["k-arch"] = &domain.CommandRecord{RequestHash: hash, Status: 201, Body: []byte(`{"archived":true}`), Archived: true,
		AuthzChecks: []domain.AuthzCheck{{LegalEntityID: "le-1", Action: "BANKREC_RUN"}}}
	rep := idemRequest(r, path, "k-arch", `{"policy_id":"pol-1"}`)
	if rep.Code != 201 || rep.Header().Get("Idempotency-Archived") != "true" || rep.Header().Get("Idempotent-Replayed") != "true" ||
		!strings.Contains(rep.Body.String(), `"archived":true`) {
		t.Fatalf("archived replay: %d %s %v", rep.Code, rep.Body.String(), rep.Header())
	}
	if len(a.calls) != 1 {
		t.Fatalf("an archived replay is authorization-checked too: %v", a.calls)
	}

	s.commands["k-exp"] = &domain.CommandRecord{RequestHash: hash, Status: 201, Archived: true, BodyExpired: true}
	exp := idemRequest(r, path, "k-exp", `{"policy_id":"pol-1"}`)
	if exp.Code != http.StatusConflict || !strings.Contains(exp.Body.String(), "idempotency_result_expired") {
		t.Fatalf("expired payload: %d %s", exp.Code, exp.Body.String())
	}
}
