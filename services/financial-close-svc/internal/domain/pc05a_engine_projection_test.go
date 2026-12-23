package domain

import (
	"errors"
	"strings"
	"testing"
)

func pc05aRun() EngineRun {
	return EngineRun{RunID: "r1", LegalEntityID: "le-1", PeriodID: "2026-10", RuleVersion: 2, RuleDigest: "d", LifecycleState: EngineLifecycleCertified,
		ResultState: EngineResultPass, CertificationState: EngineCertCertified, Version: 4}
}

func pc05aPopsFor(a, b string) []EnginePopulation {
	return []EnginePopulation{
		{PopulationID: "pb", Side: "B", RowCount: 1, Totals: []EngineCurrencyTotal{{Currency: "GBP", Count: 1, Total: b}}, PopulationHash: "hb", Watermark: "wb"},
		{PopulationID: "pa", Side: "a", RowCount: 2, Totals: []EngineCurrencyTotal{{Currency: "GBP", Count: 2, Total: a}}, PopulationHash: "ha", Watermark: "wa"},
	}
}

func TestEngineControlCode(t *testing.T) {
	for sub, want := range map[string]string{"AR": EngineControlAR, "AP": EngineControlAP, "ASSETS": "", "": ""} {
		if got, ok := EngineControlCode(sub); got != want || ok != (want != "") {
			t.Errorf("%q: %q %v", sub, got, ok)
		}
	}
}

func TestProjectEngineRun(t *testing.T) {
	p, err := ProjectEngineRun(pc05aRun(), pc05aPopsFor("100.10", "100.00"), EngineControlAP, "le-1", "2026-10")
	if err != nil || p.Status != "MATCHED" || p.PopulationAssertion != PopulationAsserted || len(p.Reasons) != 0 {
		t.Fatalf("%+v %v", p, err)
	}
	// Populations are recorded sorted by side, whatever order the engine gave; the totals are exact.
	if p.Projection.Populations[0].PopulationID != "pb" || p.SubledgerTotal != 0 && p.Projection.Populations[1].Side != "a" {
		t.Fatalf("order %+v", p.Projection.Populations)
	}
	if p.SubledgerTotal != 100.10 || p.GLBalance != 100 || p.Difference < 0.0999 || p.Difference > 0.1001 {
		t.Fatalf("totals %v %v %v", p.SubledgerTotal, p.GLBalance, p.Difference)
	}
	// Two currencies on a side: the figures are not collapsed into one number.
	pops := pc05aPopsFor("1", "1")
	pops[1].Totals = append(pops[1].Totals, EngineCurrencyTotal{Currency: "EUR", Count: 1, Total: "5"})
	if p, _ := ProjectEngineRun(pc05aRun(), pops, EngineControlAP, "le-1", "2026-10"); p.SubledgerTotal != 0 || p.GLBalance != 0 || p.Status != "MATCHED" {
		t.Fatalf("multi-currency %+v", p)
	}
	// One currency on each side, but not the same one: no single figure either.
	cross := pc05aPopsFor("1", "1")
	cross[0].Totals[0].Currency = "EUR"
	if p, _ := ProjectEngineRun(pc05aRun(), cross, EngineControlAP, "le-1", "2026-10"); p.SubledgerTotal != 0 || p.GLBalance != 0 {
		t.Fatalf("cross-currency %+v", p)
	}
	for name, run := range map[string]EngineRun{
		"entity": func() EngineRun { r := pc05aRun(); r.LegalEntityID = "le-2"; return r }(),
		"period": func() EngineRun { r := pc05aRun(); r.PeriodID = "2026-11"; return r }(),
		"no id":  func() EngineRun { r := pc05aRun(); r.RunID = ""; return r }(),
	} {
		if _, err := ProjectEngineRun(run, pc05aPopsFor("1", "1"), EngineControlAP, "le-1", "2026-10"); !errors.Is(err, ErrEngineRunMismatch) {
			t.Errorf("%s: %v", name, err)
		}
	}
	nv := pc05aRun()
	nv.ResultState = EngineResultNotEvaluated
	if p, _ := ProjectEngineRun(nv, pc05aPopsFor("1", "1"), EngineControlAP, "le-1", "2026-10"); p.Status != "EXCEPTION" || p.PopulationAssertion != PopulationNotAsserted {
		t.Fatalf("not evaluated %+v", p)
	}
	ex := pc05aRun()
	ex.LifecycleState = EngineLifecycleExpired
	if p, _ := ProjectEngineRun(ex, pc05aPopsFor("1", "1"), EngineControlAP, "le-1", "2026-10"); p.Status != "EXCEPTION" || !strings.Contains(strings.Join(p.Reasons, ";"), "EXPIRED") {
		t.Fatalf("expired %+v", p)
	}
}

