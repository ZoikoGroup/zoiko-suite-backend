package vault

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestVersionIDFromRef(t *testing.T) {
	const id = "6f1c1c58-6a64-4b0e-9d5c-2f9a3f9c1a11"
	for ref, want := range map[string]string{
		id:                                id,
		"vault://" + id:                   id,
		"vault://document-versions/" + id: id,
		" vault://a/b/" + id + " ":        id,
		"vault://articles-2026":           "",
		"https://example.com/" + id:       "",
		"":                                "",
		"not-a-uuid":                      "",
	} {
		got, ok := VersionIDFromRef(ref)
		if got != want || ok != (want != "") {
			t.Errorf("%q -> %q,%v; want %q", ref, got, ok, want)
		}
	}
}

func TestGetVersion(t *testing.T) {
	var gotHeaders http.Header
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders, gotPath = r.Header, r.URL.Path
		switch r.URL.Path {
		case "/v1/document-versions/ok":
			_, _ = w.Write([]byte(`{"version_id":"ok","document_id":"d","content_hash":"abcd","commit_status":"COMMITTED"}`))
		case "/v1/document-versions/nohash":
			_, _ = w.Write([]byte(`{"version_id":"nohash"}`))
		case "/v1/document-versions/missing":
			w.WriteHeader(http.StatusNotFound)
		case "/v1/document-versions/denied":
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL + "/")
	caller := Caller{TenantID: "t1", PrincipalID: "p1", CorrelationID: "c1"}

	v, err := c.GetVersion(context.Background(), caller, "ok")
	if err != nil || v.ContentHash != "abcd" || v.CommitStatus != "COMMITTED" {
		t.Fatalf("ok: %+v %v", v, err)
	}
	if gotPath != "/v1/document-versions/ok" || gotHeaders.Get("X-Tenant-Id") != "t1" || gotHeaders.Get("X-Principal-Id") != "p1" || gotHeaders.Get("X-Correlation-ID") != "c1" {
		t.Fatalf("request: %s %v", gotPath, gotHeaders)
	}
	for id, want := range map[string]error{"missing": ErrNotFound, "denied": ErrAccessDenied, "boom": ErrUnavailable, "nohash": ErrUnavailable} {
		if _, err := c.GetVersion(context.Background(), caller, id); err != want {
			t.Errorf("%s: %v, want %v", id, err, want)
		}
	}
	if _, err := NewClient("").GetVersion(context.Background(), caller, "ok"); err != ErrNotConfigured {
		t.Fatalf("unset: %v", err)
	}
	srv.Close()
	if _, err := c.GetVersion(context.Background(), caller, "ok"); err != ErrUnavailable {
		t.Fatalf("down: %v", err)
	}
}
