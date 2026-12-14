package mtls

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// mtls-management-svc issues a certificate only to the holder of the service's own bootstrap token (register M-01):
// the provisioning request carries it, and carries no header when there is none.
func TestProvisioningSendsTheBootstrapToken(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("X-Mtls-Bootstrap-Token"))
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	if _, err := NewClientHTTPClient(context.Background(), srv.URL, "svc", "scope", "tok-123"); err == nil {
		t.Fatal("a refused provisioning is an error")
	}
	if _, err := NewClientHTTPClient(context.Background(), srv.URL, "svc", "scope", ""); err == nil {
		t.Fatal("a refused provisioning is an error")
	}
	if len(got) != 2 || got[0] != "tok-123" || got[1] != "" {
		t.Fatalf("headers sent: %q", got)
	}
}
