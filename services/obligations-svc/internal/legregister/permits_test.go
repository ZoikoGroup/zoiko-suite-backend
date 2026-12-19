package legregister

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/domain"
)

func serve(t *testing.T, code int, body string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/permits/p-1" {
			t.Errorf("path %s", r.URL.Path)
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
}

func TestPermitFacts(t *testing.T) {
	srv := serve(t, 200, `{"permit_id":"p-1","legal_entity_id":"e-1","jurisdiction_id":"GB","permit_type":"TRADE","status":"ACTIVE","expires_on":"2027-03-31","row_version":4}`)
	defer srv.Close()
	f, err := NewHTTP(srv.URL, zap.NewNop()).GetPermitFacts(context.Background(), "p-1")
	if err != nil || f.PermitVersion != 4 || f.ExpiryDate != "2027-03-31" || f.Jurisdiction != "GB" || f.Status != "ACTIVE" {
		t.Fatalf("%v %+v", err, f)
	}
	for code, want := range map[int]error{404: domain.ErrPermitNotFound, 403: domain.ErrAuthorizationDenied, 500: ErrRegisterUnavailable} {
		s := serve(t, code, `{}`)
		_, err := NewHTTP(s.URL, zap.NewNop()).GetPermitFacts(context.Background(), "p-1")
		s.Close()
		if !errors.Is(err, want) {
			t.Errorf("%d: %v", code, err)
		}
	}
	if _, err := NewHTTP("", zap.NewNop()).GetPermitFacts(context.Background(), "p-1"); !errors.Is(err, domain.ErrPermitFactsNotConfigured) {
		t.Fatalf("unconfigured: %v", err)
	}
}
