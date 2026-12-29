package domain

import (
	"math/rand"
	"reflect"
	"testing"

	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

func engRules(passes ...MatchingPass) MatchingRules {
	return MatchingRules{Schema: MatchingRulesSchema, Passes: passes, Ambiguity: AmbiguityLeaveUnmatched}
}

var (
	passDup  = MatchingPass{ID: "DUP", Kind: PassDuplicates}
	passKey  = MatchingPass{ID: "KEY", Kind: PassExactKey, Action: PassActionConfirm, Key: []string{"reference", "amount", "currency"}}
	passKeyD = MatchingPass{ID: "KEYD", Kind: PassExactKey, Action: PassActionConfirm, Key: []string{"reference", "amount", "currency", "date"}}
	passAD   = MatchingPass{ID: "AD", Kind: PassExactAmountDate, Action: PassActionPropose}
	passTol  = MatchingPass{ID: "TOL", Kind: PassDateTolerance, Action: PassActionPropose,
		Tolerance: &ToleranceRef{Source: ToleranceSourceFinancialControl, Metric: "BANK_DATE", Context: MatchingContext}}
)

func bl(id, ref, amt, date string) EngineBankLine {
	return EngineBankLine{ID: id, Reference: ref, Amount: exact.Must(amt), Currency: "GBP", Date: date}
}
func bj(id, ref, amt, date string) EngineBookJournal {
	return EngineBookJournal{JournalID: id, Reference: ref, Amount: exact.Must(amt), Currency: "GBP", Date: date}
}

func matchPairs(p EnginePlan) map[string]string {
	out := map[string]string{}
	for _, m := range p.Matches {
		out[m.LineID] = m.PassID + ">" + m.JournalID
	}
	return out
}

func excCodes(p EnginePlan) map[string]string {
	out := map[string]string{}
	for _, e := range p.Exceptions {
		out[e.LineID] = e.PassID + ":" + e.Code
	}
	return out
}

func TestEngine_UniqueKeyMatches(t *testing.T) {
	p := PlanExactMatches(engRules(passKey),
		[]EngineBankLine{bl("l1", "INV-1", "100.00", "2026-10-30"), bl("l2", "INV-2", "55.5", "2026-10-30")},
		[]EngineBookJournal{bj("j1", "INV-1", "100", "2026-10-29"), bj("j2", "INV-2", "55.50", "2026-10-31")})
	got := matchPairs(p)
	if got["l1"] != "KEY>j1" || got["l2"] != "KEY>j2" || len(p.Exceptions) != 0 {
		t.Fatalf("100.00 equals 100 and 55.5 equals 55.50, dates are not in the key: %v %v", got, p.Exceptions)
	}
	if p.Matches[0].Confidence != ConfidenceExactKey {
		t.Fatalf("confidence %q", p.Matches[0].Confidence)
	}
}

// Never a pick: two journals qualify for one line, or two lines for one
// journal. Everything involved is withdrawn.
func TestEngine_AmbiguityIsNeverPicked(t *testing.T) {
	p := PlanExactMatches(engRules(passKey, passAD),
		[]EngineBankLine{bl("l1", "R", "10", "2026-10-30"), bl("l2", "S", "20", "2026-10-30"), bl("l3", "S", "20", "2026-10-30")},
		[]EngineBookJournal{bj("j1", "R", "10", "2026-10-30"), bj("j2", "R", "10", "2026-10-30"), bj("j3", "S", "20", "2026-10-30")})
	if len(p.Matches) != 0 {
		t.Fatalf("nothing may be picked: %v", p.Matches)
	}
	exc := excCodes(p)
	for _, id := range []string{"l1", "l2", "l3"} {
		if exc[id] != "KEY:"+EngineReasonAmbiguousMatch {
			t.Fatalf("%s: %v", id, exc)
		}
	}
}

// A line set aside as ambiguous by a strong pass is not then proposed by the
// weaker amount-and-date pass: conflicting evidence stays with a human.
func TestEngine_AmbiguousLineNotProposedByWeakerPass(t *testing.T) {
	p := PlanExactMatches(engRules(passKey, passAD),
		[]EngineBankLine{bl("l1", "R", "10", "2026-10-30")},
		[]EngineBookJournal{bj("j1", "R", "10", "2026-10-30"), bj("j2", "R", "10", "2026-10-30"), bj("j9", "", "10", "2026-10-30")})
	if len(p.Matches) != 0 {
		t.Fatalf("a quarantined line takes no further match: %v", p.Matches)
	}
}

func TestEngine_AmountDatePassProposesOnlyUnique(t *testing.T) {
	p := PlanExactMatches(engRules(passAD),
		[]EngineBankLine{bl("l1", "X", "10", "2026-10-30"), bl("l2", "Y", "10", "2026-10-31")},
		[]EngineBookJournal{bj("j1", "other", "10", "2026-10-30"), bj("j2", "other", "10", "2026-10-30")})
	if len(p.Matches) != 0 {
		t.Fatalf("two journals on the same amount and date are ambiguous: %v", p.Matches)
	}
	if excCodes(p)["l1"] == "" || excCodes(p)["l2"] != "" {
		t.Fatalf("l1 is ambiguous; l2 has no candidate and stays plainly unmatched: %v", p.Exceptions)
	}
	p = PlanExactMatches(engRules(passAD), []EngineBankLine{bl("l1", "X", "10", "2026-10-30")}, []EngineBookJournal{bj("j1", "other", "10", "2026-10-30")})
	if m := p.Matches; len(m) != 1 || m[0].Confidence != ConfidenceExactAmountDate {
		t.Fatalf("%v", m)
	}
}

func TestEngine_DuplicateBankLinesSetAside(t *testing.T) {
	p := PlanExactMatches(engRules(passDup, passKey),
		[]EngineBankLine{bl("l1", "INV", "100", "2026-10-30"), bl("l2", "INV", "100", "2026-10-30"), bl("l3", "OK", "5", "2026-10-30")},
		[]EngineBookJournal{bj("j1", "INV", "100", "2026-10-30"), bj("j3", "OK", "5", "2026-10-30")})
	if got := matchPairs(p); len(got) != 1 || got["l3"] != "KEY>j3" {
		t.Fatalf("the duplicates must not match the single journal: %v", got)
	}
	exc := excCodes(p)
	if exc["l1"] != "DUP:"+EngineReasonDuplicateBankLines || exc["l2"] != "DUP:"+EngineReasonDuplicateBankLines {
		t.Fatalf("%v", exc)
	}
}

func TestEngine_DuplicateDetectionIgnoresBlankReferences(t *testing.T) {
	p := PlanExactMatches(engRules(passDup),
		[]EngineBankLine{bl("l1", "", "100", "2026-10-30"), bl("l2", "", "100", "2026-10-30")}, nil)
	if len(p.Exceptions) != 0 {
		t.Fatalf("two blank-reference lines are not evidently the same item: %v", p.Exceptions)
	}
}

func TestEngine_BookDuplicatesReportedAndNotMatched(t *testing.T) {
	p := PlanExactMatches(engRules(passDup, passKey),
		[]EngineBankLine{bl("l1", "INV", "100", "2026-10-30")},
		[]EngineBookJournal{bj("j1", "INV", "100", "2026-10-30"), bj("j2", "INV", "100", "2026-10-30")})
	if !reflect.DeepEqual(p.BookDuplicateJournals, []string{"j1", "j2"}) {
		t.Fatalf("%v", p.BookDuplicateJournals)
	}
	if len(p.Matches) != 0 || excCodes(p)["l1"] != "KEY:"+EngineReasonAmbiguousMatch {
		t.Fatalf("a double posting must not be matched to one bank line: %v %v", p.Matches, p.Exceptions)
	}
}

func TestEngine_MissingIdentityNeverMatches(t *testing.T) {
	// Blank reference on either side: no key match.
	p := PlanExactMatches(engRules(passKey),
		[]EngineBankLine{bl("l1", "", "10", "2026-10-30")}, []EngineBookJournal{bj("j1", "", "10", "2026-10-30")})
	if len(p.Matches) != 0 || len(p.Exceptions) != 0 {
		t.Fatalf("%v %v", p.Matches, p.Exceptions)
	}
	// A journal whose cash lines disagree on the date cannot assert it.
	p = PlanExactMatches(engRules(passAD), []EngineBankLine{bl("l1", "x", "10", "2026-10-30")}, []EngineBookJournal{bj("j1", "x", "10", "")})
	if len(p.Matches) != 0 {
		t.Fatalf("%v", p.Matches)
	}
}

func TestEngine_CurrencyDirectionAndZeroAreExact(t *testing.T) {
	usd := bj("j1", "R", "10", "2026-10-30")
	usd.Currency = "USD"
	p := PlanExactMatches(engRules(passKey),
		[]EngineBankLine{bl("l1", "R", "10", "2026-10-30"), bl("l2", "Z", "0", "2026-10-30"), bl("l3", "N", "-10", "2026-10-30")},
		[]EngineBookJournal{usd, bj("j2", "N", "10", "2026-10-30"), bj("j3", "Z", "0.00", "2026-10-30")})
	if len(p.Matches) != 0 {
		t.Fatalf("a different currency, the opposite direction and zero amounts never match: %v", p.Matches)
	}
}

func TestEngine_KeyWithDate(t *testing.T) {
	p := PlanExactMatches(engRules(passKeyD),
		[]EngineBankLine{bl("l1", "R", "10", "2026-10-30")}, []EngineBookJournal{bj("j1", "R", "10", "2026-10-29")})
	if len(p.Matches) != 0 {
		t.Fatalf("a key that includes the date does not match a different day: %v", p.Matches)
	}
}

func TestEngine_TolerancePassIsNotAnExactPass(t *testing.T) {
	p := PlanExactMatches(engRules(passTol),
		[]EngineBankLine{bl("l1", "R", "10", "2026-10-30")}, []EngineBookJournal{bj("j1", "R", "10", "2026-10-31")})
	if len(p.Matches) != 0 || len(p.Exceptions) != 0 {
		t.Fatalf("the exact engine never matches across dates: %v %v", p.Matches, p.Exceptions)
	}
}

// A line matched by an earlier pass is not available to a later one.
func TestEngine_PassOrderAndConsumption(t *testing.T) {
	p := PlanExactMatches(engRules(passKey, passAD),
		[]EngineBankLine{bl("l1", "R", "10", "2026-10-30"), bl("l2", "Q", "10", "2026-10-30")},
		[]EngineBookJournal{bj("j1", "R", "10", "2026-10-30")})
	got := matchPairs(p)
	if got["l1"] != "KEY>j1" || len(got) != 1 {
		t.Fatalf("j1 is consumed by the key pass; l2 must not be proposed against it: %v", got)
	}
}

func TestEngine_KeysCannotImitateEachOther(t *testing.T) {
	// "A|B" + 1 vs "A" + "B|1"-style collisions would match if parts were not length-prefixed.
	p := PlanExactMatches(engRules(passKey),
		[]EngineBankLine{bl("l1", "A|a=1", "5", "2026-10-30")}, []EngineBookJournal{bj("j1", "A", "5", "2026-10-30")})
	if len(p.Matches) != 0 {
		t.Fatalf("%v", p.Matches)
	}
}

// The plan depends only on the SET of candidates, never their order.
func TestEngine_DeterministicUnderShuffle(t *testing.T) {
	banks := []EngineBankLine{
		bl("l1", "A", "1", "2026-10-30"), bl("l2", "B", "2", "2026-10-30"), bl("l3", "B", "2", "2026-10-30"),
		bl("l4", "C", "3", "2026-10-30"), bl("l5", "", "4", "2026-10-30"), bl("l6", "D", "4", "2026-10-30"),
	}
	books := []EngineBookJournal{
		bj("j1", "A", "1", "2026-10-30"), bj("j2", "B", "2", "2026-10-30"), bj("j3", "C", "3", "2026-10-30"),
		bj("j4", "x", "4", "2026-10-30"), bj("j5", "x", "3", "2026-10-30"),
	}
	rules := engRules(passDup, passKey, passAD)
	want := PlanExactMatches(rules, banks, books)
	rng := rand.New(rand.NewSource(42))
	for i := 0; i < 200; i++ {
		b2 := append([]EngineBankLine(nil), banks...)
		j2 := append([]EngineBookJournal(nil), books...)
		rng.Shuffle(len(b2), func(i, k int) { b2[i], b2[k] = b2[k], b2[i] })
		rng.Shuffle(len(j2), func(i, k int) { j2[i], j2[k] = j2[k], j2[i] })
		if got := PlanExactMatches(rules, b2, j2); !reflect.DeepEqual(got, want) {
			t.Fatalf("order changed the plan:\n%v\n%v", got, want)
		}
	}
}

// No journal and no line appears in two matches, and a line is never both
// matched and excepted, whatever the input.
func TestEngine_NoDoubleUseProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	refs := []string{"", "A", "B", "C"}
	amts := []string{"1", "2", "3"}
	for n := 0; n < 300; n++ {
		var banks []EngineBankLine
		var books []EngineBookJournal
		for i := 0; i < rng.Intn(8); i++ {
			banks = append(banks, bl("l"+string(rune('a'+i)), refs[rng.Intn(4)], amts[rng.Intn(3)], "2026-10-30"))
		}
		for i := 0; i < rng.Intn(8); i++ {
			books = append(books, bj("j"+string(rune('a'+i)), refs[rng.Intn(4)], amts[rng.Intn(3)], "2026-10-30"))
		}
		p := PlanExactMatches(engRules(passDup, passKey, passAD), banks, books)
		lines, js := map[string]bool{}, map[string]bool{}
		for _, m := range p.Matches {
			if lines[m.LineID] || js[m.JournalID] {
				t.Fatalf("double use in %v", p.Matches)
			}
			lines[m.LineID], js[m.JournalID] = true, true
		}
		for _, e := range p.Exceptions {
			if lines[e.LineID] {
				t.Fatalf("line %s matched and excepted", e.LineID)
			}
		}
	}
}
