package domain

import (
	"encoding/json"
	"testing"
	"time"
)

// All names, citations and dates below are synthetic test data.

func resolveSpec() json.RawMessage {
	m := 90
	b, _ := json.Marshal(DeadlineSpec{AnchorKind: AnchorKindExpiry, Direction: DirectionBefore, Magnitude: &m, Unit: UnitCalendarDay, Inclusion: InclusionExclusive,
		MonthEndBehaviour: MonthEndClamp, CalendarID: "syn-cal", CalendarVersion: 1, AdjustmentDirection: AdjustmentPrevBD, Timezone: "Europe/London", CutoffTime: "17:00"})
	return b
}

func resolveCand(version int, from, to string) RuleCandidate {
	at := time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)
	return RuleCandidate{RuleID: "rule-" + from, JurisdictionCode: "ZZ", ObligationCode: "SYN_RENEWAL", RuleVersion: version, SchemaVersion: 2, EffectiveFrom: from, EffectiveTo: to,
		RegimeCode: "SYN-REGIME", AnchorPrecision: AnchorPrecisionDate, DeadlineSpec: resolveSpec(), PublishedBy: "publisher-1", PublishedAt: &at,
		InterpretationApprover: "approver-1", InterpretationApprovedAt: &at,
		Sources: []RuleSourceRef{{SourceID: "s1", Authority: "SYN Authority", Title: "Synthetic Act s.1", OfficialIdentifier: "SYN-ACT-1"}}}
}

