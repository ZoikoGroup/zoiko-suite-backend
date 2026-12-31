//go:build integration

// File name starts with a_ on purpose: migration_converge_integration_test.go leaves the schema altered for every test that runs
// after it, and this suite needs calendars. Rule resolution (CTO directive Q8): POST /v1/obligation-rules:resolve against a real database. All names,
// authorities, citations, calendars and dates are synthetic test data.
package registryit_test

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"zoiko.io/jurisdiction-rules-svc/internal/domain"
)

const resolveAsOf = "2026-09-18T10:00:00Z"

type resolveRig struct {
	e       *env
	f       *fixture
	regime  string
	cited   string // a reviewed source WITH an official identifier
	interp  string
	calCode string
}

// newResolveRig builds a jurisdiction, regime, a cited source (official identifier), an approved interpretation and a
// calendar (published unless draft is set).
func newResolveRig(t *testing.T, draft bool) *resolveRig {
	t.Helper()
	e := newEnv()
	f := newFixture(t, e)
	rg := &resolveRig{e: e, f: f, calCode: "syn-cal-" + strings.ToLower(uuid.NewString()[:6])}
	code, r := e.do("POST", "/v1/admin/regimes", "author", map[string]any{"regime_code": "SYN-TRADE", "regime_name": "Synthetic trade regime"})
	require.Contains(t, []int{200, 201}, code, "%v", r)
	rg.regime = r["regime_id"].(string)
	body := sourceBody(f.jur.JurisdictionID)
	body["authority"], body["title"], body["official_identifier"] = "SYN Authority", "Synthetic Licensing Act s.14", "SYN-LIC-14"
	code, r = e.do("POST", "/v1/admin/sources", "author", body)
	mustStatus(t, 201, code, r)
	rg.cited = r["source_id"].(string)
	code, r = e.do("POST", "/v1/admin/sources/"+rg.cited+"/review", "reviewer", nil)
	mustStatus(t, 200, code, r)
	code, r = e.do("POST", "/v1/admin/interpretations", "author", map[string]any{"jurisdiction_id": f.jur.JurisdictionID, "regime_id": rg.regime,
		"subject": "s", "decision": "d", "rationale": "r", "source_ids": []string{rg.cited}})
	mustStatus(t, 201, code, r)
	rg.interp = r["interpretation_id"].(string)
	code, r = e.do("POST", "/v1/admin/interpretations/"+rg.interp+"/approve", "approver", nil)
	mustStatus(t, 200, code, r)

	code, r = e.do("POST", "/v1/admin/calendars", "cal-author", map[string]any{"calendar_code": rg.calCode, "jurisdiction_id": f.jur.JurisdictionID, "authority": "SYN Authority"})
	mustStatus(t, 201, code, r)
	code, r = e.do("POST", "/v1/admin/calendars/"+rg.calCode+"/versions", "cal-author", map[string]any{"effective_from": "2026-01-01", "timezone": "Europe/London",
		"weekend_days": []int{0, 6}}) // no holidays: migration_converge_integration_test leaves regulatory_holidays without observed_rule for later tests
	mustStatus(t, 201, code, r)
	code, r = e.do("PUT", "/v1/admin/calendars/"+rg.calCode+"/versions/1/sources", "cal-author", map[string]any{"source_ids": []string{rg.cited}})
	mustStatus(t, 200, code, r)
	if !draft {
		code, r = e.do("POST", "/v1/admin/calendars/"+rg.calCode+"/versions/1/publish", "cal-publisher", nil)
		mustStatus(t, 200, code, r)
	}
	return rg
}

func (rg *resolveRig) spec() map[string]any {
	return map[string]any{"anchor_kind": "EXPIRY_DATE", "direction": "BEFORE", "magnitude": 90, "unit": "CALENDAR_DAY", "inclusion": "EXCLUSIVE",
		"month_end_behaviour": "CLAMP_TO_LAST_DAY", "calendar_id": rg.calCode, "calendar_version": 1, "adjustment_direction": "PREVIOUS_BUSINESS_DAY",
		"timezone": "Europe/London", "cutoff_time": "17:00"}
}

