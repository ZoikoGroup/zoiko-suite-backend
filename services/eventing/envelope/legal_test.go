package envelope

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"
)

var legalMembers = []string{"aggregaterowversion", "effectiveatstate", "jurisdictionstate", "profileversion", "packversion",
	"profilestate", "evidenceref", "evidencestate", "nonevidentiaryreason"}

func members(t *testing.T, raw []byte) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// Not setting Spec.Legal must leave the wire exactly as it was: same member set, no new member, and an empty
// LegalContext adds nothing either.
func TestLegalContextUnsetLeavesSerialisationUnchanged(t *testing.T) {
	plain, err := New(validSpec())
	if err != nil {
		t.Fatal(err)
	}
	s := validSpec()
	s.Legal = &LegalContext{}
	empty, err := New(s)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(plain)
	b, _ := json.Marshal(empty)
	ma, mb := members(t, a), members(t, b)
	for _, k := range legalMembers {
		if _, ok := ma[k]; ok {
			t.Errorf("member %s present without Spec.Legal", k)
		}
		if _, ok := mb[k]; ok {
			t.Errorf("member %s present for an empty LegalContext", k)
		}
	}
	var ka, kb []string
	for k := range ma {
		ka = append(ka, k)
	}
	for k := range mb {
		kb = append(kb, k)
	}
	sort.Strings(ka)
	sort.Strings(kb)
	if strings.Join(ka, ",") != strings.Join(kb, ",") {
		t.Errorf("member sets differ: %v vs %v", ka, kb)
	}
	// The members a consumer has always read, in the order they have always been written.
	want := `{"specversion":"1.0","id":"`
	if !strings.HasPrefix(string(a), want) {
		t.Errorf("wire prefix changed: %.60s", a)
	}
}

func TestBesideWithoutLegalAddsNoLegalMembers(t *testing.T) {
	legacy := []byte(`{"event_id":"evt-1","event_type":"contract.created","tenant_id":"t-1","occurred_at":"2026-03-01T10:00:00Z","payload":{"a":1}}`)
	out, err := Beside(legacy, besideSpec())
	if err != nil {
		t.Fatal(err)
	}
	m := members(t, out)
	for _, k := range legalMembers {
		if _, ok := m[k]; ok {
			t.Errorf("member %s present", k)
		}
	}
}

func TestLegalContextRendersTypedAttributes(t *testing.T) {
	legacy := []byte(`{"event_id":"evt-1","event_type":"contract.created","tenant_id":"t-1","correlation_id":"c1","causation_id":"c0","occurred_at":"2026-03-01T10:00:00Z","payload":{"a":1}}`)
	v := int64(7)
	s := besideSpec()
	s.Legal = &LegalContext{AggregateRowVersion: &v, EffectiveAtState: StateUnknown, JurisdictionState: StateNotConfigured,
		ProfileState: StateNotConfigured, EvidenceState: EvidenceNonEvidentiary, NonEvidentiaryReason: "LIFECYCLE_NOTICE"}
	out, err := Beside(legacy, s)
	if err != nil {
		t.Fatal(err)
	}
	m := members(t, out)
	for k, want := range map[string]string{"aggregaterowversion": "7", "effectiveatstate": `"UNKNOWN"`, "jurisdictionstate": `"NOT_CONFIGURED"`,
		"profilestate": `"NOT_CONFIGURED"`, "evidencestate": `"NON_EVIDENTIARY"`, "nonevidentiaryreason": `"LIFECYCLE_NOTICE"`, "causationid": `"c0"`} {
		if string(m[k]) != want {
			t.Errorf("%s = %s, want %s", k, m[k], want)
		}
	}
	if _, ok := m["aggregateid"]; ok {
		t.Error("aggregateid must stay off the wire")
	}
	if _, ok := m["aggregateversion"]; ok {
		t.Error("aggregateversion must stay off the wire: the inbox reads it as a strict sequence")
	}
}

