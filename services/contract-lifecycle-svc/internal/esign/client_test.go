package esign

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func serve(t *testing.T, code int, body string, seen *http.Request) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			*seen = *r
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return NewClient(srv.URL)
}

func TestContractSignatureStatus_SendsIdentityAndParses(t *testing.T) {
	var seen http.Request
	c := serve(t, 200, `{"contract_id":"ctr-1","completed":true,"envelopes":[{"envelope_id":"e1","status":"SIGNED","evidence_sealed":true,"completed_artifact_hash":"abc"}]}`, &seen)
	st, err := c.ContractSignatureStatus(context.Background(), "t1", "p1", "le-1", "ctr-1")
	if err != nil {
		t.Fatal(err)
	}
	if seen.Header.Get("X-Tenant-Id") != "t1" || seen.Header.Get("X-Principal-Id") != "p1" || seen.URL.Query().Get("legal_entity_id") != "le-1" {
		t.Errorf("identity not sent: %v %v", seen.Header, seen.URL)
	}
	if !st.Completed || st.CompletedEnvelope() == nil || st.CompletedEnvelope().CompletedArtifactHash != "abc" {
		t.Errorf("unexpected: %+v", st)
	}
}

func TestContractSignatureStatus_FailsClosed(t *testing.T) {
	for name, c := range map[string]*Client{
		"403":            serve(t, 403, `{}`, nil),
		"500":            serve(t, 500, `{}`, nil),
		"garbage":        serve(t, 200, `not json`, nil),
		"wrong contract": serve(t, 200, `{"contract_id":"other","completed":true}`, nil),
		"unreachable":    NewClient("http://127.0.0.1:1"),
	} {
		if _, err := c.ContractSignatureStatus(context.Background(), "t", "p", "le", "ctr-1"); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: want ErrUnavailable, got %v", name, err)
		}
	}
}

func TestCompletedEnvelope_NeedsSignedAndSealed(t *testing.T) {
	s := &Status{Envelopes: []Envelope{{Status: "SIGNED"}, {Status: "SENT", EvidenceSealed: true}}}
	if s.CompletedEnvelope() != nil {
		t.Error("SIGNED without evidence, or evidence without SIGNED, is not completion")
	}
}
