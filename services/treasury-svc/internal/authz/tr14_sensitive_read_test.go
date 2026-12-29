package authz

// Tracker TR-14 (treasury A5): a sensitive read is decided by
// authorization-svc with its purpose, step-up and just-in-time context, and
// never from the decision cache.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
)

func TestTR14_DecideSensitiveRead(t *testing.T) {
	var calls int
	var gotBody map[string]any
	var gotHeader http.Header
	outcome, status := "GRANTED", http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		gotHeader = r.Header.Clone()
		gotBody = nil
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"decision_outcome": outcome, "access_decision_id": "dec-1", "reason_codes": []string{"R"}})
	}))
	defer srv.Close()
	c := NewHTTPClient(srv.URL, zap.NewNop())
	chk := domain.SensitiveReadCheck{
		TenantID: "t-1", PrincipalID: "p-1", LegalEntityID: "le-1", ActionType: "BANK_ACCOUNT_SENSITIVE_READ",
		BankAccountID: "acct-1", Purpose: "supplier payment check", AuthnAgeSeconds: "42", AssuranceLevel: "MFA",
		PrivilegedSessionID: "jit-1", CorrelationID: "corr-1",
	}

	d, err := c.DecideSensitiveRead(context.Background(), chk)
	if err != nil || d.Outcome != "GRANTED" || d.AccessDecisionID != "dec-1" {
		t.Fatalf("decision %+v %v", d, err)
	}
	attrs, _ := gotBody["attributes"].(map[string]any)
	if gotBody["action_type"] != "BANK_ACCOUNT_SENSITIVE_READ" || gotBody["legal_entity_id"] != "le-1" ||
		gotBody["resource_id"] != "acct-1" || gotBody["privileged_session_id"] != "jit-1" ||
		attrs["step_up_required"] != "true" || attrs["purpose"] != "supplier payment check" {
		t.Fatalf("request body %+v", gotBody)
	}
	for h, want := range map[string]string{"X-Tenant-Id": "t-1", "X-Authn-Age-Seconds": "42", "X-Assurance-Level": "MFA", "X-Purpose-Context": "supplier payment check"} {
		if gotHeader.Get(h) != want {
			t.Errorf("%s = %q, want %q", h, gotHeader.Get(h), want)
		}
	}

	// Never cached: the same read asks again.
	if _, err := c.DecideSensitiveRead(context.Background(), chk); err != nil || calls != 2 {
		t.Fatalf("second read: %v, %d calls", err, calls)
	}
	// No session: the field is left out, not sent empty.
	chk.PrivilegedSessionID = ""
	if _, err := c.DecideSensitiveRead(context.Background(), chk); err != nil {
		t.Fatal(err)
	}
	if _, present := gotBody["privileged_session_id"]; present {
		t.Fatalf("empty session sent: %+v", gotBody)
	}

	outcome = "STEP_UP"
	if d, err := c.DecideSensitiveRead(context.Background(), chk); err != nil || d.Outcome != "STEP_UP" {
		t.Fatalf("step-up: %+v %v", d, err)
	}
	// Fail closed: an answer without an outcome, or a non-200.
	outcome = ""
	if _, err := c.DecideSensitiveRead(context.Background(), chk); !errors.Is(err, domain.ErrAuthzServiceUnavailable) {
		t.Fatalf("no outcome: %v", err)
	}
	outcome, status = "GRANTED", http.StatusInternalServerError
	if _, err := c.DecideSensitiveRead(context.Background(), chk); !errors.Is(err, domain.ErrAuthzServiceUnavailable) {
		t.Fatalf("500: %v", err)
	}
}
