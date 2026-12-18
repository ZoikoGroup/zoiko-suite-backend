package clauses

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func clauseServer(t *testing.T, risk string, evidenceStatus int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/clauses/cl-1":
			_, _ = w.Write([]byte(`{"status":"ACTIVE","version":3,"body":"text"}`))
		case "/v1/clauses/cl-1/evidence":
			if evidenceStatus != 200 {
				w.WriteHeader(evidenceStatus)
				return
			}
			_, _ = w.Write([]byte(`{"clause":{"clause_id":"cl-1","risk_classification":` + risk + `}}`))
		case "/v1/clauses/gone":
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":"clause not found"}`))
		case "/v1/templates/tpl-1":
			_, _ = w.Write([]byte(`{"template_id":"tpl-1"}`))
		case "/v1/templates/other":
			_, _ = w.Write([]byte(`{"template_id":"someone-else"}`))
		case "/v1/templates/missing":
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":"template not found"}`))
		default:
			w.WriteHeader(404) // a wrong route says nothing about the template
		}
	}))
}

func TestCheck_CopiesRiskOnlyWhenStated(t *testing.T) {
	for name, tc := range map[string]struct {
		risk   string
		status int
		want   string // "" = not copied
	}{
		"high":            {`"HIGH"`, 200, "HIGH"},
		"critical":        {`"CRITICAL"`, 200, "CRITICAL"},
		"no risk":         {`null`, 200, ""},
		"unknown level":   {`"EXTREME"`, 200, ""},
		"evidence 500":    {`"HIGH"`, 500, ""},
		"evidence denied": {`"HIGH"`, 403, ""},
	} {
		srv := clauseServer(t, tc.risk, tc.status)
		snap := NewClient(srv.URL).Check(context.Background(), "t", "p", "cl-1")
		srv.Close()
		if snap.Check != Active || snap.Version == nil || *snap.Version != 3 {
			t.Fatalf("%s: clause state lost: %+v", name, snap)
		}
		switch {
		case tc.want == "" && (snap.Risk != nil || snap.RiskReason == ""):
			t.Errorf("%s: risk must not be invented and must say why: %+v", name, snap)
		case tc.want != "" && (snap.Risk == nil || *snap.Risk != tc.want):
			t.Errorf("%s: risk = %v, want %s", name, snap.Risk, tc.want)
		}
	}
	// Not found: no risk, no reason needed beyond NOT_FOUND.
	srv := clauseServer(t, `"LOW"`, 200)
	defer srv.Close()
	if s := NewClient(srv.URL).Check(context.Background(), "t", "p", "gone"); s.Check != NotFound || s.Risk != nil {
		t.Fatalf("not found: %+v", s)
	}
	// Unset URL: NOT_CHECKED.
	if s := Check(context.Background(), NewClient(""), "t", "p", "cl-1"); s.Check != NotChecked {
		t.Fatalf("unset: %+v", s)
	}
}

func TestCheckTemplate(t *testing.T) {
	srv := clauseServer(t, `null`, 200)
	defer srv.Close()
	c := NewClient(srv.URL)
	for id, want := range map[string]string{
		"tpl-1":   TemplateFound,
		"missing": TemplateNotFound,
		"other":   TemplateUnknown, // a 200 for a different template is not an answer about this one
		"nowhere": TemplateUnknown, // a bare 404 (wrong route, gateway) is not "not found"
	} {
		if got := CheckTemplate(context.Background(), c, "t", "p", id); got != want {
			t.Errorf("%s: %s, want %s", id, got, want)
		}
	}
	if CheckTemplate(context.Background(), NewClient(""), "t", "p", "tpl-1") != TemplateUnknown {
		t.Error("unset URL must be UNKNOWN")
	}
	srv.Close()
	if got := CheckTemplate(context.Background(), c, "t", "p", "tpl-1"); got != TemplateUnknown {
		t.Errorf("unreachable: %s", got)
	}
}