// rule drafts a v2 rule; precision "" leaves it unstated. sources is the provenance source list; publish publishes it.
func (rg *resolveRig) rule(t *testing.T, code, precision, from string, sources []string, publish bool) string {
	t.Helper()
	body := map[string]any{"jurisdiction_id": rg.f.jur.JurisdictionID, "obligation_code": code, "name": "Synthetic licence renewal", "effective_from": from, "deadline_spec": rg.spec()}
	if precision != "" {
		body["anchor_precision"] = precision
	}
	c, r := rg.e.do("POST", "/v1/admin/obligation-rules", "obl-author", body)
	mustStatus(t, 201, c, r)
	id := r["obligation_rule_id"].(string)
	c, r = rg.e.do("PUT", "/v1/admin/obligation-rules/"+id+"/provenance", "obl-author", map[string]any{"regime_id": rg.regime, "interpretation_id": rg.interp, "source_ids": sources})
	mustStatus(t, 200, c, r)
	if publish {
		c, r = rg.e.do("POST", "/v1/admin/obligation-rules/"+id+"/publish", "obl-publisher", nil)
		mustStatus(t, 200, c, r)
	}
	return id
}

func (rg *resolveRig) resolve(code string, asOf string) (int, map[string]any) {
	return rg.e.do("POST", "/v1/obligation-rules:resolve", "caller", map[string]any{"jurisdiction": rg.f.jur.JurisdictionCode, "obligation_code": code, "as_of": asOf})
}

// normalize replaces members whose value differs per run (ids, digests, timestamps, generated codes) so a real answer can
// be compared with a shared fixture member for member.
func normalize(m map[string]any, jurisdiction, calendar string) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		out[k] = v
	}
	if out["jurisdiction"] == jurisdiction {
		out["jurisdiction"] = "ZZ-SYN"
	}
	if rule, ok := out["rule"].(map[string]any); ok {
		rr := map[string]any{}
		for k, v := range rule {
			rr[k] = v
		}
		for _, k := range []string{"rule_id", "content_hash", "calendar_digest", "approved_at", "interpretation_approved_at"} {
			if _, ok := rr[k]; ok {
				rr[k] = "<" + k + ">"
			}
		}
		if rr["calendar_id"] == calendar {
			rr["calendar_id"] = "syn-licence-cal"
		}
		out["rule"] = rr
	}
	return out
}

// assertMatchesFixture compares a real answer with a shared fixture after normalizing the members that differ per run.
func assertMatchesFixture(t *testing.T, name string, real map[string]any, rg *resolveRig, obligationCode string) {
	t.Helper()
	fx := loadFixture(t, name)
	fx["obligation_code"] = obligationCode
	assert.Equal(t, normalize(fx, "ZZ-SYN", "syn-licence-cal"), normalize(real, rg.f.jur.JurisdictionCode, rg.calCode))
}

func loadFixture(t *testing.T, name string) map[string]any {
	t.Helper()
	b, err := os.ReadFile("../../testdata/rule-resolution/" + name)
	require.NoError(t, err)
	// the fixture is the contract: it must decode strictly into the response type (no member the service does not serve)
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var typed domain.RuleResolutionResult
	require.NoError(t, dec.Decode(&typed), "fixture %s no longer matches the response type", name)
	var m map[string]any
	require.NoError(t, json.Unmarshal(b, &m))
	return m
}