func TestLegalContextRejectsContradictions(t *testing.T) {
	now := time.Now()
	neg := int64(-1)
	cases := map[string]struct {
		mut func(*Spec)
	}{
		"known effective without time": {func(s *Spec) { s.Legal = &LegalContext{EffectiveAtState: StateKnown} }},
		"unknown effective with time":  {func(s *Spec) { s.EffectiveAt = &now; s.Legal = &LegalContext{EffectiveAtState: StateUnknown} }},
		"bad effective state":          {func(s *Spec) { s.Legal = &LegalContext{EffectiveAtState: "SOON"} }},
		"known jurisdiction without":   {func(s *Spec) { s.Legal = &LegalContext{JurisdictionState: StateKnown} }},
		"not configured but present":   {func(s *Spec) { s.Jurisdiction = "UK"; s.Legal = &LegalContext{JurisdictionState: StateNotConfigured} }},
		"profile known without":        {func(s *Spec) { s.Legal = &LegalContext{ProfileState: StateKnown} }},
		"profile n/a with version":     {func(s *Spec) { s.Legal = &LegalContext{ProfileState: StateNotApplicable, ProfileVersion: "1"} }},
		"referenced without ref":       {func(s *Spec) { s.Legal = &LegalContext{EvidenceState: EvidenceReferenced} }},
		"non-evidentiary no reason":    {func(s *Spec) { s.Legal = &LegalContext{EvidenceState: EvidenceNonEvidentiary} }},
		"not checked with ref":         {func(s *Spec) { s.Legal = &LegalContext{EvidenceState: EvidenceNotChecked, EvidenceRef: "e"} }},
		"negative row version":         {func(s *Spec) { s.Legal = &LegalContext{AggregateRowVersion: &neg} }},
		"row version no aggregate": {func(s *Spec) {
			v := int64(1)
			s.AggregateID, s.AggregateType = "", ""
			s.AggregateVersion = nil
			s.Legal = &LegalContext{AggregateRowVersion: &v}
		}},
	}
	for name, c := range cases {
		s := validSpec()
		c.mut(&s)
		if _, err := New(s); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func fullLegal(t *testing.T) []byte {
	t.Helper()
	v := int64(2)
	eff := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	s := validSpec()
	s.AggregateVersion = nil
	s.CausationID = "c0"
	s.EffectiveAt = &eff
	s.Jurisdiction = "GB"
	s.Legal = &LegalContext{AggregateRowVersion: &v, EffectiveAtState: StateKnown, JurisdictionState: StateKnown,
		ProfileVersion: "p1", ProfileState: StateKnown, EvidenceRef: "ev-1", EvidenceState: EvidenceReferenced}
	e, err := New(s)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(e)
	return b
}

func TestValidateLegalCompleteEventPasses(t *testing.T) {
	v := ValidateLegal(fullLegal(t), LegalOptions{Certifying: true})
	if !v.OK() || len(v.Gaps) != 0 {
		t.Fatalf("%+v", v)
	}
}

func TestValidateLegalReportsMissingAndGaps(t *testing.T) {
	// A bare envelope: everything A10 adds is missing.
	e, _ := New(validSpec())
	b, _ := json.Marshal(e)
	v := ValidateLegal(b, LegalOptions{})
	for _, k := range []string{"causationid", "aggregaterowversion", "effectiveat", "jurisdiction", "profileversion", "evidenceref"} {
		if !strings.Contains(strings.Join(v.Missing, "|"), k) {
			t.Errorf("%s not reported missing: %v", k, v.Missing)
		}
	}

	// Typed "no source" values are gaps, not missing, except UNKNOWN effective time on a certifying event.
	s := validSpec()
	s.CausationID = "c0"
	n := int64(1)
	s.Legal = &LegalContext{AggregateRowVersion: &n, EffectiveAtState: StateUnknown, JurisdictionState: StateNotConfigured,
		ProfileState: StateNotConfigured, EvidenceState: EvidenceNotChecked}
	e, err := New(s)
	if err != nil {
		t.Fatal(err)
	}
	b, _ = json.Marshal(e)
	if v := ValidateLegal(b, LegalOptions{}); !v.OK() || len(v.Gaps) != 4 {
		t.Errorf("non-certifying: %+v", v)
	}
	if v := ValidateLegal(b, LegalOptions{Certifying: true}); v.OK() {
		t.Errorf("certifying with UNKNOWN effective time passed: %+v", v)
	}
	if v := ValidateLegal([]byte(`[]`), LegalOptions{}); v.OK() {
		t.Error("non-object passed")
	}
}
