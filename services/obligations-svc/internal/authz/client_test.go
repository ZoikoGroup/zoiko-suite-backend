package authz

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/domain"
	svcenvelope "zoiko.io/obligations-svc/internal/envelope"
)

// TestCheckAllowed_ForwardsTenantFromEnvelope pins the fix for a real bug:
// authorization-svc's resolveTenantScope silently narrows to global-only SoD
// rules when no tenant is forwarded — a dangerous-because-silent gap. The
// tenant must come from the canonical envelope in context, not be omitted.
func TestCheckAllowed_ForwardsTenantFromEnvelope(t *testing.T) {
	var gotTenant string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTenant = r.Header.Get("X-Tenant-Id")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"decision_outcome": "GRANTED"})
	}))
	defer srv.Close()

	c := NewHTTPClient(srv.URL, zap.NewNop())
	ctx := svcenvelope.WithEnvelope(context.Background(), svcenvelope.Envelope{TenantID: "tenant-a"})
	if err := c.CheckAllowed(ctx, "principal-1", "le-1", "", "SOME_ACTION", ""); err != nil {
		t.Fatalf("CheckAllowed: %v", err)
	}
	if gotTenant != "tenant-a" {
		t.Fatalf("expected X-Tenant-Id to be forwarded as %q, got %q", "tenant-a", gotTenant)
	}
}

func TestCheckAllowed_Denied(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"decision_outcome": "DENIED"})
	}))
	defer srv.Close()

	c := NewHTTPClient(srv.URL, zap.NewNop())
	if err := c.CheckAllowed(context.Background(), "principal-1", "le-1", "", "SOME_ACTION", ""); err != domain.ErrAuthorizationDenied {
		t.Fatalf("expected ErrAuthorizationDenied, got %v", err)
	}
}

// Refusals must not open the breaker: before 30 Nov 2026 five DENIED answers
// in a row (one person without a grant reloading a page) opened it, and every
// caller's obligation reads then failed closed with 503 for 30 seconds.
func TestCheckAllowed_DenialsDoNotOpenBreaker(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		outcome := "DENIED"
		if r.Header.Get("X-Principal-Id") == "granted" {
			outcome = "GRANTED"
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"decision_outcome": outcome})
	}))
	defer srv.Close()

	c := NewHTTPClient(srv.URL, zap.NewNop())
	for i := 0; i < 10; i++ {
		if err := c.CheckAllowed(context.Background(), "denied", "le-1", "", "SOME_ACTION", ""); err != domain.ErrAuthorizationDenied {
			t.Fatalf("call %d: expected ErrAuthorizationDenied, got %v", i, err)
		}
	}
	if err := c.CheckAllowed(context.Background(), "granted", "le-1", "", "SOME_ACTION", ""); err != nil {
		t.Fatalf("a granted caller after ten refusals: expected nil, got %v (breaker opened by denials)", err)
	}
	if calls != 11 {
		t.Fatalf("expected every call to reach authorization-svc, got %d of 11", calls)
	}
}

// authorization-svc answers HTTP 403 tenant_scope_mismatch (no decision body)
// when the request names a legal entity outside the caller's tenant. That is
// a refusal, not an outage: it used to be read as "authorization unavailable"
// (503, retryable) and counted by the breaker, so five requests naming a
// foreign entity id made every obligation read and write answer 503 for 30 s,
// for every caller (live test 17 Dec 2026).
func TestCheckAllowed_ScopeRefusalIsADenialAndKeepsTheBreakerClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("X-Principal-Id") == "granted" {
			_ = json.NewEncoder(w).Encode(map[string]string{"decision_outcome": "GRANTED"})
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "tenant_scope_mismatch"})
	}))
	defer srv.Close()

	c := NewHTTPClient(srv.URL, zap.NewNop())
	for i := 0; i < 10; i++ {
		if err := c.CheckAllowed(context.Background(), "someone", "foreign-entity", "", "SOME_ACTION", ""); err != domain.ErrAuthorizationDenied {
			t.Fatalf("call %d: expected ErrAuthorizationDenied, got %v", i, err)
		}
	}
	if err := c.CheckAllowed(context.Background(), "granted", "le-1", "", "SOME_ACTION", ""); err != nil {
		t.Fatalf("a granted caller after ten scope refusals: expected nil, got %v (breaker opened by refusals)", err)
	}
}

// authorization-svc answers HTTP 400 when the request itself is malformed (a
// legal_entity_id that is not a UUID). That says nothing about its health: it
// still fails closed for that one request, but it must not be counted by the
// breaker, or five requests with ?legal_entity_id=not-a-uuid made every
// obligation read and write answer 503 for 30 s, for every caller (live test
// 21 Dec 2026).
func TestCheckAllowed_RequestRejectionsKeepTheBreakerClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("X-Principal-Id") == "granted" {
			_ = json.NewEncoder(w).Encode(map[string]string{"decision_outcome": "GRANTED"})
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_legal_entity_id"})
	}))
	defer srv.Close()

	c := NewHTTPClient(srv.URL, zap.NewNop())
	for i := 0; i < 10; i++ {
		if err := c.CheckAllowed(context.Background(), "someone", "not-a-uuid", "", "SOME_ACTION", ""); err != domain.ErrAuthorizationUnavailable {
			t.Fatalf("call %d: expected ErrAuthorizationUnavailable (fail closed), got %v", i, err)
		}
	}
	if err := c.CheckAllowed(context.Background(), "granted", "le-1", "", "SOME_ACTION", ""); err != nil {
		t.Fatalf("a granted caller after ten rejected requests: expected nil, got %v (breaker opened by bad requests)", err)
	}
}

// A real outage (5xx) still fails closed as unavailable and opens the breaker.
func TestCheckAllowed_ServerErrorsStillOpenBreaker(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	c := NewHTTPClient(srv.URL, zap.NewNop())
	for i := 0; i < 8; i++ {
		if err := c.CheckAllowed(context.Background(), "p", "le-1", "", "SOME_ACTION", ""); err != domain.ErrAuthorizationUnavailable {
			t.Fatalf("call %d: expected ErrAuthorizationUnavailable, got %v", i, err)
		}
	}
	if calls != 5 {
		t.Fatalf("the breaker should open after 5 server failures; the server saw %d calls", calls)
	}
}
