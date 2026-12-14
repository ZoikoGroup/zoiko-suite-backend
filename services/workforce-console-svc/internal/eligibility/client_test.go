package eligibility

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

const emp = "11111111-1111-1111-1111-111111111111"

func serve(t *testing.T, status int, body string, seen *http.Header) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			*seen = r.Header.Clone()
		}
		if r.URL.Path != "/v1/compliance/alerts" || r.URL.Query().Get("legal_entity_id") != "E1" {
			t.Errorf("unexpected request %s", r.URL.String())
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, "workforce-console-svc", nil)
}

func TestCountsOnlyThisWorkersOpenEligibilityAlerts(t *testing.T) {
	body := `[
	 {"employee_id":"` + emp + `","category":"VISA_EXPIRATION","is_resolved":false},
	 {"employee_id":"` + emp + `","category":"I9_VERIFICATION_REQUIRED","is_resolved":false},
	 {"employee_id":"` + emp + `","category":"RIGHT_TO_WORK","is_resolved":true},
	 {"employee_id":"` + emp + `","category":"HOUR_LIMIT_BREACH","is_resolved":false},
	 {"employee_id":"someone-else","category":"VISA_EXPIRATION","is_resolved":false}
	]`
	var h http.Header
	c := serve(t, 200, body, &h)
	n, err := c.OpenEligibilityAlerts(context.Background(), Caller{TenantID: "T1", LegalEntityID: "E1", CorrelationID: "c1"}, emp)
	if err != nil || n != 2 {
		t.Fatalf("two open eligibility alerts for this worker expected (resolved, other-category and other-worker ones ignored): n=%d err=%v", n, err)
	}
	if h.Get("X-Principal-Id") != "workforce-console-svc" || h.Get("X-Tenant-Id") != "T1" ||
		h.Get("X-Legal-Entity-Id") != "E1" || h.Get("X-Correlation-ID") != "c1" || h.Get("X-Source-Channel") != "system" {
		t.Fatalf("the read must be made as the service identity with the caller's tenant and entity: %v", h)
	}
}

func TestNoAlertsIsZero(t *testing.T) {
	n, err := serve(t, 200, `[]`, nil).OpenEligibilityAlerts(context.Background(), Caller{TenantID: "T1", LegalEntityID: "E1"}, emp)
	if err != nil || n != 0 {
		t.Fatalf("n=%d err=%v", n, err)
	}
}

// An unknown answer must never read as "none": every failure is an error.
func TestEveryFailureIsAnErrorNeverZero(t *testing.T) {
	for name, c := range map[string]*Client{
		"server error":   serve(t, 500, `oops`, nil),
		"forbidden":      serve(t, 403, `{}`, nil),
		"unreadable":     serve(t, 200, `not json`, nil),
		"wrong shape":    serve(t, 200, `{"alerts":[]}`, nil),
		"not configured": New("", "p", nil),
		"unreachable":    New("http://127.0.0.1:1", "p", nil),
	} {
		if n, err := c.OpenEligibilityAlerts(context.Background(), Caller{TenantID: "T1", LegalEntityID: "E1"}, emp); err == nil {
			t.Errorf("%s: expected an error, got n=%d", name, n)
		}
	}
}