func TestRuleResolution_ResolvedMatchesSharedFixtureAndIsDeterministic(t *testing.T) {
	rg := newResolveRig(t, false)
	var before int
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM obligation_rules`).Scan(&before))

	// a draft is never served
	draftID := rg.rule(t, "SYN_LICENCE_RENEWAL", "DATE", "2026-01-01", []string{rg.cited}, false)
	code, r := rg.resolve("SYN_LICENCE_RENEWAL", resolveAsOf)
	mustStatus(t, 200, code, r)
	assert.Equal(t, "NOT_CHECKED", r["status"])
	assert.Equal(t, "NO_RULE", r["reason"])
	assert.Nil(t, r["rule"])

	c, pr := rg.e.do("POST", "/v1/admin/obligation-rules/"+draftID+"/publish", "obl-publisher", nil)
	mustStatus(t, 200, c, pr)
	code, r = rg.resolve("SYN_LICENCE_RENEWAL", resolveAsOf)
	mustStatus(t, 200, code, r)
	require.Equal(t, "RESOLVED", r["status"], "%v", r)
	assertMatchesFixture(t, "resolved.json", r, rg, "SYN_LICENCE_RENEWAL")
	rule := r["rule"].(map[string]any)
	assert.Equal(t, draftID, rule["rule_id"])
	assert.Regexp(t, `^sha256:[0-9a-f]{64}$`, rule["content_hash"])
	assert.Nil(t, r["pack"], "a v2 rule is not in any pack")

	// deterministic: the same question, the same answer
	code, again := rg.resolve("SYN_LICENCE_RENEWAL", resolveAsOf)
	mustStatus(t, 200, code, again)
	assert.Equal(t, r, again)

	// before the rule takes effect there is none; and nothing was persisted by any of this
	code, r = rg.resolve("SYN_LICENCE_RENEWAL", "2025-12-31T23:59:59Z")
	mustStatus(t, 200, code, r)
	assert.Equal(t, "NO_RULE", r["reason"])
	var after int
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM obligation_rules`).Scan(&after))
	assert.Equal(t, before+1, after, "resolving must write nothing")

	// the authorization action is the existing one
	assert.True(t, rg.e.auth.pairs["obligation_calculation.calculate"], "%v", rg.e.auth.pairs)

	// request validation
	for name, body := range map[string]map[string]any{
		"no as_of":  {"jurisdiction": rg.f.jur.JurisdictionCode, "obligation_code": "X"},
		"bad as_of": {"jurisdiction": rg.f.jur.JurisdictionCode, "obligation_code": "X", "as_of": "yesterday"},
		"no code":   {"jurisdiction": rg.f.jur.JurisdictionCode, "as_of": resolveAsOf},
		"extra":     {"jurisdiction": rg.f.jur.JurisdictionCode, "obligation_code": "X", "as_of": resolveAsOf, "tenant": "t"},
	} {
		code, r := rg.e.do("POST", "/v1/obligation-rules:resolve", "caller", body)
		assert.Equal(t, 400, code, "%s: %v", name, r)
	}
	rg.e.auth.deny = "obligation_calculation.calculate"
	code, r = rg.resolve("SYN_LICENCE_RENEWAL", resolveAsOf)
	assert.Equal(t, 403, code, "%v", r)
	rg.e.auth.deny = ""
	code, r = rg.e.do("POST", "/v1/obligation-rules:resolve", "caller", map[string]any{"jurisdiction": "NO-SUCH-CODE", "obligation_code": "X", "as_of": resolveAsOf})
	mustStatus(t, 200, code, r)
	assert.Equal(t, "UNSUPPORTED_JURISDICTION", r["reason"])
}

func TestRuleResolution_MissingProvenanceAndCalendarAreNotConfigured(t *testing.T) {
	rg := newResolveRig(t, false)

	// anchor precision never stated
	rg.rule(t, "SYN_NO_PRECISION", "", "2026-01-01", []string{rg.cited}, true)
	code, r := rg.resolve("SYN_NO_PRECISION", resolveAsOf)
	mustStatus(t, 200, code, r)
	assert.Equal(t, "NOT_CONFIGURED", r["status"])
	assert.Equal(t, "PROVENANCE_INCOMPLETE", r["reason"])
	assert.Equal(t, []any{"anchor_precision"}, r["missing_fields"])
	assertMatchesFixture(t, "not_configured.json", r, rg, "SYN_NO_PRECISION")
	assert.NotContains(t, r["rule"], "anchor_precision", "a missing member is absent, never defaulted")

	// the cited source carries no official identifier (the fixture source never had one)
	rg.rule(t, "SYN_NO_CITATION", "DATE", "2026-01-01", []string{rg.f.sourceID}, true)
	code, r = rg.resolve("SYN_NO_CITATION", resolveAsOf)
	mustStatus(t, 200, code, r)
	assert.Equal(t, "NOT_CONFIGURED", r["status"])
	assert.Equal(t, []any{"source_citation"}, r["missing_fields"])

	// an anchor precision outside DATE/DATETIME is refused at authoring; so is one on a legacy rule
	c, rr := rg.e.do("POST", "/v1/admin/obligation-rules", "obl-author", map[string]any{"jurisdiction_id": rg.f.jur.JurisdictionID, "obligation_code": "SYN_BAD_PREC",
		"name": "x", "effective_from": "2026-01-01", "deadline_spec": rg.spec(), "anchor_precision": "HOUR"})
	assert.Equal(t, 400, c, "%v", rr)
	c, rr = rg.e.do("POST", "/v1/admin/obligation-rules", "obl-author", map[string]any{"jurisdiction_id": rg.f.jur.JurisdictionID, "obligation_code": "SYN_V1_PREC",
		"name": "x", "period_basis": "EVENT_DRIVEN", "anchor": "EVENT_DATE", "offset_days": 3, "effective_from": "2026-01-01", "anchor_precision": "DATE"})
	assert.Equal(t, 400, c, "%v", rr)

	// the stored precision is immutable, even while the rule is a draft
	id := rg.rule(t, "SYN_PRECISION_LOCK", "DATE", "2026-01-01", []string{rg.cited}, false)
	_, err := pool.Exec(ctx, `UPDATE obligation_rules SET anchor_precision='DATETIME' WHERE obligation_rule_id::text=$1`, id)
	assert.Error(t, err)
	_, err = pool.Exec(ctx, `UPDATE obligation_rules SET anchor_precision='HOUR' WHERE obligation_rule_id::text=$1`, id)
	assert.Error(t, err)

	// a calendar version that is still a draft
	dr := newResolveRig(t, true)
	dr.rule(t, "SYN_CAL_DRAFT", "DATE", "2026-01-01", []string{dr.cited}, true)
	code, r = dr.resolve("SYN_CAL_DRAFT", resolveAsOf)
	mustStatus(t, 200, code, r)
	assert.Equal(t, "NOT_CONFIGURED", r["status"])
	assert.Equal(t, "CALENDAR_NOT_AVAILABLE", r["reason"])
	assert.Equal(t, []any{"calendar_version"}, r["missing_fields"])
	assert.NotContains(t, r["rule"], "calendar_digest")
}

