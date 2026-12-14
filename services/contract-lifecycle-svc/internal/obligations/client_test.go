package obligations

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRollup_ParsesContractsAndSendsIdentity(t *testing.T) {
	var gotTenant, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTenant, gotQuery = r.Header.Get("X-Tenant-Id"), r.URL.RawQuery
		_, _ = w.Write([]byte(`{"rollup":[
			{"source_type":"CONTRACT","source_id":"c1","total":3,"open":2,"overdue":1,"next_due_date":"2027-01-05","highest_open_risk":"HIGH"},
			{"source_type":"CLAUSE","source_id":"cl9","total":1,"open":1,"overdue":0}],"total":2}`))
	}))
	defer srv.Close()

	got, err := NewClient(srv.URL).Rollup(context.Background(), "t1", "p1", []string{"c1", "c2"})
	if err != nil {
		t.Fatal(err)
	}
	if gotTenant != "t1" || !strings.Contains(gotQuery, "source_type=CONTRACT") || !strings.Contains(gotQuery, "source_ids=c1%2Cc2") {
		t.Fatalf("unexpected request: tenant=%q query=%q", gotTenant, gotQuery)
	}
	if len(got) != 1 || got["c1"].Overdue != 1 || got["c1"].HighestOpenRisk != "HIGH" {
		t.Fatalf("expected only the CONTRACT row, got %+v", got)
	}
	if _, ok := got["c2"]; ok {
		t.Fatal("a contract with no obligations must be absent, not zero")
	}
}

func TestRollup_ErrorsAreUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer srv.Close()
	if _, err := NewClient(srv.URL).Rollup(context.Background(), "t", "p", []string{"c1"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable, got %v", err)
	}
	if _, err := NewClient("http://127.0.0.1:1").Rollup(context.Background(), "t", "p", []string{"c1"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("an unreachable service must be ErrUnavailable, got %v", err)
	}
}

func TestRollup_EmptyAndOversizedInput(t *testing.T) {
	c := NewClient("http://127.0.0.1:1")
	if got, err := c.Rollup(context.Background(), "t", "p", nil); err != nil || len(got) != 0 {
		t.Fatalf("no ids must be an empty answer with no call, got %v %v", got, err)
	}
	ids := make([]string, MaxContractIDs+1)
	if _, err := c.Rollup(context.Background(), "t", "p", ids); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expected refusal above the bound, got %v", err)
	}
}
