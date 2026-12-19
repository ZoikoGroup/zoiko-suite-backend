//go:build e2e

package handler_test

// END-TO-END: the real jurisdiction-rules-svc rule resolution (CTO directive Q8) against the real obligations-svc licence
// deadline handler, engine and HTTP adapter. No logic of either service is mocked.
//
// HOW THE TWO MODULES MEET. obligations-svc and jurisdiction-rules-svc are separate Go modules and the latter's packages are all
// internal/, so this module cannot import its handler or store. Instead the test BUILDS and RUNS the real jurisdiction-rules-svc
// HTTP server from its own module (jurisdiction-rules-svc/internal/registryit/e2eserver: the production routes, unit of work,
// §4 envelope middleware in strict mode, its store on Postgres; only the authorization decision is stubbed to permit) and talks
// to it over its public HTTP surface, exactly as production does: it publishes a synthetic calendar, rule and provenance through
// the admin API, then drives obligations-svc's real handler with the real adapter pointed at that server. What stays faked is
// only what is not under test: the LEG-10 permits register and the in-memory evaluation store.
//
// Run:
//
//	E2E_JUR_DSN="host=127.0.0.1 port=... dbname=<a database containing 'test'> user=... password=... sslmode=disable" \
//	  go test -tags e2e -count=1 -run RuleResolutionE2E ./internal/handler/
//
// The jurisdiction database must be EMPTY: the server applies all of its migrations to it. All data below is synthetic.

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/domain"
	svcenvelope "zoiko.io/obligations-svc/internal/envelope"
	"zoiko.io/obligations-svc/internal/handler"
	"zoiko.io/obligations-svc/internal/jurisdiction"
	svcmiddleware "zoiko.io/obligations-svc/internal/middleware"
)

const e2eTenant = "11111111-2222-4333-8444-555555555555"

type jurServer struct {
	t    *testing.T
	base string
}

// startJurisdictionServer builds and starts the real jurisdiction-rules-svc server and waits until it serves.
func startJurisdictionServer(t *testing.T) *jurServer {
	t.Helper()
	dsn := os.Getenv("E2E_JUR_DSN")
	if dsn == "" {
		t.Skip("E2E_JUR_DSN not set: this test needs an empty throwaway Postgres database for jurisdiction-rules-svc")
	}
	wd, _ := os.Getwd()
	modDir, err := filepath.Abs(filepath.Join(wd, "..", "..", "..", "jurisdiction-rules-svc"))
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(t.TempDir(), "e2eserver.exe")
	build := exec.Command("go", "build", "-tags", "integration", "-o", exe, "./internal/registryit/e2eserver")
	build.Dir = modDir
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the real jurisdiction-rules-svc server: %v\n%s", err, out)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), "E2E_JUR_DSN="+dsn, "E2E_MIGRATE=1", "E2E_ADDR=127.0.0.1:0")
	stdout, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }) // only the process this test started
	line := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "LISTENING ") {
				line <- strings.TrimPrefix(sc.Text(), "LISTENING ")
				break
			}
		}
		_, _ = io.Copy(io.Discard, stdout)
	}()
	select {
	case base := <-line:
		return &jurServer{t: t, base: base}
	case <-time.After(120 * time.Second):
		t.Fatal("the jurisdiction-rules-svc server did not start (migrations failed?)")
	}
	return nil
}

