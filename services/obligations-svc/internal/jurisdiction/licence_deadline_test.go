package jurisdiction

// The fake jurisdiction-rules-svc here serves the SHARED FIXTURES in jurisdiction-rules-svc/testdata/rule-resolution, which that
// service's own integration test compares member for member with its real POST /v1/obligation-rules:resolve answer. A change
// to the real response schema therefore fails a test in one service or the other; it cannot drift silently.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/domain"
)

const fixtureDir = "../../../jurisdiction-rules-svc/testdata/rule-resolution/"

var asOf = time.Date(2026, 9, 18, 10, 0, 0, 0, time.UTC)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(fixtureDir + name)
	if err != nil {
		t.Fatalf("shared fixture %s: %v", name, err)
	}
	return b
}

func deadlineServer(t *testing.T, status int, body string, seen *string, seenBody *[]byte) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			*seen = r.Method + " " + r.URL.Path
		}
		if seenBody != nil {
			buf := new(bytes.Buffer)
			_, _ = buf.ReadFrom(r.Body)
			*seenBody = buf.Bytes()
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

func ask(t *testing.T, srv *httptest.Server) (*domain.RuleResolution, error) {
	t.Helper()
	return NewHTTPDeadlineRules(srv.URL, zap.NewNop()).ResolveDeadlineRule(context.Background(),
		DeadlineRuleRequest{Jurisdiction: "ZZ-SYN", ObligationCode: "SYN_LICENCE_RENEWAL", AsOf: asOf})
}

// The adapter reads exactly the members the real service states: a member added to the fixture that the adapter does not
// declare fails here, so the adapter is updated deliberately.
func TestFixturesDecodeStrictlyIntoTheAdapterWireType(t *testing.T) {
	for _, name := range []string{"resolved.json", "not_configured.json"} {
		dec := json.NewDecoder(bytes.NewReader(fixture(t, name)))
		dec.DisallowUnknownFields()
		var w ruleResolveWire
		if err := dec.Decode(&w); err != nil {
			t.Errorf("%s no longer matches the adapter's view of the contract: %v", name, err)
		}
		if w.Schema != RuleResolutionSchema {
			t.Errorf("%s: schema %q", name, w.Schema)
		}
	}
}

func TestRequestMatchesTheRuleServiceOpenAPI(t *testing.T) {
	spec, err := os.ReadFile("../../../jurisdiction-rules-svc/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	doc := strings.ReplaceAll(string(spec), "\r\n", "\n")
	if !strings.Contains(doc, "\n  /v1/obligation-rules:resolve:\n    post:") {
		t.Fatal("the rule service no longer documents POST /v1/obligation-rules:resolve")
	}
	i := strings.Index(doc, "    RuleResolutionRequest:\n")
	if i < 0 {
		t.Fatal("RuleResolutionRequest schema missing")
	}
	block := doc[i : i+strings.Index(doc[i+10:], "\n    RuleResolution:\n")+10]
	var seen []byte
	srv := deadlineServer(t, 200, string(fixture(t, "resolved.json")), nil, &seen)
	defer srv.Close()
	if _, err := ask(t, srv); err != nil {
		t.Fatal(err)
	}
	var sent map[string]any
	if err := json.Unmarshal(seen, &sent); err != nil {
		t.Fatal(err)
	}
	for k := range sent {
		if !strings.Contains(block, "        "+k+":") {
			t.Errorf("the adapter sends %q, which RuleResolutionRequest does not declare", k)
		}
	}
	for _, k := range []string{"jurisdiction", "obligation_code", "as_of"} {
		if _, ok := sent[k]; !ok {
			t.Errorf("required request member %q not sent", k)
		}
	}
	if sent["as_of"] != "2026-09-18T10:00:00Z" || sent["obligation_code"] != "SYN_LICENCE_RENEWAL" || sent["jurisdiction"] != "ZZ-SYN" {
		t.Errorf("request: %v", sent)
	}
}

func TestResolvedFixtureMapsOneToOne(t *testing.T) {
	var seen string
	srv := deadlineServer(t, 200, string(fixture(t, "resolved.json")), &seen, nil)
	defer srv.Close()
	res, err := ask(t, srv)
	if err != nil || seen != "POST /v1/obligation-rules:resolve" {
		t.Fatalf("%v %s", err, seen)
	}
	mag := 90
	want := domain.RuleResolution{Status: domain.ResolutionResolved, Jurisdiction: "ZZ-SYN", Regime: "SYN-TRADE",
		RuleID: "11111111-1111-4111-8111-111111111111", RuleVersion: "1", RuleHash: "sha256:0000000000000000000000000000000000000000000000000000000000000000",
		AnchorKind: domain.AnchorPermitExpiry, AnchorPrecision: "DATE", Direction: "BEFORE", Magnitude: &mag, Unit: domain.UnitDays, Convention: domain.ConventionPrevious,
		Inclusion: "EXCLUSIVE", MonthEnd: "CLAMP_TO_LAST_DAY", CalendarCode: "syn-licence-cal", CalendarVersion: 1,
		CalendarDigest: "sha256:0000000000000000000000000000000000000000000000000000000000000000", Timezone: "Europe/London", CutoffTime: "17:00",
		EffectiveDate: "2026-01-01", SourceCitation: "SYN Authority, Synthetic Licensing Act s.14 (SYN-LIC-14)", Approver: "obl-publisher", ApprovedAt: "2026-01-05T09:00:00Z"}
	got, _ := json.Marshal(res)
	exp, _ := json.Marshal(want)
	if string(got) != string(exp) {
		t.Fatalf("mapping drifted:\n got  %s\n want %s", got, exp)
	}
	if res.PackRef != "" || res.PackVersion != "" || res.UpstreamDueDate != "" {
		t.Fatalf("nothing is invented: %+v", res)
	}
}

func TestNotConfiguredFixtureNamesTheMissingMember(t *testing.T) {
	srv := deadlineServer(t, 200, string(fixture(t, "not_configured.json")), nil, nil)
	defer srv.Close()
	res, err := ask(t, srv)
	if err != nil || res.Status != domain.ResolutionNotConfigured || len(res.MissingFields) != 1 || res.MissingFields[0] != "anchor_precision" || res.AnchorPrecision != "" {
		t.Fatalf("%v %+v", err, res)
	}
	// and the engine refuses to certify on it, by name
	m := 90
	res.Magnitude = &m
	out := domain.EvaluateLicenceDeadline(domain.DeadlineInputs{Now: asOf, Resolution: res,
		Permit:   &domain.PermitFacts{PermitID: "p", PermitVersion: 1, LegalEntityID: "e", Jurisdiction: "ZZ-SYN", Status: "ACTIVE", ExpiryDate: "2027-03-31"},
		Decision: &domain.ApplicabilityFacts{ApplicabilityDecisionID: "d", Decision: "APPLICABLE", JurisdictionCode: "ZZ-SYN", EntityRef: "e", SourceRuleRef: "SYN_LICENCE_RENEWAL", EffectiveFrom: asOf.AddDate(-1, 0, 0)}})
	if out.Result != domain.DeadlineNotConfigured || out.DueInstant != nil {
		t.Fatalf("%s %+v", out.Result, out.Reasons)
	}
}

func TestEveryAnswerWithoutARuleKeepsItsStatus(t *testing.T) {
	cases := map[string]struct {
		body string
		want string
	}{
		"no rule":            {`{"schema":"obligation-rule-resolution/1","status":"NOT_CHECKED","reason":"NO_RULE","missing_fields":[]}`, domain.ResolutionNoRule},
		"unsupported":        {`{"schema":"obligation-rule-resolution/1","status":"NOT_CHECKED","reason":"UNSUPPORTED_JURISDICTION","missing_fields":[]}`, domain.ResolutionUnsupported},
		"legacy v1":          {`{"schema":"obligation-rule-resolution/1","status":"NOT_CHECKED","reason":"UNSUPPORTED_SCHEMA","missing_fields":[],"rule":{"rule_id":"r","rule_version":1,"schema_version":1}}`, domain.ResolutionUnsupportedSchema},
		"ambiguous":          {`{"schema":"obligation-rule-resolution/1","status":"AMBIGUOUS","reason":"AMBIGUOUS_RULES","missing_fields":[]}`, domain.ResolutionAmbiguous},
		"future reason":      {`{"schema":"obligation-rule-resolution/1","status":"NOT_CHECKED","reason":"SOMETHING_NEW","missing_fields":[]}`, domain.ResolutionNoRule},
		"calendar not ready": {`{"schema":"obligation-rule-resolution/1","status":"NOT_CONFIGURED","reason":"CALENDAR_NOT_AVAILABLE","missing_fields":["calendar_version"],"rule":{"rule_id":"r","rule_version":1,"schema_version":2}}`, domain.ResolutionNotConfigured},
	}
	for name, c := range cases {
		srv := deadlineServer(t, 200, c.body, nil, nil)
		res, err := ask(t, srv)
		srv.Close()
		if err != nil || res.Status != c.want || res.Direction != "" || res.Magnitude != nil {
			t.Errorf("%s: %v %+v", name, err, res)
		}
	}
	// a legacy rule is identity only: nothing v2-looking is copied even if a faulty server sent more
	srv := deadlineServer(t, 200, cases["legacy v1"].body, nil, nil)
	defer srv.Close()
	if res, _ := ask(t, srv); res.RuleID != "" {
		t.Fatalf("a legacy rule must not populate the resolution: %+v", res)
	}
}

func TestOutagesAndRefusalsFailClosed(t *testing.T) {
	for name, c := range map[string]struct {
		code int
		body string
	}{
		"500":             {500, `oops`},
		"503":             {503, `{"code":"store_unavailable"}`},
		"unknown schema":  {200, `{"schema":"obligation-rule-resolution/2","status":"RESOLVED"}`},
		"no schema":       {200, `{"status":"RESOLVED"}`},
		"not json":        {200, `<html>`},
		"unknown status":  {200, `{"schema":"obligation-rule-resolution/1","status":"MAYBE"}`},
		"old calculation": {200, `{"decision_id":"x","calculation":{"outcome":"DUE_DATE_CALCULATED"}}`},
	} {
		srv := deadlineServer(t, c.code, c.body, nil, nil)
		_, err := ask(t, srv)
		srv.Close()
		if !errors.Is(err, domain.ErrJurisdictionServiceUnavailable) {
			t.Errorf("%s must fail closed as an outage: %v", name, err)
		}
	}
	srv := deadlineServer(t, 403, `{}`, nil, nil)
	defer srv.Close()
	if _, err := ask(t, srv); !errors.Is(err, domain.ErrAuthorizationDenied) {
		t.Fatalf("403: %v", err)
	}
	bad := deadlineServer(t, 400, `{"code":"invalid_as_of"}`, nil, nil)
	defer bad.Close()
	if res, err := ask(t, bad); err != nil || res.Status != domain.ResolutionInvalidFacts {
		t.Fatalf("400: %v %+v", err, res)
	}
	if _, err := NewHTTPDeadlineRules("", zap.NewNop()).ResolveDeadlineRule(context.Background(), DeadlineRuleRequest{AsOf: asOf}); !errors.Is(err, domain.ErrRuleResolverNotConfigured) {
		t.Fatalf("unconfigured: %v", err)
	}
	// no instant, no question: the rule service reads no clock
	if _, err := NewHTTPDeadlineRules(srv.URL, zap.NewNop()).ResolveDeadlineRule(context.Background(), DeadlineRuleRequest{Jurisdiction: "ZZ"}); !errors.Is(err, domain.ErrJurisdictionServiceUnavailable) {
		t.Fatalf("no as_of: %v", err)
	}
}

func TestUnitAndConventionVocabularyIsTranslatedOnlyWhereTheMeaningIsTheSame(t *testing.T) {
	for in, want := range map[string]string{"CALENDAR_DAY": "DAYS", "MONTH": "MONTHS", "YEAR": "YEARS", "BUSINESS_DAY": "BUSINESS_DAY", "FORTNIGHT": "FORTNIGHT"} {
		if got := unit(in); got != want {
			t.Errorf("unit %s -> %s, want %s", in, got, want)
		}
	}
	for in, want := range map[string]string{"NONE": "NONE", "NEXT_BUSINESS_DAY": "NEXT", "PREVIOUS_BUSINESS_DAY": "PREVIOUS", "MODIFIED_FOLLOWING": "MODIFIED_FOLLOWING"} {
		if got := convention(in); got != want {
			t.Errorf("convention %s -> %s, want %s", in, got, want)
		}
	}
	if anchorKind("EXPIRY_DATE") != domain.AnchorPermitExpiry || anchorKind("ISSUE_DATE") != "ISSUE_DATE" {
		t.Error("anchor kind")
	}
}

func TestCalendarVersion(t *testing.T) {
	var seen string
	srv := deadlineServer(t, 200, `{"calendar_code":"gb-eng","version":3,"status":"PUBLISHED","timezone":"Europe/London","weekend_days":[0,6],"cutoff_time":"17:00",
	  "content_digest":"sha256:c","holidays":[{"date":"2026-12-26","observed_date":"2026-12-28"},{"date":"2026-12-25"}]}`, &seen, nil)
	defer srv.Close()
	c, err := NewHTTPDeadlineRules(srv.URL, zap.NewNop()).GetCalendarVersion(context.Background(), "gb-eng", 3)
	if err != nil || seen != "GET /v1/calendars/gb-eng/versions/3" || c.Status != "PUBLISHED" || c.CutoffTime != "17:00" || len(c.Holidays) != 2 || c.Holidays[0] != "2026-12-28" || c.Holidays[1] != "2026-12-25" {
		t.Fatalf("%v %s %+v", err, seen, c)
	}
	nf := deadlineServer(t, 404, `{}`, nil, nil)
	defer nf.Close()
	if _, err := NewHTTPDeadlineRules(nf.URL, zap.NewNop()).GetCalendarVersion(context.Background(), "x", 1); !errors.Is(err, domain.ErrCalendarNotFound) {
		t.Fatalf("404: %v", err)
	}
}
