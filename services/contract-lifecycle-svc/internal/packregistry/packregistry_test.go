package packregistry

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeRegistry struct {
	version  map[string]interface{} // nil: 404
	certBody map[string]interface{} // nil: 404
	status   int                    // forced status for the version route when non-zero
}

func (f *fakeRegistry) serve() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(code int, v interface{}) {
			w.WriteHeader(code)
			if v != nil {
				_ = json.NewEncoder(w).Encode(v)
			}
		}
		switch {
		case r.URL.Path == "/v1/packs/jur.gb.core/versions/2026.1/certification":
			if f.certBody == nil {
				write(404, nil)
				return
			}
			write(200, f.certBody)
		case r.URL.Path == "/v1/packs/jur.gb.core/versions/2026.1":
			if f.status != 0 {
				write(f.status, nil)
				return
			}
			if f.version == nil {
				write(404, nil)
				return
			}
			write(200, f.version)
		default:
			write(404, nil)
		}
	}))
}

func good() *fakeRegistry {
	return &fakeRegistry{
		version: map[string]interface{}{"pack_ref": "jur.gb.core", "version": "2026.1", "status": "CERTIFIED", "effective_from": "2026-01-01", "effective_to": nil,
			"manifest": map[string]interface{}{"jurisdiction_ids": []string{"GB", "FR"}}},
		certBody: map[string]interface{}{"verification": map[string]interface{}{"verified": true}},
	}
}

var req = Request{TenantID: "t", PrincipalID: "p", PackID: "jur.gb.core", PackVersion: "2026.1", Jurisdiction: "gb", EffectiveFrom: "2026-06-01"}

func verify(t *testing.T, f *fakeRegistry, mutate func(*Request)) Result {
	t.Helper()
	srv := f.serve()
	defer srv.Close()
	r := req
	if mutate != nil {
		mutate(&r)
	}
	return New(srv.URL).Verify(context.Background(), r)
}

func TestNotConfiguredRefuses(t *testing.T) {
	v := New("  ")
	if _, ok := v.(NotConfiguredVerifier); !ok {
		t.Fatalf("%T", v)
	}
	r := v.Verify(context.Background(), req)
	if r.OK() || r.Status != NotConfigured || r.Code() != CodeNotConfigured {
		t.Fatalf("%+v", r)
	}
}

func TestVerified(t *testing.T) {
	if r := verify(t, good(), nil); !r.OK() || r.PackState != "CERTIFIED" {
		t.Fatalf("%+v", r)
	}
	// RELEASED is approved too, and an effective_to after the constraint date still covers it.
	f := good()
	f.version["status"], f.version["effective_to"] = "RELEASED", "2027-01-01"
	if r := verify(t, f, nil); !r.OK() {
		t.Fatalf("%+v", r)
	}
}

func TestEveryUnmetConditionRefuses(t *testing.T) {
	cases := map[string]struct {
		f      func() *fakeRegistry
		mutate func(*Request)
		want   Status
	}{
		"unknown pack":        {func() *fakeRegistry { return &fakeRegistry{} }, nil, NotFound},
		"draft pack":          {func() *fakeRegistry { f := good(); f.version["status"] = "DRAFT"; return f }, nil, NotApproved},
		"withdrawn pack":      {func() *fakeRegistry { f := good(); f.version["status"] = "WITHDRAWN"; return f }, nil, NotApproved},
		"no certification":    {func() *fakeRegistry { f := good(); f.certBody = nil; return f }, nil, NotApproved},
		"signature fails":     {func() *fakeRegistry { f := good(); f.certBody = map[string]interface{}{"verification": map[string]interface{}{"verified": false}}; return f }, nil, NotApproved},
		"version differs":     {func() *fakeRegistry { f := good(); f.version["version"] = "2026.2"; return f }, nil, VersionMismatch},
		"id differs":          {func() *fakeRegistry { f := good(); f.version["pack_ref"] = "jur.us.core"; return f }, nil, VersionMismatch},
		"before effective":    {good, func(r *Request) { r.EffectiveFrom = "2025-12-31" }, NotEffective},
		"after effective_to":  {func() *fakeRegistry { f := good(); f.version["effective_to"] = "2026-03-01"; return f }, nil, NotEffective},
		"no effective date":   {good, func(r *Request) { r.EffectiveFrom = "" }, NotEffective},
		"jurisdiction absent": {good, func(r *Request) { r.Jurisdiction = "DE" }, NotApplicable},
		"wildcard":            {good, func(r *Request) { r.Jurisdiction = "*" }, NotApplicable},
		"server error":        {func() *fakeRegistry { f := good(); f.status = 500; return f }, nil, Unavailable},
		"forbidden":           {func() *fakeRegistry { f := good(); f.status = 403; return f }, nil, Unavailable},
		"no pack id":          {good, func(r *Request) { r.PackID = "" }, NotFound},
	}
	for name, c := range cases {
		r := verify(t, c.f(), c.mutate)
		if r.OK() || r.Status != c.want || r.Reason == "" {
			t.Errorf("%s: %+v want %s", name, r, c.want)
		}
	}
	// An unreachable registry is Unavailable, never accepted.
	srv := good().serve()
	url := srv.URL
	srv.Close()
	if r := New(url).Verify(context.Background(), req); r.Status != Unavailable || r.Code() != CodeUnavailable || r.OK() {
		t.Fatalf("%+v", r)
	}
	// A garbled body is Unavailable.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("not json")) }))
	defer bad.Close()
	if r := New(bad.URL).Verify(context.Background(), req); r.Status != Unavailable {
		t.Fatalf("%+v", r)
	}
	if !strings.Contains((Result{Status: NotFound}).Code(), "pack_not_verified") {
		t.Fatal("code")
	}
}
