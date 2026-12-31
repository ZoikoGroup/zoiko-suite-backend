//go:build integration

// Deadline rule schema v2 (CTO directive Q7, ADR-0001), end to end against a
// real database: authoring with explicit direction and non-negative magnitude,
// the database backstops, evaluation with a calculation receipt, NOT_CONFIGURED
// with no date, and legacy (v1) rules left exactly as they were.
// All names, calendars and dates are synthetic test data.
package registryit_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func v2SpecBody(calCode string, mod func(map[string]any)) map[string]any {
	s := map[string]any{
		"anchor_kind": "EVENT_DATE", "direction": "AFTER", "magnitude": 1, "unit": "CALENDAR_DAY", "inclusion": "EXCLUSIVE",
		"month_end_behaviour": "CLAMP_TO_LAST_DAY", "calendar_id": calCode, "calendar_version": 1,
		"adjustment_direction": "NEXT_BUSINESS_DAY", "timezone": "America/New_York", "cutoff_time": "23:59"}
	if mod != nil {
		mod(s)
	}
	return s
}

func v2RuleBody(f *fixture, code string, spec map[string]any) map[string]any {
	return map[string]any{"jurisdiction_id": f.jur.JurisdictionID, "obligation_code": code, "name": "Synthetic deadline rule",
		"effective_from": "2026-01-01", "deadline_spec": spec}
}

