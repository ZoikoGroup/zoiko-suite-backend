package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"zoiko.io/esignature-integration-svc/internal/domain"
)

func createSentEnvelope(t *testing.T, srv http.Handler) domain.SignatureEnvelope {
	t.Helper()
	body, _ := json.Marshal(domain.CreateEnvelopeRequest{LegalEntityID: "le-1", Provider: domain.ProviderDocuSign,
		DocumentTitle: "Doc", SignerEmail: "s@example.com", SignerName: "S"})
	req := httptest.NewRequest("POST", "/v1/esignature/envelopes", bytes.NewReader(body))
	req.Header.Set("X-Tenant-ID", "tenant-rv")
	req.Header.Set("X-Principal-Id", "p1")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var env domain.SignatureEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	return env
}

func postStatus(srv http.Handler, id, body, header string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/v1/esignature/envelopes/"+id+"/status", strings.NewReader(body))
	req.Header.Set("X-Tenant-ID", "tenant-rv")
	req.Header.Set("X-Principal-Id", "p1")
	if header != "" {
		req.Header.Set(ExpectedVersionHeader, header)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

func TestExpectedVersion_StatusRoute(t *testing.T) {
	srv, _ := setupTestRouter(t)
	env := createSentEnvelope(t, srv)
	v := env.RowVersion // the create-and-send already bumped it once
	if v < 1 {
		t.Fatalf("created envelope row_version = %d, want >= 1", v)
	}
	vs := func(n int64) string { return strconv.FormatInt(v+n, 10) }
	get := httptest.NewRequest("GET", "/v1/esignature/envelopes/"+env.EnvelopeID, nil)
	get.Header.Set("X-Tenant-ID", "tenant-rv")
	gw := httptest.NewRecorder()
	srv.ServeHTTP(gw, get)
	if !strings.Contains(gw.Body.String(), `"row_version":`+vs(0)) {
		t.Fatalf("GET must return row_version: %s", gw.Body.String())
	}

	// malformed -> 400, nothing changed
	for name, c := range map[string]struct{ body, header string }{
		"zero body":     {`{"status":"DELIVERED","expected_version":0}`, ""},
		"negative body": {`{"status":"DELIVERED","expected_version":-2}`, ""},
		"float body":    {`{"status":"DELIVERED","expected_version":1.5}`, ""},
		"string body":   {`{"status":"DELIVERED","expected_version":"1"}`, ""},
		"zero header":   {`{"status":"DELIVERED"}`, "0"},
		"text header":   {`{"status":"DELIVERED"}`, "abc"},
		"disagreeing":   {`{"status":"DELIVERED","expected_version":1}`, "2"},
	} {
		w := postStatus(srv, env.EnvelopeID, c.body, c.header)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid_expected_version") {
			t.Errorf("%s: want 400 invalid_expected_version, got %d %s", name, w.Code, w.Body.String())
		}
	}

	// mismatch -> 409 version_conflict with the current row_version; nothing changed
	w := postStatus(srv, env.EnvelopeID, `{"status":"DELIVERED","expected_version":`+vs(3)+`}`, "")
	if w.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d %s", w.Code, w.Body.String())
	}
	var conflict map[string]interface{}
	_ = json.Unmarshal(w.Body.Bytes(), &conflict)
	if conflict["error"] != "version_conflict" || conflict["row_version"] != float64(v) {
		t.Fatalf("bad conflict body: %v", conflict)
	}
	w = postStatus(srv, env.EnvelopeID, `{"status":"DELIVERED"}`, vs(8)) // header form
	if w.Code != http.StatusConflict {
		t.Fatalf("header mismatch: want 409, got %d", w.Code)
	}

	// match (body) -> applied, new row_version returned
	w = postStatus(srv, env.EnvelopeID, `{"status":"DELIVERED","expected_version":`+vs(0)+`}`, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"row_version":`+vs(1)) {
		t.Fatalf("match: want 200 row_version 2, got %d %s", w.Code, w.Body.String())
	}
	// match (header)
	w = postStatus(srv, env.EnvelopeID, `{"status":"SIGNED"}`, vs(1))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"row_version":`+vs(2)) {
		t.Fatalf("header match: want 200 row_version 3, got %d %s", w.Code, w.Body.String())
	}
}

func TestExpectedVersion_AbsentIsUnchanged(t *testing.T) {
	srv, _ := setupTestRouter(t)
	env := createSentEnvelope(t, srv)
	w := postStatus(srv, env.EnvelopeID, `{"status":"DELIVERED"}`, "")
	if w.Code != http.StatusOK {
		t.Fatalf("no expected_version must behave as before, got %d %s", w.Code, w.Body.String())
	}
	// an explicit JSON null is treated as absent
	w = postStatus(srv, env.EnvelopeID, `{"status":"SIGNED","expected_version":null}`, "")
	if w.Code != http.StatusOK {
		t.Fatalf("null expected_version: got %d %s", w.Code, w.Body.String())
	}
}
