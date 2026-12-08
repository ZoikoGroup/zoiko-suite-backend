package authz

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	svcenvelope "zoiko.io/contract-lifecycle-svc/internal/envelope"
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

	c := NewClient(srv.URL)
	ctx := svcenvelope.WithEnvelope(context.Background(), svcenvelope.Envelope{TenantID: "tenant-a"})
	if err := c.CheckAllowed(ctx, "principal-1", "le-1", "SOME_ACTION"); err != nil {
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

	c := NewClient(srv.URL)
	if err := c.CheckAllowed(context.Background(), "principal-1", "le-1", "SOME_ACTION"); err != ErrAuthorizationDenied {
		t.Fatalf("expected ErrAuthorizationDenied, got %v", err)
	}
}

// --- CheckSignerAuthority ---

func signerServer(t *testing.T, status int, resp map[string]any, got *map[string]any, gotHeaders *http.Header) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got != nil {
			_ = json.NewDecoder(r.Body).Decode(got)
		}
		if gotHeaders != nil {
			*gotHeaders = r.Header.Clone()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(resp)
	}))
}

func TestCheckSignerAuthority_SendsSignatoryAmountCurrencyAndLimitRequirement(t *testing.T) {
	var body map[string]any
	var headers http.Header
	srv := signerServer(t, 200, map[string]any{"decision_outcome": "GRANTED"}, &body, &headers)
	defer srv.Close()

	ctx := svcenvelope.WithEnvelope(context.Background(), svcenvelope.Envelope{TenantID: "tenant-a", CorrelationID: "corr-1"})
	if err := NewClient(srv.URL).CheckSignerAuthority(ctx, "signer-1", "le-1", 250000.5, "EUR", true); err != nil {
		t.Fatalf("CheckSignerAuthority: %v", err)
	}
	if body["principal_id"] != "signer-1" || body["legal_entity_id"] != "le-1" || body["action_type"] != ActionContractSign {
		t.Errorf("unexpected request identity: %v", body)
	}
	attrs, _ := body["attributes"].(map[string]any)
	if attrs["amount"] != "250000.5" || attrs["currency"] != "EUR" ||
		attrs["authority_type"] != "contract.sign" || attrs["authority_limit_required"] != "true" {
		t.Errorf("unexpected attributes: %v", attrs)
	}
	if headers.Get("X-Tenant-Id") != "tenant-a" || headers.Get("X-Correlation-ID") != "corr-1" {
		t.Errorf("envelope not forwarded: tenant=%q correlation=%q", headers.Get("X-Tenant-Id"), headers.Get("X-Correlation-ID"))
	}
}

func TestCheckSignerAuthority_LimitNotRequired_OmitsTheFlag(t *testing.T) {
	var body map[string]any
	srv := signerServer(t, 200, map[string]any{"decision_outcome": "GRANTED"}, &body, nil)
	defer srv.Close()
	if err := NewClient(srv.URL).CheckSignerAuthority(context.Background(), "s", "le", 10, "USD", false); err != nil {
		t.Fatal(err)
	}
	if _, present := body["attributes"].(map[string]any)["authority_limit_required"]; present {
		t.Error("authority_limit_required must not be sent when the limit is not required")
	}
}

func TestCheckSignerAuthority_DeniedCarriesTheBasis(t *testing.T) {
	srv := signerServer(t, 200, map[string]any{
		"decision_outcome": "DENIED", "decision_basis": "authority_limit:exceeded:upper_limit",
		"reason_codes": []string{"AUTHORITY_LIMIT_EXCEEDED"},
	}, nil, nil)
	defer srv.Close()

	err := NewClient(srv.URL).CheckSignerAuthority(context.Background(), "s", "le", 1, "USD", true)
	if !errors.Is(err, ErrAuthorizationDenied) {
		t.Fatalf("expected a denial, got %v", err)
	}
	var denied *SignerDeniedError
	if !errors.As(err, &denied) || denied.Basis != "authority_limit:exceeded:upper_limit" ||
		len(denied.ReasonCodes) != 1 || denied.ReasonCodes[0] != "AUTHORITY_LIMIT_EXCEEDED" {
		t.Fatalf("denial did not carry its basis and reason codes: %+v", denied)
	}
}

func TestCheckSignerAuthority_StepUpIsNotGranted(t *testing.T) {
	srv := signerServer(t, 200, map[string]any{"decision_outcome": "STEP_UP"}, nil, nil)
	defer srv.Close()
	if err := NewClient(srv.URL).CheckSignerAuthority(context.Background(), "s", "le", 1, "USD", true); !errors.Is(err, ErrAuthorizationDenied) {
		t.Fatalf("a STEP_UP outcome must not pass the gate, got %v", err)
	}
}

func TestCheckSignerAuthority_UnclearAnswersFailClosedAsUnavailable(t *testing.T) {
	for name, status := range map[string]int{"server error": 500, "bad request": 400, "unauthorized": 401} {
		srv := signerServer(t, status, map[string]any{"decision_outcome": "GRANTED"}, nil, nil)
		err := NewClient(srv.URL).CheckSignerAuthority(context.Background(), "s", "le", 1, "USD", true)
		srv.Close()
		if err != ErrAuthzServiceUnavailable {
			t.Errorf("%s: expected ErrAuthzServiceUnavailable, got %v", name, err)
		}
	}
	// Unreachable.
	if err := NewClient("http://127.0.0.1:1").CheckSignerAuthority(context.Background(), "s", "le", 1, "USD", true); err != ErrAuthzServiceUnavailable {
		t.Errorf("unreachable: expected ErrAuthzServiceUnavailable, got %v", err)
	}
}

func TestCheckSignerAuthority_IsNeverCached(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]string{"decision_outcome": "GRANTED"})
	}))
	defer srv.Close()
	c := NewClient(srv.URL)
	for i := 0; i < 3; i++ {
		if err := c.CheckSignerAuthority(context.Background(), "s", "le", 1, "USD", true); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 3 {
		t.Errorf("expected 3 live calls (amount is part of the decision), got %d", calls)
	}
}
