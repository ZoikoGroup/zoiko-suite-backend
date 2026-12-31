package jurisdictions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func fake(status int, body string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/jurisdiction-resolutions" || r.URL.Query().Get("code") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

func TestClient_Answers(t *testing.T) {
	cases := map[string]struct {
		status int
		body   string
		want   string
	}{
		"resolved":       {200, `{"jurisdiction_id":"j1","jurisdiction_code":"GB"}`, Verified},
		"unknown":        {404, `{"code":"unknown_jurisdiction_code"}`, Unknown},
		"not mapped":     {404, `{"code":"code_not_mapped_at"}`, Unknown},
		"retired":        {410, `{"code":"jurisdiction_retired"}`, Retired},
		"ambiguous":      {409, `{"code":"ambiguous_jurisdiction_code"}`, Ambiguous},
		"a gateway 404":  {404, `not found`, NotChecked},
		"store outage":   {503, `{"code":"store_unavailable"}`, NotChecked},
		"a stray 409":    {409, `{"code":"alias_conflict"}`, NotChecked},
		"server failure": {500, ``, NotChecked},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			srv := fake(c.status, c.body)
			defer srv.Close()
			if got := Check(context.Background(), NewClient(srv.URL), "t1", "p1", "GB"); got != c.want {
				t.Errorf("got %s, want %s", got, c.want)
			}
		})
	}
}

func TestClient_NeverGuesses(t *testing.T) {
	ctx := context.Background()
	if got := Check(ctx, NewClient(""), "t", "p", "GB"); got != NotChecked {
		t.Errorf("unconfigured: %s", got)
	}
	if got := Check(ctx, nil, "t", "p", "GB"); got != NotChecked {
		t.Errorf("nil checker: %s", got)
	}
	if got := Check(ctx, NewClient("http://127.0.0.1:1"), "t", "p", "GB"); got != NotChecked {
		t.Errorf("unreachable service: %s", got)
	}
	srv := fake(200, `{}`)
	defer srv.Close()
	if got := Check(ctx, NewClient(srv.URL), "t", "p", "*"); got != NotApplicable {
		t.Errorf("the entity-wide wildcard is not a code: %s", got)
	}
	if got := Check(ctx, NewClient(srv.URL), "t", "p", "  "); got != NotChecked {
		t.Errorf("a blank code: %s", got)
	}
}

func TestClient_SendsCallerHeadersAndTheCode(t *testing.T) {
	var tenant, principal, code string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenant, principal, code = r.Header.Get("X-Tenant-Id"), r.Header.Get("X-Principal-Id"), r.URL.Query().Get("code")
		w.WriteHeader(200)
	}))
	defer srv.Close()
	Check(context.Background(), NewClient(srv.URL), "t1", "p1", "US-CA")
	if tenant != "t1" || principal != "p1" || code != "US-CA" {
		t.Errorf("sent %q %q %q", tenant, principal, code)
	}
}
