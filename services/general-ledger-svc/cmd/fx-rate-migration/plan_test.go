package main

import (
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 9, 15, 16, 0, 0, 0, time.UTC)

func row(id, base, quote, typ, rate, date, source string, eff time.Time) glRate {
	return glRate{ID: id, Base: base, Quote: quote, RateType: typ, Rate: rate, RateDate: date, Source: source,
		SourceRateID: "src-" + id, EffectiveAt: eff, IngestedAt: eff}
}

var classes = map[string]string{"ECB": "CENTRAL_BANK", "BANK": "PROVIDER"}

func kinds(f []Finding) map[string]int {
	out := map[string]int{}
	for _, x := range f {
		out[x.Kind]++
	}
	return out
}

func TestPlan_OnlyTheRowGLResolvesToIsMigrated(t *testing.T) {
	c, f := plan([]glRate{
		row("old", "EUR", "USD", "SPOT", "1.10", "2026-09-15", "ECB", t0),
		row("new", "EUR", "USD", "SPOT", "1.11", "2026-09-15", "ECB", t0.Add(time.Hour)),
	}, classes)
	if len(c) != 1 || c[0].Chosen.ID != "new" || c[0].Rate != "1.11" {
		t.Fatalf("want the later row, got %+v", c)
	}
	if kinds(f)[FindGLSuperseded] != 1 || f[0].GLRateIDs[0] != "old" {
		t.Fatalf("the earlier row must be reported: %+v", f)
	}
}

// 3b: TRANSACTION and HISTORICAL are SPOT on their date. Same value: one observation, provenance the GL SPOT row.
func TestPlan_SpotOnDateTypesMergeOnlyWhenEqual(t *testing.T) {
	c, f := plan([]glRate{
		row("s", "EUR", "USD", "SPOT", "1.105", "2026-09-15", "ECB", t0),
		row("t", "EUR", "USD", "TRANSACTION", "1.1050", "2026-09-15", "BANK", t0),
	}, classes)
	if len(c) != 1 || c[0].RegType != "SPOT" || c[0].Chosen.ID != "s" || len(c[0].Contributing) != 2 {
		t.Fatalf("one SPOT candidate from the SPOT row expected, got %+v", c)
	}
	if len(f) != 0 {
		t.Fatalf("no findings expected: %+v", f)
	}

	c, f = plan([]glRate{
		row("s", "GBP", "USD", "SPOT", "1.299", "2026-09-15", "ECB", t0),
		row("t", "GBP", "USD", "TRANSACTION", "1.3", "2026-09-15", "BANK", t0),
	}, classes)
	if len(c) != 0 {
		t.Fatalf("a collision must migrate nothing, got %+v", c)
	}
	if kinds(f)[FindGLTypeConflict] != 1 || !strings.Contains(f[0].Detail, "SPOT=1.299") || !strings.Contains(f[0].Detail, "TRANSACTION=1.3") || len(f[0].GLRateIDs) != 2 {
		t.Fatalf("conflict must name both values and rows: %+v", f)
	}
}

func TestPlan_TypeMapping(t *testing.T) {
	c, _ := plan([]glRate{
		row("h", "CHF", "USD", "HISTORICAL", "1.18", "2026-01-02", "ECB", t0),
		row("x", "CHF", "USD", "APPROVED_EXTENSION", "1.2", "2026-01-02", "ECB", t0),
		row("a", "CHF", "USD", "AVERAGE", "1.19", "2026-01-31", "ECB", t0),
	}, classes)
	got := map[string]string{}
	for _, x := range c {
		got[x.Chosen.ID] = x.RegType
	}
	if got["h"] != "SPOT" || got["x"] != "OTHER_GOVERNED" || got["a"] != "AVERAGE" {
		t.Fatalf("mapping %v", got)
	}
}

func TestPlan_RefusesWhatItCannotMigrateCleanly(t *testing.T) {
	ov := row("o", "EUR", "USD", "SPOT", "1.2", "2026-09-16", "ECB", t0)
	ov.Override = true
	c, f := plan([]glRate{
		ov,
		row("u", "EUR", "USD", "SPOT", "1.1", "2026-09-17", "REUTERS", t0),
		row("b", "EUR", "USD", "SPOT", "abc", "2026-09-18", "ECB", t0),
		row("z", "EUR", "USD", "SPOT", "0", "2026-09-19", "ECB", t0),
	}, classes)
	if len(c) != 0 {
		t.Fatalf("nothing may be migrated, got %+v", c)
	}
	k := kinds(f)
	if k[FindGLOverride] != 1 || k[FindUnmappedSource] != 1 || k[FindBadRate] != 2 {
		t.Fatalf("findings %v", k)
	}
}

// Pairs are ordered: EUR/USD and USD/EUR are different REF-03 rates.
func TestPlan_DirectionMatters(t *testing.T) {
	c, f := plan([]glRate{
		row("1", "EUR", "USD", "SPOT", "1.25", "2026-09-15", "ECB", t0),
		row("2", "USD", "EUR", "SPOT", "0.8", "2026-09-15", "ECB", t0),
	}, classes)
	if len(c) != 2 || len(f) != 0 {
		t.Fatalf("%+v %+v", c, f)
	}
}
