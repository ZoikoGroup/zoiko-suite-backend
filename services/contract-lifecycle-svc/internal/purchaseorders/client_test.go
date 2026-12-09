package purchaseorders

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func serve(t *testing.T, status int, body string, seen *http.Request) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			*seen = *r.Clone(context.Background())
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return NewClient(srv.URL)
}

func TestRollup_MapsEveryContractAndSendsIdentity(t *testing.T) {
	var seen http.Request
	c := serve(t, 200, `{"contracts":{
		"ctr-a":{"contract_id":"ctr-a","issued_orders":2,"pending_orders":1,"lines":4,"lines_fully_received":2,"lines_with_receipt":3,"receipt_status":"PARTIAL","invoice_status":"NOT_STARTED"},
		"ctr-b":{"contract_id":"ctr-b","receipt_status":"NO_ORDERS","invoice_status":"NO_ORDERS"}}}`, &seen)
	got, err := c.Rollup(context.Background(), "t1", "maker", []string{"ctr-a", "ctr-b"})
	if err != nil {
		t.Fatal(err)
	}
	a := got["ctr-a"]
	if !a.Available || a.IssuedOrders != 2 || a.PendingOrders != 1 || a.LinesWithReceipt != 3 || a.ReceiptStatus != "PARTIAL" {
		t.Errorf("ctr-a mapped wrong: %+v", a)
	}
	if b := got["ctr-b"]; !b.Available || b.ReceiptStatus != "NO_ORDERS" {
		t.Errorf("a contract with no order is an answer, not an absence: %+v", b)
	}
	if seen.Header.Get("X-Tenant-Id") != "t1" || seen.Header.Get("X-Principal-Id") != "maker" {
		t.Errorf("identity headers missing: %v", seen.Header)
	}
	if seen.URL.Query().Get("contract_ids") != "ctr-a,ctr-b" {
		t.Errorf("contract_ids = %q", seen.URL.Query().Get("contract_ids"))
	}
}

func TestRollup_IncompleteOrFailedAnswerIsUnavailable(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"missing id": {200, `{"contracts":{}}`},
		"403":        {403, `{}`},
		"500":        {500, `x`},
		"garbage":    {200, `not json`},
	} {
		c := serve(t, tc.status, tc.body, nil)
		if _, err := c.Rollup(context.Background(), "t1", "p", []string{"ctr-a"}); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: err = %v, want ErrUnavailable", name, err)
		}
	}
}

func TestRollup_NoIdsAndTooMany(t *testing.T) {
	c := NewClient("http://127.0.0.1:1")
	if got, err := c.Rollup(context.Background(), "t", "p", nil); err != nil || len(got) != 0 {
		t.Errorf("no ids should be a no-op, got %v %v", got, err)
	}
	ids := make([]string, MaxContractIDs+1)
	if _, err := c.Rollup(context.Background(), "t", "p", ids); !errors.Is(err, ErrUnavailable) {
		t.Errorf("too many ids: err = %v", err)
	}
}
