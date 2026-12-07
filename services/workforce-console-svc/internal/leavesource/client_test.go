package leavesource

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func srv(t *testing.T, status int, body string, hdr *http.Header) *Client {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hdr != nil {
			*hdr = r.Header.Clone()
		}
		if r.URL.Path != "/v1/leave/requests/req-1" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.Close)
	return New(s.URL, "workforce-console-svc", nil)
}

func TestReadsTheStatusAsTheServiceIdentity(t *testing.T) {
	var h http.Header
	st, err := srv(t, 200, `{"request_id":"req-1","status":"submitted"}`, &h).Status(context.Background(), "T1", "E1", "req-1")
	if err != nil || st != StatusSubmitted {
		t.Fatalf("%q %v", st, err)
	}
	if h.Get("X-Principal-Id") != "workforce-console-svc" || h.Get("X-Tenant-Id") != "T1" || h.Get("X-Legal-Entity-Id") != "E1" {
		t.Fatalf("%v", h)
	}
}

func TestNotFoundIsSaidAndEveryOtherFailureIsAnError(t *testing.T) {
	if st, err := srv(t, 404, ``, nil).Status(context.Background(), "T1", "E1", "req-1"); err != nil || st != NotFound {
		t.Fatalf("%q %v", st, err)
	}
	for name, c := range map[string]*Client{
		"500":          srv(t, 500, `x`, nil),
		"403":          srv(t, 403, `{}`, nil),
		"unreadable":   srv(t, 200, `nope`, nil),
		"no status":    srv(t, 200, `{}`, nil),
		"unconfigured": New("", "p", nil),
		"unreachable":  New("http://127.0.0.1:1", "p", nil),
	} {
		if st, err := c.Status(context.Background(), "T1", "E1", "req-1"); err == nil {
			t.Errorf("%s: unknown must be an error, got %q", name, st)
		}
	}
}
