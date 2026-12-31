package retention

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestResolve(t *testing.T) {
	var gotQuery, gotTenant string
	var gotPrincipal string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery, gotTenant, gotPrincipal = r.URL.RawQuery, r.Header.Get("X-Tenant-Id"), r.Header.Get("X-Principal-Id")
		switch r.URL.Query().Get("entity_ref") {
		case "clear":
			_, _ = w.Write([]byte(`{"blocked":false,"applicable_policy":{"retention_policy_id":"p"}}`))
		case "held":
			_, _ = w.Write([]byte(`{"blocked":true,"matched_hold":{"legal_hold_id":"h1","authority":"High Court","hold_status":"ACTIVE"}}`))
		case "headless":
			_, _ = w.Write([]byte(`{"blocked":true}`))
		case "refused":
			w.WriteHeader(http.StatusBadRequest)
		default:
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL)
	caller := Caller{TenantID: "t1", PrincipalID: "p1"}

	res, err := c.Resolve(context.Background(), caller, "CORPORATE_RECORD", "clear")
	if err != nil || res.Blocked {
		t.Fatalf("clear: %+v %v", res, err)
	}
	if gotTenant != "t1" || gotPrincipal != "p1" || gotQuery != "entity_ref=clear&record_class=CORPORATE_RECORD" {
		t.Fatalf("request: %q %q %q", gotQuery, gotTenant, gotPrincipal)
	}
	res, err = c.Resolve(context.Background(), caller, "CORPORATE_RECORD", "held")
	if err != nil || !res.Blocked || res.Hold.ID != "h1" || res.Hold.Authority != "High Court" {
		t.Fatalf("held: %+v %v", res, err)
	}
	for ent, want := range map[string]error{"headless": ErrUnavailable, "refused": ErrRefused, "boom": ErrUnavailable} {
		if _, err := c.Resolve(context.Background(), caller, "CORPORATE_RECORD", ent); err != want {
			t.Errorf("%s: %v, want %v", ent, err, want)
		}
	}
	if _, err := NewClient("").Resolve(context.Background(), caller, "CORPORATE_RECORD", "x"); err != ErrNotConfigured {
		t.Fatalf("unset: %v", err)
	}
	srv.Close()
	if _, err := c.Resolve(context.Background(), caller, "CORPORATE_RECORD", "x"); err != ErrUnavailable {
		t.Fatalf("down: %v", err)
	}
}
