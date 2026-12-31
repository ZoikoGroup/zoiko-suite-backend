package retention

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCreateDraftHold_SendsEnvelopeAndDraftFlag(t *testing.T) {
	var gotBody map[string]interface{}
	var gotHdr http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHdr = r.Header.Clone()
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"legal_hold_id":"hold-1","hold_status":"DRAFT"}`))
	}))
	defer srv.Close()
	id, err := NewClient(srv.URL).CreateDraftHold(context.Background(),
		Caller{TenantID: "t1", PrincipalID: "gc", LegalEntityID: "le-1", CorrelationID: "corr", RequestKey: "hrq-1"},
		DraftHoldRequest{MatterID: "mtr-1", Title: "Acme v Zoiko", ScopeDescription: "emails", Authority: "GC memo"})
	if err != nil || id != "hold-1" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	if gotBody["as_draft"] != true || gotBody["matter_ref"] != "mtr-1" || gotBody["tenant_id"] != "t1" || gotBody["entity_ref"] != "le-1" {
		t.Errorf("body: %v", gotBody)
	}
	for k, want := range map[string]string{"X-Tenant-Id": "t1", "X-Principal-Id": "gc", "Idempotency-Key": "hrq-1", "X-Request-Id": "hrq-1", "X-Correlation-ID": "corr", "X-Legal-Entity-Id": "le-1"} {
		if gotHdr.Get(k) != want {
			t.Errorf("header %s = %q, want %q", k, gotHdr.Get(k), want)
		}
	}
	if gotHdr.Get("X-Operation") == "" || gotHdr.Get("X-Source-Channel") == "" {
		t.Error("write-strict envelope headers missing")
	}
}

func TestClient_FailsClosedOnAnythingUnexpected(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"403":      func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) },
		"500":      func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) },
		"garbage":  func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("<html>")) },
		"empty id": func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{}`)) },
	} {
		srv := httptest.NewServer(h)
		c := NewClient(srv.URL)
		if _, err := c.CreateDraftHold(context.Background(), Caller{TenantID: "t"}, DraftHoldRequest{}); err == nil {
			t.Errorf("%s: create succeeded", name)
		}
		if _, err := c.HoldStatus(context.Background(), Caller{TenantID: "t"}, "h"); err == nil {
			t.Errorf("%s: status read succeeded", name)
		}
		srv.Close()
	}
	if _, err := NewClient("http://127.0.0.1:1").HoldStatus(context.Background(), Caller{}, "h"); err == nil {
		t.Error("unreachable registry did not error")
	}
}

func TestHoldStatus_ReadsLiveStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/legal-holds/h-1" || r.Header.Get("X-Tenant-Id") != "t1" {
			w.WriteHeader(404)
			return
		}
		_, _ = w.Write([]byte(`{"legal_hold_id":"h-1","hold_status":"RELEASED"}`))
	}))
	defer srv.Close()
	st, err := NewClient(srv.URL).HoldStatus(context.Background(), Caller{TenantID: "t1", PrincipalID: "gc"}, "h-1")
	if err != nil || st != "RELEASED" {
		t.Fatalf("%q %v", st, err)
	}
}
