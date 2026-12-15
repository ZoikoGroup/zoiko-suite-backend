package contractref

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/purchase-order-svc/internal/domain"
)

func serve(t *testing.T, status int, body string) (*HTTPClient, *http.Request) {
	t.Helper()
	var seen http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = *r.Clone(context.Background())
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	c := NewHTTPClient(srv.URL, zap.NewNop())
	return c, &seen
}

func TestGetInForce_Outcomes(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		want   error
	}{
		"effective":    {200, `{"contract_id":"ctr-1","tenant_id":"t1","legal_entity_id":"le1","status":"EFFECTIVE"}`, nil},
		"executed":     {200, `{"contract_id":"ctr-1","tenant_id":"t1","legal_entity_id":"le1","status":"EXECUTED"}`, nil},
		"draft":        {200, `{"contract_id":"ctr-1","tenant_id":"t1","legal_entity_id":"le1","status":"DRAFT"}`, domain.ErrContractNotInForce},
		"expired":      {200, `{"contract_id":"ctr-1","tenant_id":"t1","legal_entity_id":"le1","status":"EXPIRED"}`, domain.ErrContractNotInForce},
		"other entity": {200, `{"contract_id":"ctr-1","tenant_id":"t1","legal_entity_id":"le2","status":"EFFECTIVE"}`, domain.ErrContractMismatch},
		"other tenant": {200, `{"contract_id":"ctr-1","tenant_id":"t2","legal_entity_id":"le1","status":"EFFECTIVE"}`, domain.ErrContractMismatch},
		"empty body":   {200, `{}`, domain.ErrContractNotFound},
		"404":          {404, `{}`, domain.ErrContractNotFound},
		"500":          {500, `boom`, domain.ErrContractServiceUnavailable},
		"unparseable":  {200, `not json`, domain.ErrContractServiceUnavailable},
		"unauthorised": {401, `{}`, domain.ErrContractServiceUnavailable},
	} {
		c, _ := serve(t, tc.status, tc.body)
		_, err := c.GetInForce(context.Background(), "t1", "maker", "le1", "ctr-1")
		if !errors.Is(err, tc.want) && !(tc.want == nil && err == nil) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
	}
}

func TestGetInForce_SendsCallerIdentityAndEscapesID(t *testing.T) {
	c, seen := serve(t, 200, `{"contract_id":"a/b","tenant_id":"t1","legal_entity_id":"le1","status":"EFFECTIVE"}`)
	if _, err := c.GetInForce(context.Background(), "t1", "maker", "le1", "a/b"); err != nil {
		t.Fatal(err)
	}
	if got := seen.Header.Get("X-Principal-Id"); got != "maker" {
		t.Errorf("principal header = %q", got)
	}
	if seen.Header.Get("X-Tenant-Id") != "t1" || seen.Header.Get("X-Legal-Entity-Id") != "le1" {
		t.Errorf("tenant/entity headers missing: %v", seen.Header)
	}
	if seen.URL.EscapedPath() != "/v1/contracts/a%2Fb" {
		t.Errorf("id must be path-escaped, got %s", seen.URL.EscapedPath())
	}
}

func TestGetInForce_Unreachable_FailsClosed(t *testing.T) {
	c := NewHTTPClient("http://127.0.0.1:1", zap.NewNop())
	if _, err := c.GetInForce(context.Background(), "t1", "maker", "le1", "ctr-1"); !errors.Is(err, domain.ErrContractServiceUnavailable) {
		t.Fatalf("err = %v, want ErrContractServiceUnavailable", err)
	}
}
