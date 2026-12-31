package domain

import (
	"testing"
	"time"
)

func d(s string) time.Time { t, _ := time.Parse("2006-01-02", s); return t }

func TestAddCadence(t *testing.T) {
	cases := []struct {
		from, unit string
		n          int
		want       string
	}{
		{"2026-01-31", CadenceMonths, 1, "2026-02-28"},
		{"2028-01-31", CadenceMonths, 1, "2028-02-29"},
		{"2026-03-15", CadenceMonths, 12, "2027-03-15"},
		{"2026-11-30", CadenceMonths, 3, "2027-02-28"},
		{"2026-12-31", CadenceMonths, 24, "2028-12-31"},
		{"2026-02-28", CadenceDays, 400, "2027-04-04"},
	}
	for _, c := range cases {
		if got := AddCadence(d(c.from), c.unit, c.n).Format("2006-01-02"); got != c.want {
			t.Errorf("%s +%d %s = %s, want %s", c.from, c.n, c.unit, got, c.want)
		}
	}
}

func TestDecideNextReview_NeverMovesAnOverdueDate(t *testing.T) {
	cases := []struct{ old, computed, today, applied, outcome string }{
		{"", "2027-01-01", "2026-06-01", "2027-01-01", OutcomeSet},
		{"2026-05-01", "2027-05-01", "2026-06-01", "2026-05-01", OutcomePreservedOverdue}, // longer cadence must not hide an overdue review
		{"2026-05-01", "2026-04-01", "2026-06-01", "2026-05-01", OutcomePreservedOverdue}, // past dates are never rewritten either
		{"2026-05-01", "2026-05-01", "2026-06-01", "2026-05-01", OutcomeUnchanged},
		{"2026-09-01", "2026-12-01", "2026-06-01", "2026-12-01", OutcomeMovedLater},
		{"2026-09-01", "2026-07-01", "2026-06-01", "2026-07-01", OutcomeMovedEarlier},
		{"2026-06-01", "2026-06-01", "2026-06-01", "2026-06-01", OutcomeUnchanged}, // due today is not overdue
	}
	for _, c := range cases {
		a, o := DecideNextReview(c.old, c.computed, c.today)
		if a != c.applied || o != c.outcome {
			t.Errorf("%+v -> %s %s", c, a, o)
		}
	}
}

func pol(id string, ver int, ent, typ, tier, from string) IPReviewPolicy {
	return IPReviewPolicy{PolicyID: id, PolicyVersion: ver, Status: "APPROVED", LegalEntityID: ent, IPType: typ, RiskTier: tier, EffectiveFrom: from, CadenceUnit: CadenceMonths, CadenceValue: 6}
}

func TestResolveIPReviewPolicy(t *testing.T) {
	all := []IPReviewPolicy{
		pol("tenant", 1, "", "", "", "2020-01-01"),
		pol("entity", 1, "le-1", "", "", "2020-01-01"),
		pol("type", 1, "", "TRADEMARK", "", "2020-01-01"),
		pol("risk", 1, "", "", "HIGH", "2020-01-01"),
		pol("future", 1, "", "", "", "2099-01-01"),
	}
	cases := []struct{ ent, typ, tier, want string }{
		{"le-2", "PATENT", "", "tenant"},
		{"le-1", "PATENT", "", "entity"},
		{"le-1", "TRADEMARK", "", "type"},     // type outranks entity
		{"le-1", "TRADEMARK", "HIGH", "risk"}, // risk outranks type
		{"le-2", "PATENT", "LOW", "tenant"},   // an asset with another tier is not caught by the HIGH policy
	}
	for _, c := range cases {
		if got := ResolveIPReviewPolicy(all, c.ent, c.typ, c.tier, "2026-06-01"); got == nil || got.PolicyID != c.want {
			t.Errorf("%+v -> %v, want %s", c, got, c.want)
		}
	}
	if ResolveIPReviewPolicy(all[4:], "le-1", "PATENT", "", "2026-06-01") != nil {
		t.Error("a policy that has not begun must not apply")
	}
	// the later effective date wins within one scope, so a future-dated version never cuts off the current one early
	two := []IPReviewPolicy{pol("v1", 1, "", "", "", "2020-01-01"), pol("v2", 2, "", "", "", "2026-09-01")}
	if got := ResolveIPReviewPolicy(two, "x", "PATENT", "", "2026-06-01"); got.PolicyID != "v1" {
		t.Errorf("before v2 begins: %s", got.PolicyID)
	}
	if got := ResolveIPReviewPolicy(two, "x", "PATENT", "", "2026-09-01"); got.PolicyID != "v2" {
		t.Errorf("once v2 begins: %s", got.PolicyID)
	}
	retired := two[1]
	retired.Status = "RETIRED"
	if got := ResolveIPReviewPolicy([]IPReviewPolicy{two[0], retired}, "x", "PATENT", "", "2026-12-01"); got.PolicyID != "v1" {
		t.Errorf("a retired policy applied: %s", got.PolicyID)
	}
}

func TestCadenceForDefaultIsLabelled(t *testing.T) {
	c := CadenceFor(nil)
	if c.Basis != CadenceBasisInternalDefault || c.Unit != CadenceMonths || c.Value != 12 || c.Notice == "" {
		t.Fatalf("%+v", c)
	}
}

func TestCreateIPReviewPolicyRequestValidation(t *testing.T) {
	ok := CreateIPReviewPolicyRequest{PolicyKey: "TM-HIGH", CadenceUnit: "months", CadenceValue: 6, EffectiveFrom: "2026-07-01", Reason: "board decision", RiskTier: "high"}
	if p, err := ok.Build(); err != nil || p.CadenceUnit != CadenceMonths || p.RiskTier != "HIGH" || p.Notice == "" {
		t.Fatalf("valid: %v %+v", err, p)
	}
	bad := []CreateIPReviewPolicyRequest{
		{PolicyKey: "k1", CadenceUnit: "MONTHS", CadenceValue: 6, EffectiveFrom: "2026-07-01"},                            // no reason
		{PolicyKey: "k1", CadenceUnit: "MONTHS", CadenceValue: 0, EffectiveFrom: "2026-07-01", Reason: "r"},               // zero
		{PolicyKey: "k1", CadenceUnit: "MONTHS", CadenceValue: 121, EffectiveFrom: "2026-07-01", Reason: "r"},             // too long
		{PolicyKey: "k1", CadenceUnit: "WEEKS", CadenceValue: 1, EffectiveFrom: "2026-07-01", Reason: "r"},                // unit
		{PolicyKey: "k1", CadenceUnit: "DAYS", CadenceValue: 30, EffectiveFrom: "07/01/2026", Reason: "r"},                // date
		{PolicyKey: "k1", CadenceUnit: "DAYS", CadenceValue: 30, EffectiveFrom: "2026-07-01", Reason: "r", IPType: "XYZ"}, // type
		{PolicyKey: "k1", CadenceUnit: "DAYS", CadenceValue: 30, EffectiveFrom: "2026-07-01", Reason: "r", RiskTier: "X"}, // tier
		{PolicyKey: "", CadenceUnit: "DAYS", CadenceValue: 30, EffectiveFrom: "2026-07-01", Reason: "r"},                  // key
	}
	for i, b := range bad {
		if _, err := b.Build(); err == nil {
			t.Errorf("case %d accepted", i)
		}
	}
}
