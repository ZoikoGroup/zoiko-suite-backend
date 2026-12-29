package accountregistry_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/bank-reconciliation-svc/internal/accountregistry"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

const acct = "6f1d2a3b-0000-4000-8000-000000000001"

func serve(t *testing.T, status int, body string) (*httptest.Server, *http.Request) {
	t.Helper()
	var seen http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = *r
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func TestGetBankAccount_ReturnsOwnerAsTheCaller(t *testing.T) {
	srv, seen := serve(t, 200, `{"bank_account_id":"`+acct+`","tenant_id":"t1","legal_entity_id":"le-a","account_status":"ACTIVE"}`)
	a, err := accountregistry.NewHTTPRegistry(srv.URL).GetBankAccount(context.Background(), "t1", "p1", acct, "c1")
	if err != nil || a.LegalEntityID != "le-a" {
		t.Fatalf("got %+v, %v", a, err)
	}
	if seen.URL.Path != "/v1/treasury/accounts/"+acct || seen.Header.Get("X-Principal-Id") != "p1" || seen.Header.Get("X-Tenant-Id") != "t1" {
		t.Fatalf("request %s principal=%q tenant=%q", seen.URL.Path, seen.Header.Get("X-Principal-Id"), seen.Header.Get("X-Tenant-Id"))
	}
}

func TestGetBankAccount_FailsClosed(t *testing.T) {
	cases := map[string]struct {
		status int
		body   string
		want   error
	}{
		"unknown account":      {404, ``, domain.ErrBankAccountUnknown},
		"principal refused":    {403, ``, domain.ErrAccountRegistryForbidden},
		"treasury down":        {503, ``, domain.ErrAccountRegistryUnavailable},
		"unreadable":           {200, `{`, domain.ErrAccountRegistryUnavailable},
		"answer for another":   {200, `{"bank_account_id":"other","tenant_id":"t1","legal_entity_id":"le-a"}`, domain.ErrAccountRegistryUnavailable},
		"answer, other tenant": {200, `{"bank_account_id":"` + acct + `","tenant_id":"t2","legal_entity_id":"le-a"}`, domain.ErrAccountRegistryUnavailable},
		"answer with no owner": {200, `{"bank_account_id":"` + acct + `","tenant_id":"t1","legal_entity_id":""}`, domain.ErrAccountRegistryUnavailable},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			srv, _ := serve(t, c.status, c.body)
			_, err := accountregistry.NewHTTPRegistry(srv.URL).GetBankAccount(context.Background(), "t1", "p1", acct, "")
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
		})
	}
	if _, err := accountregistry.NewHTTPRegistry("http://127.0.0.1:1").GetBankAccount(context.Background(), "t1", "p1", acct, ""); !errors.Is(err, domain.ErrAccountRegistryUnavailable) {
		t.Fatalf("unreachable: %v", err)
	}
	if _, err := accountregistry.NewHTTPRegistry("http://x").GetBankAccount(context.Background(), "t1", "", acct, ""); !errors.Is(err, domain.ErrAccountRegistryUnavailable) {
		t.Fatalf("no principal must fail closed before calling: %v", err)
	}
}
