package authz

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

func decideServer(t *testing.T, status int, body string) *HTTPClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return NewHTTPClient(srv.URL, zap.NewNop())
}

func TestDecide_GrantedCarriesFullDecision(t *testing.T) {
	c := decideServer(t, 200, `{"decision_outcome":"GRANTED","decision_basis":"ROLE_GRANT","access_decision_id":"dec-1",
		"policy_set_version":"ps-7","obligations":["RECORD_HIGH_RISK_EVIDENCE"],"reason_codes":["GRANT_MATCHED"],
		"expires_at":"2026-12-10T12:05:00Z"}`)
	d, err := c.Decide(context.Background(), "p", "le", "BANKREC_CERTIFY")
	if err != nil {
		t.Fatal(err)
	}
	if d.DecisionID != "dec-1" || d.DecisionBasis != "ROLE_GRANT" || d.PolicySetVersion != "ps-7" ||
		len(d.Obligations) != 1 || len(d.ReasonCodes) != 1 || d.ExpiresAt == nil || d.ExpiresAt.Minute() != 5 {
		t.Fatalf("decision not carried: %+v", d)
	}
}

func TestDecide_Refusals(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"denied", 200, `{"decision_outcome":"DENIED","access_decision_id":"d"}`, domain.ErrAuthorizationDenied},
		{"step up is not a grant", 200, `{"decision_outcome":"STEP_UP","access_decision_id":"d"}`, domain.ErrAuthorizationDenied},
		{"grant without decision id fails closed", 200, `{"decision_outcome":"GRANTED"}`, domain.ErrAuthorizationServiceUnavailable},
		{"unparseable expiry fails closed", 200, `{"decision_outcome":"GRANTED","access_decision_id":"d","expires_at":"soon"}`, domain.ErrAuthorizationServiceUnavailable},
		{"server error fails closed", 500, `boom`, domain.ErrAuthorizationServiceUnavailable},
		{"garbage fails closed", 200, `not json`, domain.ErrAuthorizationServiceUnavailable},
	}
	for _, tc := range cases {
		c := decideServer(t, tc.status, tc.body)
		if _, err := c.Decide(context.Background(), "p", "le", "BANKREC_CERTIFY"); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}
}
