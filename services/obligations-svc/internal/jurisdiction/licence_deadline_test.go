package jurisdiction

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/domain"
)

func deadlineServer(t *testing.T, status int, body string, seen *string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			*seen = r.Method + " " + r.URL.Path
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

func TestDeadlineRules_TodaysAnswerHasNoDirectionSoItCannotCertify(t *testing.T) {
	// the shape obligation-calculations:calculate answers today: no direction, magnitude, regime, citation or approver
	body := `{"decision_id":"dec-1","calculation":{"outcome":"DUE_DATE_CALCULATED","pack":{"pack_ref":"gb","version":"1.0.0"},
	  "calculation":{"outcome":"DUE_DATE_CALCULATED","obligation_rule_id":"r-1","rule_version":2,"content_digest":"sha256:abc","due_date":"2027-04-30",
	  "timezone":"Europe/London","calendar_code":"gb-eng","calendar_version":3,"business_day_adjustment":"NEXT"}}}`
	var seen string
	srv := deadlineServer(t, 200, body, &seen)
	defer srv.Close()
	res, err := NewHTTPDeadlineRules(srv.URL, zap.NewNop()).ResolveDeadlineRule(context.Background(), DeadlineRuleRequest{Jurisdiction: "GB", ObligationCode: "X", AnchorDate: "2027-03-31"})
	if err != nil || seen != "POST /v1/obligation-calculations:calculate" {
		t.Fatalf("%v %s", err, seen)
	}
	if res.Status != domain.ResolutionResolved || res.RuleID != "r-1" || res.RuleVersion != "2" || res.RuleHash != "sha256:abc" || res.Direction != "" || res.Magnitude != nil || res.UpstreamDueDate != "" {
		t.Fatalf("mapping: %+v", res)
	}
}

func TestDeadlineRules_ExtensionFieldsPlugIn(t *testing.T) {
	body := `{"decision_id":"dec-1","calculation":{"outcome":"DUE_DATE_CALCULATED","pack":{"pack_ref":"gb","version":"1.0.0"},
	  "calculation":{"outcome":"DUE_DATE_CALCULATED","obligation_rule_id":"r-1","rule_version":2,"content_digest":"sha256:abc","due_date":"2027-04-30",
	  "regime":"GB-TRADE","direction":"BEFORE","offset_magnitude":90,"offset_unit":"DAYS","anchor_kind":"PERMIT_EXPIRY","anchor_precision":"DATE",
	  "cutoff_time":"17:00","effective_date":"2025-01-01","source_citation":"s.14","approver":"counsel-7","rule_hash":"sha256:explicit"}}}`
	srv := deadlineServer(t, 200, body, nil)
	defer srv.Close()
	res, _ := NewHTTPDeadlineRules(srv.URL, zap.NewNop()).ResolveDeadlineRule(context.Background(), DeadlineRuleRequest{Jurisdiction: "GB", ObligationCode: "X", AnchorDate: "2027-03-31"})
	if res.Direction != "BEFORE" || res.Magnitude == nil || *res.Magnitude != 90 || res.Unit != "DAYS" || res.RuleHash != "sha256:explicit" || res.Approver != "counsel-7" ||
		res.UpstreamDueDate != "" || res.Regime != "GB-TRADE" || res.Jurisdiction != "GB" {
		t.Fatalf("mapping: %+v", res)
	}
}

func TestDeadlineRules_OutcomesAndOutages(t *testing.T) {
	status := map[string]struct {
		code int
		body string
		want string
	}{
		"no rule":      {200, `{"calculation":{"outcome":"NO_OBLIGATION_RULE"}}`, domain.ResolutionNoRule},
		"unsupported":  {422, `{"calculation":{"outcome":"UNSUPPORTED_JURISDICTION"}}`, domain.ResolutionUnsupported},
		"ambiguous":    {409, `{"calculation":{"outcome":"AMBIGUOUS"}}`, domain.ResolutionAmbiguous},
		"no calendar":  {409, `{"calculation":{"outcome":"NO_CALENDAR"}}`, domain.ResolutionNoCalendar},
		"invalid":      {422, `{"calculation":{"outcome":"INVALID_FACTS"}}`, domain.ResolutionInvalidFacts},
		"bad request":  {400, `{"error":"x"}`, domain.ResolutionInvalidFacts},
		"pack":         {503, `{"title":"pack_unverified"}`, domain.ResolutionPackNotCertfied},
		"unknown kind": {200, `{"calculation":{"outcome":"SOMETHING_NEW"}}`, domain.ResolutionAmbiguous},
	}
	for name, c := range status {
		srv := deadlineServer(t, c.code, c.body, nil)
		res, err := NewHTTPDeadlineRules(srv.URL, zap.NewNop()).ResolveDeadlineRule(context.Background(), DeadlineRuleRequest{Jurisdiction: "GB", ObligationCode: "X"})
		srv.Close()
		if err != nil || res.Status != c.want {
			t.Errorf("%s: %v %+v", name, err, res)
		}
	}
	for name, code := range map[string]int{"500": 500, "502": 502, "503 plain": 503} {
		srv := deadlineServer(t, code, `oops`, nil)
		_, err := NewHTTPDeadlineRules(srv.URL, zap.NewNop()).ResolveDeadlineRule(context.Background(), DeadlineRuleRequest{Jurisdiction: "GB", ObligationCode: "X"})
		srv.Close()
		if !errors.Is(err, domain.ErrJurisdictionServiceUnavailable) {
			t.Errorf("%s must fail closed as an outage: %v", name, err)
		}
	}
	srv := deadlineServer(t, 403, `{}`, nil)
	defer srv.Close()
	if _, err := NewHTTPDeadlineRules(srv.URL, zap.NewNop()).ResolveDeadlineRule(context.Background(), DeadlineRuleRequest{}); !errors.Is(err, domain.ErrAuthorizationDenied) {
		t.Fatalf("403: %v", err)
	}
	if _, err := NewHTTPDeadlineRules("", zap.NewNop()).ResolveDeadlineRule(context.Background(), DeadlineRuleRequest{}); !errors.Is(err, domain.ErrRuleResolverNotConfigured) {
		t.Fatalf("unconfigured: %v", err)
	}
}

func TestDeadlineRules_CalendarVersion(t *testing.T) {
	var seen string
	srv := deadlineServer(t, 200, `{"calendar_code":"gb-eng","version":3,"status":"PUBLISHED","timezone":"Europe/London","weekend_days":[0,6],"cutoff_time":"17:00",
	  "content_digest":"sha256:c","holidays":[{"date":"2026-12-26","observed_date":"2026-12-28"},{"date":"2026-12-25"}]}`, &seen)
	defer srv.Close()
	c, err := NewHTTPDeadlineRules(srv.URL, zap.NewNop()).GetCalendarVersion(context.Background(), "gb-eng", 3)
	if err != nil || seen != "GET /v1/calendars/gb-eng/versions/3" || c.Status != "PUBLISHED" || c.CutoffTime != "17:00" || len(c.Holidays) != 2 || c.Holidays[0] != "2026-12-28" || c.Holidays[1] != "2026-12-25" {
		t.Fatalf("%v %s %+v", err, seen, c)
	}
	nf := deadlineServer(t, 404, `{}`, nil)
	defer nf.Close()
	if _, err := NewHTTPDeadlineRules(nf.URL, zap.NewNop()).GetCalendarVersion(context.Background(), "x", 1); !errors.Is(err, domain.ErrCalendarNotFound) {
		t.Fatalf("404: %v", err)
	}
}
