package boardresolutions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
)

func TestNilClientIsNotConfigured(t *testing.T) {
	if c := NewClient("  "); c != nil {
		t.Fatal("unset URL must give a nil client")
	}
	v := Verify(context.Background(), NewClient(""), "t", "le", "res-1", time.Now())
	if v.Result != domain.BoardResolutionNotConfigured {
		t.Fatalf("%+v", v)
	}
}

func serve(t *testing.T, status int, body string, seen *http.Header) *Client {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			*seen = r.Header.Clone()
		}
		if r.URL.Path != "/v1/resolutions/res-1" {
			t.Errorf("path %s", r.URL.Path)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.Close)
	return NewClient(s.URL)
}

const okBody = `{"resolution_id":"res-1","tenant_id":"t","legal_entity_id":"le","status":"EXECUTED","row_version":4,
"lifecycle":{"text_version":1,"content_digest":"d","effective_state":"EFFECTIVE","execution_vault_id":"v-1"}}`

func TestVerifyOverHTTP(t *testing.T) {
	var h http.Header
	c := serve(t, 200, okBody, &h)
	v := Verify(WithPrincipal(context.Background(), "p-1"), c, "t", "le", "res-1", time.Now())
	if v.Result != domain.BoardResolutionVerified || v.RowVersion == nil || *v.RowVersion != 4 || v.ScopeCheck != "NOT_CHECKED" {
		t.Fatalf("%+v", v)
	}
	if h.Get("X-Tenant-Id") != "t" || h.Get("X-Principal-Id") != "p-1" {
		t.Fatalf("identity headers not forwarded: %v", h)
	}
}

// Q19 (decided 29 Dec 2026): the check refuses a superseded resolution and consults no separate revocation state.
// Supersession is read from superseded_by or status SUPERSEDED; an empty superseded_by is not supersession.
func TestVerifySupersededResolution(t *testing.T) {
	const tail = `"tenant_id":"t","legal_entity_id":"le","row_version":4,
"lifecycle":{"text_version":1,"content_digest":"d","effective_state":"EFFECTIVE","execution_vault_id":"v-1"}}`
	for _, tc := range []struct {
		name       string
		body       string
		wantResult string
		wantReason string
		wantBy     string
	}{
		{"superseded_by set", `{"resolution_id":"res-1","status":"EXECUTED","superseded_by":"res-2",` + tail, domain.BoardResolutionUnverified, "resolution_superseded", "res-2"},
		{"status superseded", `{"resolution_id":"res-1","status":"SUPERSEDED",` + tail, domain.BoardResolutionUnverified, "resolution_superseded", ""},
		{"empty superseded_by is not supersession", `{"resolution_id":"res-1","status":"EXECUTED","superseded_by":"",` + tail, domain.BoardResolutionVerified, "", ""},
		{"null superseded_by is not supersession", `{"resolution_id":"res-1","status":"EXECUTED","superseded_by":null,` + tail, domain.BoardResolutionVerified, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := Verify(context.Background(), serve(t, 200, tc.body, nil), "t", "le", "res-1", time.Now())
			if v.Result != tc.wantResult {
				t.Fatalf("result %s, want %s: %+v", v.Result, tc.wantResult, v)
			}
			if tc.wantReason != "" && (len(v.Reasons) != 1 || v.Reasons[0] != tc.wantReason) {
				t.Fatalf("reasons %v, want [%s]", v.Reasons, tc.wantReason)
			}
			if v.SupersededBy != tc.wantBy {
				t.Fatalf("superseded_by %q, want %q", v.SupersededBy, tc.wantBy)
			}
		})
	}
}

func TestVerifyErrorsAreNeverVerified(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"404", 404, `{}`, domain.BoardResolutionUnverified},
		{"500", 500, `x`, domain.BoardResolutionNotConnected},
		{"403", 403, `{}`, domain.BoardResolutionNotConnected},
		{"garbage", 200, `not json`, domain.BoardResolutionNotConnected},
		{"wrong resolution", 200, `{"resolution_id":"res-9","tenant_id":"t","legal_entity_id":"le","status":"EXECUTED","lifecycle":{"effective_state":"EFFECTIVE","execution_vault_id":"v"}}`, domain.BoardResolutionUnverified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := Verify(context.Background(), serve(t, tc.status, tc.body, nil), "t", "le", "res-1", time.Now())
			if v.Result != tc.want {
				t.Fatalf("%+v", v)
			}
		})
	}
	dead := httptest.NewServer(http.NotFoundHandler())
	url := dead.URL
	dead.Close()
	if v := Verify(context.Background(), NewClient(url), "t", "le", "res-1", time.Now()); v.Result != domain.BoardResolutionNotConnected {
		t.Fatalf("%+v", v)
	}
}
