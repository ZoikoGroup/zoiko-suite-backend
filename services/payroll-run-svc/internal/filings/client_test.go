package filings

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestForRun_QueriesBySourceAndDropsForeignRows(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		_, _ = w.Write([]byte(`{"filing_requirements":[
			{"filing_id":"f1","legal_entity_id":"le1","status":"SUBMITTED","source_type":"PAYROLL_RUN","source_ref":"run-1"},
			{"filing_id":"f2","legal_entity_id":"le2","status":"CONFIRMED","source_type":"PAYROLL_RUN","source_ref":"run-1"},
			{"filing_id":"f3","legal_entity_id":"le1","status":"CONFIRMED","source_type":"PAYROLL_RUN","source_ref":"run-9"}],"total":3}`))
	}))
	defer srv.Close()
	fs, err := NewClient(srv.URL, nil).ForRun(context.Background(), "t1", "viewer", "le1", "run-1")
	if err != nil || len(fs) != 1 || fs[0].FilingID != "f1" {
		t.Fatalf("got %v %+v", err, fs)
	}
	q := got.URL.Query()
	if got.URL.Path != "/v1/filing-tracker/requirements" || q.Get("source_type") != "PAYROLL_RUN" || q.Get("source_ref") != "run-1" || q.Get("legal_entity_id") != "le1" {
		t.Fatalf("query: %s", got.URL)
	}
	if got.Header.Get("X-Principal-Id") != "viewer" || got.Header.Get("X-Tenant-Id") != "t1" || got.Header.Get("X-Legal-Entity-Id") != "le1" {
		t.Fatalf("headers: %v", got.Header)
	}
}

func TestForRun_FailsClosed(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		want   error
	}{
		{http.StatusForbidden, `{"error":"no"}`, ErrForbidden},
		{http.StatusInternalServerError, `{}`, ErrUnavailable},
		{http.StatusOK, `{"total":0}`, ErrUnavailable}, // a body without the list is not "no filings"
		{http.StatusOK, `not json`, ErrUnavailable},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		}))
		_, err := NewClient(srv.URL, nil).ForRun(context.Background(), "t1", "p", "le1", "run-1")
		srv.Close()
		if !errors.Is(err, c.want) {
			t.Errorf("%d %s: got %v, want %v", c.status, c.body, err, c.want)
		}
	}
	if _, err := NewClient("http://127.0.0.1:1", nil).ForRun(context.Background(), "t1", "p", "le1", "run-1"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unreachable: %v", err)
	}
}