func TestDeadlineV2_AuthoringEvaluationAndLegacy(t *testing.T) {
	e := newEnv()
	f := newFixture(t, e)
	calCode := "syn-cal-" + strings.ToLower(uuid.NewString()[:6])

	code, r := e.do("POST", "/v1/admin/calendars", "cal-author", map[string]any{"calendar_code": calCode, "jurisdiction_id": f.jur.JurisdictionID, "authority": "SYNTHETIC-AUTHORITY"})
	mustStatus(t, 201, code, r)
	code, r = e.do("POST", "/v1/admin/calendars/"+calCode+"/versions", "cal-author", map[string]any{
		"effective_from": "2026-01-01", "timezone": "America/New_York", "weekend_days": []int{0, 6},
		"holidays": []map[string]string{{"date": "2031-01-13", "name": "SYNTHETIC HOLIDAY"}}})
	mustStatus(t, 201, code, r)
	code, r = e.do("PUT", "/v1/admin/calendars/"+calCode+"/versions/1/sources", "cal-author", map[string]any{"source_ids": []string{f.sourceID}})
	mustStatus(t, 200, code, r)
	code, r = e.do("POST", "/v1/admin/calendars/"+calCode+"/versions/1/publish", "cal-publisher", nil)
	mustStatus(t, 200, code, r)

	// ── rejection: nothing partial is stored ────────────────────────────────
	for name, mod := range map[string]func(map[string]any){
		"negative magnitude":       func(s map[string]any) { s["magnitude"] = -1 },
		"missing magnitude":        func(s map[string]any) { delete(s, "magnitude") },
		"missing direction":        func(s map[string]any) { delete(s, "direction") },
		"missing time zone":        func(s map[string]any) { delete(s, "timezone") },
		"abbreviated time zone":    func(s map[string]any) { s["timezone"] = "EST" },
		"missing cutoff":           func(s map[string]any) { delete(s, "cutoff_time") },
		"missing calendar":         func(s map[string]any) { delete(s, "calendar_id") },
		"missing calendar version": func(s map[string]any) { delete(s, "calendar_version") },
		"missing inclusion":        func(s map[string]any) { delete(s, "inclusion") },
		"missing month-end":        func(s map[string]any) { delete(s, "month_end_behaviour") },
		"missing adjustment":       func(s map[string]any) { delete(s, "adjustment_direction") },
		"missing anchor kind":      func(s map[string]any) { delete(s, "anchor_kind") },
		"missing unit":             func(s map[string]any) { delete(s, "unit") },
	} {
		code, r := e.do("POST", "/v1/admin/obligation-rules", "obl-author", v2RuleBody(f, "SYN_REJECT", v2SpecBody(calCode, mod)))
		assert.Equal(t, 400, code, "%s: %v", name, r)
	}
	// A legacy offset next to a spec is refused, not merged.
	body := v2RuleBody(f, "SYN_REJECT", v2SpecBody(calCode, nil))
	body["offset_days"] = 90
	code, r = e.do("POST", "/v1/admin/obligation-rules", "obl-author", body)
	assert.Equal(t, 400, code, "%v", r)
	// Unknown spec fields (e.g. a signed "offset_days") are refused.
	code, r = e.do("POST", "/v1/admin/obligation-rules", "obl-author", v2RuleBody(f, "SYN_REJECT", v2SpecBody(calCode, func(s map[string]any) { s["offset_days"] = -5 })))
	assert.Equal(t, 400, code, "%v", r)
	var n int
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM obligation_rules WHERE obligation_code='SYN_REJECT'`).Scan(&n))
	assert.Zero(t, n)

	// ── a valid v2 rule: drafted, not yet evaluable ─────────────────────────
	code, r = e.do("POST", "/v1/admin/obligation-rules", "obl-author", v2RuleBody(f, "SYN_DEADLINE", v2SpecBody(calCode, nil)))
	mustStatus(t, 201, code, r)
	id := r["obligation_rule_id"].(string)
	assert.EqualValues(t, 2, r["schema_version"])
	assert.Equal(t, "AFTER", r["deadline_spec"].(map[string]any)["direction"])
	assert.EqualValues(t, 0, r["offset_days"])

	code, r = e.do("POST", "/v1/obligation-rules/"+id+"/deadline-evaluation", "reader", map[string]any{"anchor_date": "2031-01-10"})
	assert.Equal(t, 409, code, "%v", r)
	assert.Equal(t, "NOT_CONFIGURED", r["status"])
	assert.Empty(t, r["statutory_date"])
	assert.Empty(t, r["adjusted_date"])

	// The spec is part of the rule's identity even while a draft.
	_, err := pool.Exec(ctx, `UPDATE obligation_rules SET deadline_spec = jsonb_set(deadline_spec, '{magnitude}', '2') WHERE obligation_rule_id::text=$1`, id)
	assert.Error(t, err)
	_, err = pool.Exec(ctx, `UPDATE obligation_rules SET schema_version = 1 WHERE obligation_rule_id::text=$1`, id)
	assert.Error(t, err)
	// And the database keeps the legacy columns of a v2 row neutral.
	_, err = pool.Exec(ctx, `UPDATE obligation_rules SET offset_days = 1 WHERE obligation_rule_id::text=$1`, id)
	assert.Error(t, err, "a v2 row must keep neutral legacy columns")

	code, r = e.do("PUT", "/v1/admin/obligation-rules/"+id+"/provenance", "obl-author", map[string]any{
		"regime_id": f.regimeID, "interpretation_id": f.interpID, "source_ids": []string{f.sourceID}})
	mustStatus(t, 200, code, r)
	code, r = e.do("POST", "/v1/admin/obligation-rules/"+id+"/publish", "obl-publisher", nil)
	mustStatus(t, 200, code, r)

	// ── evaluation: statutory and adjusted dates apart, with a receipt ──────
	// 2031-01-10 is a Friday; +1 day is Saturday; NEXT_BUSINESS_DAY skips the synthetic Monday holiday.
	code, r = e.do("POST", "/v1/obligation-rules/"+id+"/deadline-evaluation", "reader", map[string]any{"anchor_date": "2031-01-10"})
	mustStatus(t, 200, code, r)
	assert.Equal(t, "CALCULATED", r["status"])
	assert.Equal(t, "2031-01-11", r["statutory_date"])
	assert.Equal(t, "2031-01-14", r["adjusted_date"])
	assert.Equal(t, true, r["adjusted"])
	assert.Equal(t, "2031-01-15T04:59:00Z", r["deadline_at"])
	rc := r["receipt"].(map[string]any)
	assert.Equal(t, id, rc["rule_id"])
	assert.Equal(t, "deadline-engine/1", rc["engine_version"])
	assert.Len(t, rc["hash"], 64)
	hash := rc["hash"]

	code, r = e.do("POST", "/v1/obligation-rules/"+id+"/deadline-evaluation", "reader", map[string]any{"anchor_date": "2031-01-10"})
	mustStatus(t, 200, code, r)
	assert.Equal(t, hash, r["receipt"].(map[string]any)["hash"], "replay must give the same receipt hash")

	code, r = e.do("POST", "/v1/obligation-rules/"+id+"/deadline-evaluation", "reader", map[string]any{"anchor_date": "not-a-date"})
	assert.Equal(t, 422, code, "%v", r)
	assert.Equal(t, "NOT_CHECKED", r["status"])
	assert.Empty(t, r["adjusted_date"])

	// ── a rule pinned to a calendar version that does not exist: no date ────
	code, r = e.do("POST", "/v1/admin/obligation-rules", "obl-author", v2RuleBody(f, "SYN_DEADLINE_PIN", v2SpecBody(calCode, func(s map[string]any) { s["calendar_version"] = 7 })))
	mustStatus(t, 201, code, r)
	pin := r["obligation_rule_id"].(string)
	code, r = e.do("PUT", "/v1/admin/obligation-rules/"+pin+"/provenance", "obl-author", map[string]any{
		"regime_id": f.regimeID, "interpretation_id": f.interpID, "source_ids": []string{f.sourceID}})
	mustStatus(t, 200, code, r)
	code, r = e.do("POST", "/v1/admin/obligation-rules/"+pin+"/publish", "obl-publisher", nil)
	mustStatus(t, 200, code, r)
	code, r = e.do("POST", "/v1/obligation-rules/"+pin+"/deadline-evaluation", "reader", map[string]any{"anchor_date": "2031-01-10"})
	assert.Equal(t, 409, code, "%v", r)
	assert.Equal(t, "NOT_CONFIGURED", r["status"])
	assert.Empty(t, r["statutory_date"])
	assert.Empty(t, r["deadline_at"])

	// ── a v2 rule never reaches the pack compiler as a v1 rule ──────────────
	packRef := uniqueRef("jur.d")
	code, r = e.do("POST", "/v1/admin/packs", "author", map[string]any{"pack_ref": packRef, "pack_name": "Deadlines", "owner": "Ops"})
	mustStatus(t, 201, code, r)
	code, r = e.do("POST", "/v1/admin/packs/"+packRef+"/versions", "author", manifest(packRef, "1.0.0", f.jur.JurisdictionCode, map[string]any{"obligation_modules": []string{id}}))
	mustStatus(t, 201, code, r)
	code, r = e.do("POST", "/v1/admin/packs/"+packRef+"/versions/1.0.0/submit-review", "author", nil)
	mustStatus(t, 200, code, r)
	code, r = e.do("POST", "/v1/admin/packs/"+packRef+"/versions/1.0.0/compile", "compiler", nil)
	assert.Equal(t, 422, code, "compiling a v2 rule must fail closed: %v", r)

	// ── legacy rules are exactly as before ──────────────────────────────────
	legacy := map[string]any{"jurisdiction_id": f.jur.JurisdictionID, "obligation_code": "SYN_LEGACY", "name": "Synthetic legacy",
		"period_basis": "EVENT_DRIVEN", "anchor": "EVENT_DATE", "offset_days": 30, "effective_from": "2026-01-01"}
	code, r = e.do("POST", "/v1/admin/obligation-rules", "obl-author", legacy)
	mustStatus(t, 201, code, r)
	lid := r["obligation_rule_id"].(string)
	assert.EqualValues(t, 1, r["schema_version"])
	assert.Nil(t, r["deadline_spec"])
	assert.EqualValues(t, 30, r["offset_days"])
	code, r = e.do("POST", "/v1/obligation-rules/"+lid+"/deadline-evaluation", "reader", map[string]any{"anchor_date": "2031-01-10"})
	assert.Equal(t, 422, code, "%v", r)
	legacy["obligation_code"], legacy["offset_days"] = "SYN_LEGACY_NEG", -5
	code, r = e.do("POST", "/v1/admin/obligation-rules", "obl-author", legacy)
	assert.Equal(t, 400, code, "negative v1 offsets are still refused at authoring: %v", r)
	_, err = pool.Exec(ctx, `UPDATE obligation_rules SET schema_version = 2 WHERE obligation_rule_id::text=$1`, lid)
	assert.Error(t, err, "a v1 rule cannot be turned into a v2 rule in place")
}