func TestEngineRelianceIssue(t *testing.T) {
	stored, _ := ProjectEngineRun(pc05aRun(), pc05aPopsFor("1", "1"), EngineControlAP, "le-1", "2026-10")
	if why := EngineRelianceIssue(stored.Projection, pc05aRun(), pc05aPopsFor("1", "1")); why != "" {
		t.Fatalf("confirmed: %s", why)
	}
	// A population recorded but missing from the live answer.
	three := stored.Projection
	three.Populations = append(append([]EnginePopulation(nil), three.Populations...), EnginePopulation{PopulationID: "pc", Side: "C", PopulationHash: "h", Watermark: "w"})
	if why := EngineRelianceIssue(three, pc05aRun(), pc05aPopsFor("1", "1")); !strings.Contains(why, "differ from the ones recorded") {
		t.Fatalf("a recorded population missing live: %q", why)
	}
	for name, tc := range map[string]struct {
		edit func(r *EngineRun, p *[]EnginePopulation)
		want string
	}{
		"another run":       {func(r *EngineRun, p *[]EnginePopulation) { r.RunID = "r2" }, "another run"},
		"approved ex, pass": {func(r *EngineRun, p *[]EnginePopulation) { r.ResultState = EngineResultPassApprovedX }, ""},
		"extra population": {func(r *EngineRun, p *[]EnginePopulation) {
			*p = append(*p, EnginePopulation{PopulationID: "pc", Side: "C", PopulationHash: "h", Watermark: "w"})
		}, "differs from the one recorded"},
		"one side lost":     {func(r *EngineRun, p *[]EnginePopulation) { *p = (*p)[:1] }, "not asserted"},
		"row count changed": {func(r *EngineRun, p *[]EnginePopulation) { (*p)[0].RowCount = 9 }, "differs from the one recorded"},
		"watermark moved":   {func(r *EngineRun, p *[]EnginePopulation) { (*p)[1].Watermark = "w2" }, "differs from the one recorded"},
		"rule version":      {func(r *EngineRun, p *[]EnginePopulation) { r.RuleVersion = 3 }, "rule version differs"},
		"lifecycle":         {func(r *EngineRun, p *[]EnginePopulation) { r.LifecycleState = "READY_TO_CERTIFY" }, "not certified"},
	} {
		run, pops := pc05aRun(), pc05aPopsFor("1", "1")
		tc.edit(&run, &pops)
		why := EngineRelianceIssue(stored.Projection, run, pops)
		if (tc.want == "" && why != "") || (tc.want != "" && !strings.Contains(why, tc.want)) {
			t.Errorf("%s: %q, want %q", name, why, tc.want)
		}
	}
}

// The engine reperforms its own runs: ACC-06's reperformance refuses a mirrored run before anything else.
func TestControlReperformBlock_EngineRun(t *testing.T) {
	run := &SubledgerControlRun{ControlRunID: "r1", Status: "EXCEPTION", Engine: &EngineProjection{EngineRunID: "e"}}
	if err := ControlReperformBlock(run, "r1", nil, false); !errors.Is(err, ErrControlEngineOwnsLifecycle) {
		t.Fatalf("%v", err)
	}
	run.Engine = nil
	if err := ControlReperformBlock(run, "r1", nil, false); errors.Is(err, ErrControlEngineOwnsLifecycle) {
		t.Fatalf("a measured run: %v", err)
	}
}
