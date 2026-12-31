package jurisdiction_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/jurisdiction"
)

const evaluatedBody = `{"decision_id":"dec-7","replayed":false,"licence":{"outcome":"LICENCE_EVALUATED",
 "resolution":{"outcome":"RESOLVED","explanation":["rule won"],"pack":{"pack_ref":"gb","version":"1.2.0","pack_version_id":"pv-1"},
  "rule":{"rule_id":"r-9","content_digest":"sha256:abc"}},
 "licence":{"outcome":"LICENCE_EVALUATED","status":"RENEWAL_WINDOW","issue_date":"2026-04-01","valid_until":"2027-03-31",
  "renewal_window_opens":"2026-12-31","grace_ends_on":"2027-04-30","days_to_expiry":103,"evidence_required":["licence_copy"],"explanation":["term 12 months"]}}}`

func fake(t *testing.T, status int, body string, seen *http.Request) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			*seen = *r
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

func req() jurisdiction.LicenceRequest {
	return jurisdiction.LicenceRequest{Jurisdiction: "GB", LicenceCode: "TRADE", IssueDate: "2026-04-01", AsOf: "2026-09-18"}
}

func TestEvaluateLicence_ParsesTheAnswerWithItsProvenance(t *testing.T) {
	var seen http.Request
	srv := fake(t, 200, evaluatedBody, &seen)
	defer srv.Close()
	a, err := jurisdiction.NewHTTPLicenceEvaluator(srv.URL, zap.NewNop()).EvaluateLicence(context.Background(), req(), "k-1")
	if err != nil {
		t.Fatal(err)
	}
	if seen.Method != http.MethodPost || seen.URL.Path != "/v1/licences:evaluate" || seen.Header.Get("Idempotency-Key") != "k-1" {
		t.Fatalf("wrong upstream call: %s %s key=%q", seen.Method, seen.URL.Path, seen.Header.Get("Idempotency-Key"))
	}
	if a.DecisionID != "dec-7" || a.Outcome != domain.LicenceOutcomeEvaluated || a.Status != "RENEWAL_WINDOW" || a.ValidUntil != "2027-03-31" ||
		a.RenewalWindowOpens != "2026-12-31" || a.GraceEndsOn != "2027-04-30" || a.DaysToExpiry == nil || *a.DaysToExpiry != 103 {
		t.Fatalf("answer: %+v", a)
	}
	if a.PackRef != "gb" || a.PackVersionID != "pv-1" || a.RuleID != "r-9" || a.RuleContentDigest != "sha256:abc" || len(a.Raw) == 0 {
		t.Fatalf("provenance: %+v", a)
	}
}

func TestEvaluateLicence_NoRuleAndRefusalsAreAnswersNotErrors(t *testing.T) {
	srv := fake(t, 200, `{"decision_id":"dec-8","licence":{"outcome":"NO_RULE","resolution":{"outcome":"NO_RULE","explanation":["none"]}}}`, nil)
	defer srv.Close()
	a, err := jurisdiction.NewHTTPLicenceEvaluator(srv.URL, zap.NewNop()).EvaluateLicence(context.Background(), req(), "k")
	if err != nil || a.Outcome != "NO_RULE" || a.ValidUntil != "" {
		t.Fatalf("NO_RULE: %+v %v", a, err)
	}
	srv2 := fake(t, 422, `{"decision_id":"dec-9","licence":{"outcome":"LICENCE_TERM_EXCEEDED","licence":{"outcome":"LICENCE_TERM_EXCEEDED","explanation":["too long"]}}}`, nil)
	defer srv2.Close()
	a, err = jurisdiction.NewHTTPLicenceEvaluator(srv2.URL, zap.NewNop()).EvaluateLicence(context.Background(), req(), "k")
	if err != nil || a.Outcome != "LICENCE_TERM_EXCEEDED" {
		t.Fatalf("refusal: %+v %v", a, err)
	}
}

func TestEvaluateLicence_FailsClosed(t *testing.T) {
	cases := map[string]struct {
		status int
		body   string
		want   error
	}{
		"forbidden":      {403, `{}`, domain.ErrAuthorizationDenied},
		"bad facts":      {400, `{"error":"x"}`, domain.ErrInvalidField},
		"pack unverfied": {503, `{"error":"pack_unverified"}`, domain.ErrRulePackNotCertified},
		"outage":         {503, `{}`, domain.ErrJurisdictionServiceUnavailable},
		"server error":   {500, `{}`, domain.ErrJurisdictionServiceUnavailable},
		"garbage":        {200, `not json`, domain.ErrJurisdictionServiceUnavailable},
		"empty answer":   {200, `{}`, domain.ErrJurisdictionServiceUnavailable},
		"idem conflict":  {409, `{"error":"idempotency_conflict"}`, domain.ErrConflict},
	}
	for name, c := range cases {
		srv := fake(t, c.status, c.body, nil)
		_, err := jurisdiction.NewHTTPLicenceEvaluator(srv.URL, zap.NewNop()).EvaluateLicence(context.Background(), req(), "k")
		srv.Close()
		if !errors.Is(err, c.want) {
			t.Errorf("%s: expected %v, got %v", name, c.want, err)
		}
	}
	// pack_unverified is also an outage-class refusal
	srv := fake(t, 503, `{"error":"pack_unverified"}`, nil)
	defer srv.Close()
	_, err := jurisdiction.NewHTTPLicenceEvaluator(srv.URL, zap.NewNop()).EvaluateLicence(context.Background(), req(), "k")
	if !errors.Is(err, domain.ErrJurisdictionServiceUnavailable) {
		t.Fatalf("pack_unverified must fail closed: %v", err)
	}
}

func TestEvaluateLicence_UnreachableAndUnconfigured(t *testing.T) {
	srv := fake(t, 200, evaluatedBody, nil)
	url := srv.URL
	srv.Close()
	if _, err := jurisdiction.NewHTTPLicenceEvaluator(url, zap.NewNop()).EvaluateLicence(context.Background(), req(), "k"); !errors.Is(err, domain.ErrJurisdictionServiceUnavailable) {
		t.Fatalf("unreachable must fail closed: %v", err)
	}
	if _, err := jurisdiction.NewHTTPLicenceEvaluator("", zap.NewNop()).EvaluateLicence(context.Background(), req(), "k"); !errors.Is(err, domain.ErrLicenceEvaluatorNotConfigured) {
		t.Fatalf("no URL is NOT_CONFIGURED: %v", err)
	}
}