// call performs one request with the full §4 envelope the real server demands in strict mode.
func (s *jurServer) call(method, path, principal string, body any) (int, map[string]any) {
	s.t.Helper()
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, s.base+path, rdr)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", e2eTenant)
	req.Header.Set("X-Principal-Id", principal)
	req.Header.Set("X-Request-Id", uuid.NewString())
	req.Header.Set("X-Correlation-ID", uuid.NewString())
	req.Header.Set("X-Source-Channel", "api")
	if method != http.MethodGet {
		req.Header.Set("Idempotency-Key", uuid.NewString())
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func (s *jurServer) must(want int, method, path, principal string, body any) map[string]any {
	s.t.Helper()
	code, out := s.call(method, path, principal, body)
	if code != want {
		s.t.Fatalf("%s %s: %d (want %d): %v", method, path, code, want, out)
	}
	return out
}

type e2eWorld struct {
	s            *jurServer
	jurisdID     string
	regimeID     string
	cited        string // reviewed source with an official identifier
	uncited      string // reviewed source without one
	interpID     string
	publishedCal string
	draftCal     string
}

func sourceFor(s *jurServer, jurID, authority, title, identifier string) string {
	body := map[string]any{"jurisdiction_id": jurID, "authority": authority, "source_type": "STATUTE", "authority_level": "BINDING_LAW", "title": title,
		"location": "https://example.invalid/" + uuid.NewString(), "published_on": "2020-01-01", "effective_on": "2020-01-01"}
	sum := sha256.Sum256([]byte(uuid.NewString()))
	body["snapshot_hash"] = "sha256:" + hex.EncodeToString(sum[:])
	if identifier != "" {
		body["official_identifier"] = identifier
	}
	id := s.must(201, "POST", "/v1/admin/sources", "e2e-author", body)["source_id"].(string)
	s.must(200, "POST", "/v1/admin/sources/"+id+"/review", "e2e-reviewer", nil)
	return id
}

func newWorld(t *testing.T) *e2eWorld {
	s := startJurisdictionServer(t)
	w := &e2eWorld{s: s}
	w.jurisdID = s.must(201, "POST", "/v1/admin/jurisdictions", "e2e-author", map[string]any{"jurisdiction_code": "ZZ", "jurisdiction_name": "Synthetic Jurisdiction",
		"jurisdiction_type": "COUNTRY", "authority_type": "FEDERAL", "effective_from": "2020-01-01T00:00:00Z"})["jurisdiction_id"].(string)
	w.regimeID = s.must(201, "POST", "/v1/admin/regimes", "e2e-author", map[string]any{"regime_code": "SYN-TRADE", "regime_name": "Synthetic trade regime"})["regime_id"].(string)
	w.cited = sourceFor(s, w.jurisdID, "SYN Authority", "Synthetic Licensing Act s.14", "SYN-LIC-14")
	w.uncited = sourceFor(s, w.jurisdID, "SYN Authority", "Synthetic Notice", "")
	w.interpID = s.must(201, "POST", "/v1/admin/interpretations", "e2e-author", map[string]any{"jurisdiction_id": w.jurisdID, "regime_id": w.regimeID,
		"subject": "licence renewal", "decision": "renew 90 days before expiry", "rationale": "synthetic", "source_ids": []string{w.cited}})["interpretation_id"].(string)
	s.must(200, "POST", "/v1/admin/interpretations/"+w.interpID+"/approve", "e2e-approver", nil)
	w.publishedCal = w.calendar("syn-pub-cal", true)
	w.draftCal = w.calendar("syn-draft-cal", false)
	return w
}

// calendar drafts version 1 of a Europe/London calendar with one synthetic holiday (2026-12-31) and publishes it when asked.
func (w *e2eWorld) calendar(code string, publish bool) string {
	s := w.s
	s.must(201, "POST", "/v1/admin/calendars", "cal-author", map[string]any{"calendar_code": code, "jurisdiction_id": w.jurisdID, "authority": "SYN Authority"})
	s.must(201, "POST", "/v1/admin/calendars/"+code+"/versions", "cal-author", map[string]any{"effective_from": "2026-01-01", "timezone": "Europe/London",
		"weekend_days": []int{0, 6}, "holidays": []map[string]string{{"date": "2026-12-31", "name": "SYNTHETIC HOLIDAY"}}})
	s.must(200, "PUT", "/v1/admin/calendars/"+code+"/versions/1/sources", "cal-author", map[string]any{"source_ids": []string{w.cited}})
	if publish {
		s.must(200, "POST", "/v1/admin/calendars/"+code+"/versions/1/publish", "cal-publisher", nil)
	}
	return code
}

// rule drafts, gives provenance to and publishes a v2 rule BEFORE 90 CALENDAR_DAY, EXCLUSIVE, previous business day, 17:00 London.
func (w *e2eWorld) rule(code, calendar, precision string, sources []string, mod func(map[string]any)) {
	spec := map[string]any{"anchor_kind": "EXPIRY_DATE", "direction": "BEFORE", "magnitude": 90, "unit": "CALENDAR_DAY", "inclusion": "EXCLUSIVE",
		"month_end_behaviour": "CLAMP_TO_LAST_DAY", "calendar_id": calendar, "calendar_version": 1, "adjustment_direction": "PREVIOUS_BUSINESS_DAY",
		"timezone": "Europe/London", "cutoff_time": "17:00"}
	if mod != nil {
		mod(spec)
	}
	body := map[string]any{"jurisdiction_id": w.jurisdID, "obligation_code": code, "name": "Synthetic licence renewal", "effective_from": "2026-01-01", "deadline_spec": spec}
	if precision != "" {
		body["anchor_precision"] = precision
	}
	id := w.s.must(201, "POST", "/v1/admin/obligation-rules", "obl-author", body)["obligation_rule_id"].(string)
	w.s.must(200, "PUT", "/v1/admin/obligation-rules/"+id+"/provenance", "obl-author", map[string]any{"regime_id": w.regimeID, "interpretation_id": w.interpID, "source_ids": sources})
	w.s.must(200, "POST", "/v1/admin/obligation-rules/"+id+"/publish", "obl-publisher", nil)
}

func TestRuleResolutionE2E_RealJurisdictionServiceAndRealDeadlineEngine(t *testing.T) {
	w := newWorld(t)
	now := time.Date(2026, 9, 18, 10, 0, 0, 0, time.UTC)

	// published, fully-provenanced rule: the happy path
	w.rule("SYN_LICENCE_RENEWAL", w.publishedCal, "DATE", []string{w.cited}, nil)
	// the same rule but the author never stated the anchor precision
	w.rule("SYN_NO_PRECISION", w.publishedCal, "", []string{w.cited}, nil)
	// the only cited source has no official identifier, so there is no checkable citation
	w.rule("SYN_NO_CITATION", w.publishedCal, "DATE", []string{w.uncited}, nil)
	// pins a calendar version that is still a draft
	w.rule("SYN_DRAFT_CALENDAR", w.draftCal, "DATE", []string{w.cited}, nil)
	// counted in business days, which the licence engine does not do
	w.rule("SYN_BUSINESS_DAYS", w.publishedCal, "DATE", []string{w.cited}, func(s map[string]any) { s["unit"] = "BUSINESS_DAY" })
	// a legacy (v1) rule
	legacy := w.s.must(201, "POST", "/v1/admin/obligation-rules", "obl-author", map[string]any{"jurisdiction_id": w.jurisdID, "obligation_code": "SYN_LEGACY",
		"name": "Synthetic legacy", "period_basis": "EVENT_DRIVEN", "anchor": "EVENT_DATE", "offset_days": 30, "effective_from": "2026-01-01"})["obligation_rule_id"].(string)
	w.s.must(200, "PUT", "/v1/admin/obligation-rules/"+legacy+"/provenance", "obl-author", map[string]any{"regime_id": w.regimeID, "interpretation_id": w.interpID, "source_ids": []string{w.cited}})
	w.s.must(200, "POST", "/v1/admin/obligation-rules/"+legacy+"/publish", "obl-publisher", nil)

	// ── obligations-svc: the real handler, engine and HTTP adapter ───────────
	rig := newDeadlineRig(t)
	adapter := jurisdiction.NewHTTPDeadlineRules(w.s.base, zap.NewNop())
	permits := &fakePermits{facts: &domain.PermitFacts{PermitID: dlPermit, PermitVersion: 4, LegalEntityID: licEntity, Jurisdiction: "ZZ", Status: "ACTIVE", ExpiryDate: "2027-03-31"}}
	mem := &memDeadlineStore{facts: &domain.ApplicabilityFacts{ApplicabilityDecisionID: dlDecision, Decision: "APPLICABLE", JurisdictionCode: "ZZ", EntityRef: licEntity,
		EffectiveFrom: now.AddDate(-1, 0, 0)}}
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	r.Use(svcenvelope.MiddlewareWithMode(svcenvelope.ServicePolicy(), svcenvelope.ModeStrict, nil))
	h := handler.New(&stubStore{}, &stubValidator{}, rig.authz, zap.NewNop())
	h.WithLicenceDeadlines(mem, permits, adapter, adapter, func() time.Time { return now })
	handler.RegisterRoutes(r, h)

	evaluate := func(ruleRef string) (int, domain.LicenceDeadlineEvaluation, string) {
		t.Helper()
		mem.facts.SourceRuleRef = ruleRef
		mem.rows, mem.keys = nil, nil // a fresh permit chain per scenario
		req := httptest.NewRequest(http.MethodPost, "/v1/licence-deadline-evaluations", bytes.NewBufferString(dlBody("")))
		for k, v := range map[string]string{"Content-Type": "application/json", "X-Tenant-Id": e2eTenant, "X-Principal-Id": "obligations-user",
			"X-Request-Id": uuid.NewString(), "X-Correlation-ID": uuid.NewString(), "X-Source-Channel": "api", "X-Legal-Entity-Id": licEntity,
			"Idempotency-Key": "e2e-" + ruleRef + "-" + uuid.NewString()} {
			req.Header.Set(k, v)
		}
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		var got domain.LicenceDeadlineEvaluation
		_ = json.Unmarshal(rr.Body.Bytes(), &got)
		return rr.Code, got, rr.Body.String()
	}
	reasonFor := func(e domain.LicenceDeadlineEvaluation, field string) bool {
		for _, g := range e.Reasons {
			if g.Field == field {
				return true
			}
		}
		return false
	}

	// 1. CERTIFIED, with the exact instant: 2027-03-31 minus 90 days is Thursday 2026-12-31, a synthetic holiday, so the previous
	//    business day is Wednesday 2026-12-30; 17:00 London (GMT in winter) is 17:00Z.
	code, got, body := evaluate("SYN_LICENCE_RENEWAL")
	if code != http.StatusCreated || got.Result != "CERTIFIED" || !got.Certified || got.DueInstant == nil || got.DueInstant.UTC().Format(time.RFC3339) != "2026-12-30T17:00:00Z" {
		t.Fatalf("expected CERTIFIED at 2026-12-30T17:00:00Z, got %d %s", code, body)
	}
	if got.CalculationReceipt == nil || got.CalculationReceipt.BaseDate != "2026-12-31" || len(got.Adjustments) != 1 || got.Adjustments[0].To != "2026-12-30" {
		t.Fatalf("calculation: %s", body)
	}
	res := got.Resolution
	if res == nil || res.Regime != "SYN-TRADE" || res.Approver != "obl-publisher" || res.SourceCitation != "SYN Authority, Synthetic Licensing Act s.14 (SYN-LIC-14)" ||
		res.AnchorPrecision != "DATE" || res.Direction != "BEFORE" || res.Magnitude == nil || *res.Magnitude != 90 || res.Unit != "DAYS" || res.Convention != "PREVIOUS" ||
		res.CalendarCode != w.publishedCal || res.CalendarVersion != 1 || !strings.HasPrefix(res.CalendarDigest, "sha256:") || res.Timezone != "Europe/London" ||
		res.CutoffTime != "17:00" || res.EffectiveDate != "2026-01-01" || res.PackRef != "" || res.RuleVersion != "1" || got.RuleHash == nil || !strings.HasPrefix(*got.RuleHash, "sha256:") {
		t.Fatalf("resolution as recorded: %s", body)
	}
	// the rule hash is the one the rule service states, read directly from its public surface
	direct := w.s.must(200, "POST", "/v1/obligation-rules:resolve", "obligations-user", map[string]any{"jurisdiction": "ZZ", "obligation_code": "SYN_LICENCE_RENEWAL", "as_of": now.Format(time.RFC3339Nano)})
	if direct["status"] != "RESOLVED" || direct["rule"].(map[string]any)["content_hash"] != *got.RuleHash || direct["rule"].(map[string]any)["rule_id"] != res.RuleID {
		t.Fatalf("rule service says %v, obligations recorded %s", direct, *got.RuleHash)
	}
	// determinism: asking again gives the same certified instant and the same rule hash
	code, again, _ := evaluate("SYN_LICENCE_RENEWAL")
	if code != http.StatusCreated || again.DueInstant == nil || !again.DueInstant.Equal(*got.DueInstant) || *again.RuleHash != *got.RuleHash {
		t.Fatalf("not deterministic: %d %+v", code, again)
	}

	// 2. every missing member of the stored provenance: NOT_CONFIGURED, and NO instant
	for name, c := range map[string]struct{ ref, field string }{
		"anchor precision never stated":     {"SYN_NO_PRECISION", "anchor_precision"},
		"source has no official identifier": {"SYN_NO_CITATION", "source_citation"},
		"pinned calendar is a draft":        {"SYN_DRAFT_CALENDAR", "calendar_version"},
	} {
		code, e, body := evaluate(c.ref)
		if code != http.StatusCreated || e.Result != "NOT_CONFIGURED" || e.Certified || e.DueInstant != nil || e.CalculationReceipt != nil || !reasonFor(e, c.field) || e.ActionRequired == nil {
			t.Errorf("%s: expected NOT_CONFIGURED naming %s with no clock, got %d %s", name, c.field, code, body)
		}
	}

	// 3. a rule this engine cannot count is refused by name, never approximated
	if code, e, body := evaluate("SYN_BUSINESS_DAYS"); code != http.StatusCreated || e.Result != "NOT_CONFIGURED" || e.DueInstant != nil || !reasonFor(e, "unit") {
		t.Errorf("business-day rule: %d %s", code, body)
	}

	// 4. nothing certified to check against: NOT_CHECKED
	if code, e, body := evaluate("SYN_UNKNOWN_RULE"); code != http.StatusCreated || e.Result != "NOT_CHECKED" || e.DueInstant != nil {
		t.Errorf("no rule: %d %s", code, body)
	}
	if code, e, body := evaluate("SYN_LEGACY"); code != http.StatusCreated || e.Result != "NOT_CHECKED" || e.DueInstant != nil || len(e.Reasons) == 0 || e.Reasons[0].Code != domain.GapRuleSchemaUnsupported {
		t.Errorf("legacy rule: %d %s", code, body)
	}
}