func TestRuleResolution_LegacyRuleIsExplicitAndNewerRuleShadowsOlder(t *testing.T) {
	rg := newResolveRig(t, false)

	// a legacy (v1) rule alone: an explicit status, identity only, never a v2-looking answer
	c, r := rg.e.do("POST", "/v1/admin/obligation-rules", "obl-author", map[string]any{"jurisdiction_id": rg.f.jur.JurisdictionID, "obligation_code": "SYN_LEGACY_ONLY",
		"name": "Synthetic legacy", "period_basis": "EVENT_DRIVEN", "anchor": "EVENT_DATE", "offset_days": 30, "effective_from": "2026-01-01"})
	mustStatus(t, 201, c, r)
	lid := r["obligation_rule_id"].(string)
	c, r = rg.e.do("PUT", "/v1/admin/obligation-rules/"+lid+"/provenance", "obl-author", map[string]any{"regime_id": rg.regime, "interpretation_id": rg.interp, "source_ids": []string{rg.cited}})
	mustStatus(t, 200, c, r)
	c, r = rg.e.do("POST", "/v1/admin/obligation-rules/"+lid+"/publish", "obl-publisher", nil)
	mustStatus(t, 200, c, r)
	code, r := rg.resolve("SYN_LEGACY_ONLY", resolveAsOf)
	mustStatus(t, 200, code, r)
	assert.Equal(t, "NOT_CHECKED", r["status"])
	assert.Equal(t, "UNSUPPORTED_SCHEMA", r["reason"])
	assert.Equal(t, map[string]any{"rule_id": lid, "rule_version": float64(1), "schema_version": float64(1)}, r["rule"])

	// v2 version 1 from 2026-01-01, v2 version 2 from 2026-06-01: the later one is in force from its date
	v1 := rg.rule(t, "SYN_TWO_VERSIONS", "DATE", "2026-01-01", []string{rg.cited}, true)
	v2 := rg.rule(t, "SYN_TWO_VERSIONS", "DATE", "2026-06-01", []string{rg.cited}, true)
	code, r = rg.resolve("SYN_TWO_VERSIONS", "2026-03-01T00:00:00Z")
	mustStatus(t, 200, code, r)
	assert.Equal(t, v1, r["rule"].(map[string]any)["rule_id"])
	code, r = rg.resolve("SYN_TWO_VERSIONS", resolveAsOf)
	mustStatus(t, 200, code, r)
	assert.Equal(t, v2, r["rule"].(map[string]any)["rule_id"])
	assert.EqualValues(t, 2, r["rule"].(map[string]any)["rule_version"])

	// two rules in force from the same date: ambiguous, never a guess
	rg.rule(t, "SYN_TIE", "DATE", "2026-01-01", []string{rg.cited}, true)
	rg.rule(t, "SYN_TIE", "DATE", "2026-01-01", []string{rg.cited}, true)
	code, r = rg.resolve("SYN_TIE", resolveAsOf)
	mustStatus(t, 200, code, r)
	assert.Equal(t, "AMBIGUOUS", r["status"])
	assert.Nil(t, r["rule"])
}