var resolveReq = RuleResolutionRequest{Jurisdiction: "ZZ", ObligationCode: "SYN_RENEWAL", AsOf: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
var publishedCal = &CalendarPin{Found: true, Status: "PUBLISHED", Digest: "sha256:cal", Timezone: "Europe/London", CutoffTime: "17:00"}

func TestSelectRuleInForce(t *testing.T) {
	if _, done := SelectRuleInForce(resolveReq, 0, nil); done == nil || done.Status != RuleNotChecked || done.Reason != ReasonUnsupportedJurisdiction {
		t.Fatalf("unknown jurisdiction: %+v", done)
	}
	if _, done := SelectRuleInForce(resolveReq, 2, nil); done == nil || done.Status != RuleResolutionAmbi {
		t.Fatalf("two jurisdictions: %+v", done)
	}
	if _, done := SelectRuleInForce(resolveReq, 1, nil); done == nil || done.Status != RuleNotChecked || done.Reason != ReasonNoRule || done.Rule != nil {
		t.Fatalf("no rule: %+v", done)
	}
	// not yet effective and already ended are not in force
	if _, done := SelectRuleInForce(resolveReq, 1, []RuleCandidate{resolveCand(1, "2026-06-02", ""), resolveCand(2, "2020-01-01", "2026-06-01")}); done == nil || done.Reason != ReasonNoRule {
		t.Fatalf("window: %+v", done)
	}
	// the latest effective_from wins; the as_of boundary day itself is in force
	c, done := SelectRuleInForce(resolveReq, 1, []RuleCandidate{resolveCand(1, "2020-01-01", ""), resolveCand(2, "2026-06-01", "")})
	if done != nil || c.RuleVersion != 2 {
		t.Fatalf("latest: %+v %+v", c, done)
	}
	// same effective_from: ambiguous, never a guess
	if _, done := SelectRuleInForce(resolveReq, 1, []RuleCandidate{resolveCand(1, "2020-01-01", ""), resolveCand(2, "2020-01-01", "")}); done == nil || done.Status != RuleResolutionAmbi {
		t.Fatalf("ambiguous: %+v", done)
	}
	// regime narrows
	r := resolveReq
	r.Regime = "OTHER"
	if _, done := SelectRuleInForce(r, 1, []RuleCandidate{resolveCand(1, "2020-01-01", "")}); done == nil || done.Reason != ReasonNoRule {
		t.Fatalf("regime: %+v", done)
	}
}

func TestBuildRuleResolution_ResolvedStatesEverything(t *testing.T) {
	res := BuildRuleResolution(resolveReq, resolveCand(2, "2020-01-01", ""), publishedCal, nil)
	r := res.Rule
	if res.Status != RuleResolved || res.Reason != "" || len(res.MissingFields) != 0 || r == nil {
		t.Fatalf("%+v", res)
	}
	if r.Regime != "SYN-REGIME" || r.AnchorKind != AnchorKindExpiry || r.AnchorPrecision != "DATE" || r.Direction != "BEFORE" || r.Magnitude == nil || *r.Magnitude != 90 ||
		r.Unit != UnitCalendarDay || r.Inclusion != InclusionExclusive || r.MonthEndBehaviour != MonthEndClamp || r.CalendarID != "syn-cal" || r.CalendarVersion != 1 ||
		r.CalendarDigest != "sha256:cal" || r.AdjustmentDirection != AdjustmentPrevBD || r.Timezone != "Europe/London" || r.CutoffTime != "17:00" || r.EffectiveFrom != "2020-01-01" ||
		r.SourceCitation != "SYN Authority, Synthetic Act s.1 (SYN-ACT-1)" || r.Approver != "publisher-1" || r.ApprovedAt != "2026-01-05T09:00:00Z" || r.InterpretationApprover != "approver-1" {
		t.Fatalf("members: %+v", r)
	}
	if again := BuildRuleResolution(resolveReq, resolveCand(2, "2020-01-01", ""), publishedCal, nil); again.Rule.ContentHash != r.ContentHash || r.ContentHash == "" {
		t.Fatal("the content hash must be deterministic")
	}
	if other := BuildRuleResolution(resolveReq, resolveCand(3, "2020-01-01", ""), publishedCal, nil); other.Rule.ContentHash == r.ContentHash {
		t.Fatal("a different rule version must hash differently")
	}
}

func TestBuildRuleResolution_MissingProvenanceIsNotConfigured(t *testing.T) {
	cases := map[string]struct {
		mod     func(*RuleCandidate)
		cal     *CalendarPin
		missing string
		reason  string
	}{
		"no anchor precision": {func(c *RuleCandidate) { c.AnchorPrecision = "" }, publishedCal, "anchor_precision", ReasonProvenanceIncomplete},
		"no regime":           {func(c *RuleCandidate) { c.RegimeCode = "" }, publishedCal, "regime", ReasonProvenanceIncomplete},
		"no source":           {func(c *RuleCandidate) { c.Sources = nil }, publishedCal, "source_citation", ReasonProvenanceIncomplete},
		"source without id":   {func(c *RuleCandidate) { c.Sources[0].OfficialIdentifier = " " }, publishedCal, "source_citation", ReasonProvenanceIncomplete},
		"no approver":         {func(c *RuleCandidate) { c.PublishedBy = "" }, publishedCal, "approver", ReasonProvenanceIncomplete},
		"no approval time":    {func(c *RuleCandidate) { c.PublishedAt = nil }, publishedCal, "approved_at", ReasonProvenanceIncomplete},
		"calendar draft":      {func(*RuleCandidate) {}, &CalendarPin{Found: true, Status: "DRAFT", Digest: "x", Timezone: "Europe/London"}, "calendar_version", ReasonCalendarNotAvailable},
		"calendar missing":    {func(*RuleCandidate) {}, &CalendarPin{}, "calendar_version", ReasonCalendarNotAvailable},
		"calendar unlooked":   {func(*RuleCandidate) {}, nil, "calendar_version", ReasonCalendarNotAvailable},
		"calendar zone":       {func(*RuleCandidate) {}, &CalendarPin{Found: true, Status: "PUBLISHED", Digest: "x", Timezone: "America/New_York"}, "calendar_version", ReasonCalendarMismatch},
		"calendar cutoff":     {func(*RuleCandidate) {}, &CalendarPin{Found: true, Status: "PUBLISHED", Digest: "x", Timezone: "Europe/London", CutoffTime: "09:00"}, "calendar_version", ReasonCalendarMismatch},
		"calendar no digest":  {func(*RuleCandidate) {}, &CalendarPin{Found: true, Status: "PUBLISHED", Timezone: "Europe/London"}, "calendar_digest", ReasonProvenanceIncomplete},
	}
	for name, c := range cases {
		cand := resolveCand(2, "2020-01-01", "")
		cand.Sources = append([]RuleSourceRef(nil), cand.Sources...)
		c.mod(&cand)
		res := BuildRuleResolution(resolveReq, cand, c.cal, nil)
		if res.Status != RuleNotConfigured || res.Reason != c.reason || len(res.MissingFields) != 1 || res.MissingFields[0] != c.missing || res.Rule == nil {
			t.Errorf("%s: %+v", name, res)
		}
	}
	// the missing member is absent from the rule, never defaulted
	cand := resolveCand(2, "2020-01-01", "")
	cand.AnchorPrecision = ""
	if r := BuildRuleResolution(resolveReq, cand, publishedCal, nil).Rule; r.AnchorPrecision != "" {
		t.Fatalf("defaulted: %+v", r)
	}
}

func TestBuildRuleResolution_LegacyAndCorruptSpecs(t *testing.T) {
	v1 := resolveCand(1, "2020-01-01", "")
	v1.SchemaVersion, v1.DeadlineSpec = 1, nil
	res := BuildRuleResolution(resolveReq, v1, publishedCal, nil)
	if res.Status != RuleNotChecked || res.Reason != ReasonUnsupportedSchema || res.Rule == nil || res.Rule.SchemaVersion != 1 {
		t.Fatalf("%+v", res)
	}
	b, _ := json.Marshal(res.Rule)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if len(m) != 3 {
		t.Fatalf("a legacy rule must be identity only, got %v", m)
	}
	bad := resolveCand(2, "2020-01-01", "")
	bad.DeadlineSpec = json.RawMessage(`{"direction":"AFTER","offset_days":-5}`)
	if res := BuildRuleResolution(resolveReq, bad, publishedCal, nil); res.Status != RuleNotConfigured || res.Reason != ReasonSpecInvalid || res.Rule.Direction != "" {
		t.Fatalf("%+v", res)
	}
}
