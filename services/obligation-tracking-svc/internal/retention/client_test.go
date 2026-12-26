package retention

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func serve(t *testing.T, status int, body string, seen *http.Request) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			*seen = *r.Clone(r.Context())
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, "OBLIGATION_DISPUTE")
}

func TestNotConfiguredIsNotConfigured(t *testing.T) {
	if NewClient("", "X") != nil || NewClient("http://x", "") != nil {
		t.Fatal("unset URL or record class must yield a nil (NOT_CONFIGURED) client")
	}
	if got := Check(context.Background(), NewClient("", ""), "t", "p", "", "le"); got != NotConfigured {
		t.Fatalf("got %s", got)
	}
}

func TestResolveAnswers(t *testing.T) {
	var seen http.Request
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"held", 200, `{"blocked":true,"matched_hold":{"legal_hold_id":"h1"}}`, Held},
		{"not held", 200, `{"blocked":false}`, NotHeld},
		{"blocked without a hold is not trusted", 200, `{"blocked":true}`, Unavailable},
		{"missing blocked field is not NOT_HELD", 200, `{}`, Unavailable},
		{"garbage", 200, `not json`, Unavailable},
		{"401 is not NOT_HELD", 401, `{"error":"x"}`, Unavailable},
		{"500 is not NOT_HELD", 500, ``, Unavailable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cl := serve(t, c.status, c.body, &seen)
			if got := cl.Check(context.Background(), "tenant-a", "user-1", "corr-1", "le-us"); got != c.want {
				t.Fatalf("got %s want %s", got, c.want)
			}
		})
	}
	if seen.Header.Get("X-Tenant-Id") != "tenant-a" || seen.Header.Get("X-Principal-Id") != "user-1" ||
		seen.Header.Get("X-Legal-Entity-Id") != "le-us" || seen.Header.Get("X-Correlation-ID") != "corr-1" {
		t.Errorf("identity headers not forwarded: %v", seen.Header)
	}
	if seen.URL.Query().Get("record_class") != "OBLIGATION_DISPUTE" || seen.URL.Query().Get("entity_ref") != "le-us" {
		t.Errorf("query = %s", seen.URL.RawQuery)
	}
}

func TestUnreachableIsUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	if got := NewClient(url, "C").Check(context.Background(), "t", "p", "", "le"); got != Unavailable {
		t.Fatalf("got %s", got)
	}
}
