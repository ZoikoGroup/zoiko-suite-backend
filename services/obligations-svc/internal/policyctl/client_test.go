package policyctl_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/policyctl"
)

// The checker asks policy-svc for exactly the control_ref, accepts only an
// exact match, and maps every other answer to a refusal (fail closed).
func TestHTTPChecker_ResolvesOnlyAnExactControlAndFailsClosed(t *testing.T) {
	var asked string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Query().Get("filter[control_ref]")
		switch asked {
		case "CS-07":
			_, _ = w.Write([]byte(`{"items":[{"control_ref":"CS-07","title":"Vendor security review"}]}`))
		case "CS-0":
			// A prefix match from a looser filter must not count.
			_, _ = w.Write([]byte(`{"items":[{"control_ref":"CS-07","title":"Vendor security review"}]}`))
		case "DENIED":
			w.WriteHeader(http.StatusForbidden)
		case "BROKEN":
			w.WriteHeader(http.StatusInternalServerError)
		case "GARBLED":
			_, _ = w.Write([]byte(`not json`))
		default:
			_, _ = w.Write([]byte(`{"items":[]}`))
		}
	}))
	defer srv.Close()
	c := policyctl.NewHTTPChecker(srv.URL + "/")

	got, err := c.Resolve(context.Background(), "CS-07", "corr-1")
	if err != nil || got.ControlRef != "CS-07" || got.Title != "Vendor security review" || asked != "CS-07" {
		t.Fatalf("CS-07: %+v %v (asked %q)", got, err, asked)
	}
	for ref, want := range map[string]error{
		"CS-0":    domain.ErrControlNotFound,
		"NOPE":    domain.ErrControlNotFound,
		"DENIED":  domain.ErrAuthorizationDenied,
		"BROKEN":  domain.ErrPolicyServiceUnavailable,
		"GARBLED": domain.ErrPolicyServiceUnavailable,
	} {
		if _, err := c.Resolve(context.Background(), ref, ""); !errors.Is(err, want) {
			t.Errorf("%s: got %v, want %v", ref, err, want)
		}
	}

	srv.Close()
	if _, err := c.Resolve(context.Background(), "CS-07", ""); !errors.Is(err, domain.ErrPolicyServiceUnavailable) {
		t.Fatalf("unreachable: %v", err)
	}
	if _, err := (policyctl.Unconfigured{}).Resolve(context.Background(), "CS-07", ""); !errors.Is(err, domain.ErrPolicyServiceUnavailable) {
		t.Fatalf("unconfigured: %v", err)
	}
}
