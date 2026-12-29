package domain

import (
	"math/rand"
	"reflect"
	"testing"

	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

func wc(id, amt, date string) WindowCandidate {
	return WindowCandidate{JournalID: id, Amount: exact.Must(amt), Currency: "GBP", Date: date}
}

var tolPass = MatchingPass{ID: "TOL", Kind: PassDateTolerance, Action: PassActionPropose}

func TestWindowBounds(t *testing.T) {
	from, to, err := WindowBounds("2026-11-30", 3)
	if err != nil || from != "2026-11-27" || to != "2026-11-30" {
		t.Fatalf("%s %s %v", from, to, err)
	}
	// Across a month and a leap day.
	if f, _, _ := WindowBounds("2028-03-02", 3); f != "2028-02-28" {
		t.Fatalf("leap: %s", f)
	}
	for _, bad := range []int{0, -1, MaxToleranceWindowDays + 1} {
		if _, _, err := WindowBounds("2026-11-30", bad); err == nil {
			t.Fatalf("%d days must be refused", bad)
		}
	}
	if _, _, err := WindowBounds("30/11/2026", 2); err == nil {
		t.Fatal("a malformed date must be refused")
	}
}

func TestTolerance_UniqueEarlierCandidateIsProposed(t *testing.T) {
	p := PlanToleranceMatches(tolPass, 3, []EngineBankLine{bl("l1", "x", "100", "2026-11-30")}, []WindowCandidate{wc("j1", "100.00", "2026-11-28")})
	if len(p.Matches) != 1 || p.Matches[0].Confidence != ConfidenceWithinTolerance || !p.Matches[0].FromWindow || p.Matches[0].Kind != PassDateTolerance {
		t.Fatalf("%+v", p)
	}
}

func TestTolerance_BoundariesAndDirection(t *testing.T) {
	banks := []EngineBankLine{bl("l1", "x", "100", "2026-11-30")}
	for name, c := range map[string]WindowCandidate{
		"same day belongs to the exact passes": wc("j1", "100", "2026-11-30"),
		"a later day is future evidence":       wc("j1", "100", "2026-12-01"),
		"one day beyond the tolerance":         wc("j1", "100", "2026-11-26"),
		"other amount":                         wc("j1", "100.01", "2026-11-29"),
	} {
		if p := PlanToleranceMatches(tolPass, 3, banks, []WindowCandidate{c}); len(p.Matches) != 0 || len(p.Exceptions) != 0 {
			t.Errorf("%s: %+v", name, p)
		}
	}
	// The edge of the window is inside it.
	if p := PlanToleranceMatches(tolPass, 3, banks, []WindowCandidate{wc("j1", "100", "2026-11-27")}); len(p.Matches) != 1 {
		t.Fatalf("exactly N days earlier matches: %+v", p)
	}
	usd := wc("j1", "100", "2026-11-29")
	usd.Currency = "USD"
	if p := PlanToleranceMatches(tolPass, 3, banks, []WindowCandidate{usd}); len(p.Matches) != 0 {
		t.Fatal("a different currency never matches")
	}
}

func TestTolerance_AmbiguityIsNeverPicked(t *testing.T) {
	// Two journals for one line.
	p := PlanToleranceMatches(tolPass, 3, []EngineBankLine{bl("l1", "x", "100", "2026-11-30")},
		[]WindowCandidate{wc("j1", "100", "2026-11-29"), wc("j2", "100", "2026-11-28")})
	if len(p.Matches) != 0 || len(p.Exceptions) != 1 || p.Exceptions[0].Code != EngineReasonAmbiguousMatch {
		t.Fatalf("%+v", p)
	}
	// Two lines for one journal.
	p = PlanToleranceMatches(tolPass, 3, []EngineBankLine{bl("l1", "x", "100", "2026-11-30"), bl("l2", "y", "100", "2026-11-30")},
		[]WindowCandidate{wc("j1", "100", "2026-11-29")})
	if len(p.Matches) != 0 || len(p.Exceptions) != 2 {
		t.Fatalf("%+v", p)
	}
}

func TestTolerance_ZeroAndOversizeToleranceDoNothing(t *testing.T) {
	banks, cands := []EngineBankLine{bl("l1", "x", "100", "2026-11-30")}, []WindowCandidate{wc("j1", "100", "2026-11-29")}
	for _, d := range []int{0, -2, MaxToleranceWindowDays + 1} {
		if p := PlanToleranceMatches(tolPass, d, banks, cands); len(p.Matches) != 0 || len(p.SkippedPasses) != 1 {
			t.Fatalf("%d: %+v", d, p)
		}
	}
}

func TestTolerance_DeterministicUnderShuffle(t *testing.T) {
	banks := []EngineBankLine{bl("l1", "a", "10", "2026-11-30"), bl("l2", "b", "20", "2026-11-30"), bl("l3", "c", "20", "2026-11-30"), bl("l4", "d", "30", "2026-11-30")}
	cands := []WindowCandidate{wc("j1", "10", "2026-11-29"), wc("j2", "20", "2026-11-28"), wc("j3", "30", "2026-11-29"), wc("j4", "30", "2026-11-28")}
	want := PlanToleranceMatches(tolPass, 3, append([]EngineBankLine(nil), banks...), append([]WindowCandidate(nil), cands...))
	rng := rand.New(rand.NewSource(5))
	for i := 0; i < 200; i++ {
		b := append([]EngineBankLine(nil), banks...)
		c := append([]WindowCandidate(nil), cands...)
		rng.Shuffle(len(b), func(i, k int) { b[i], b[k] = b[k], b[i] })
		rng.Shuffle(len(c), func(i, k int) { c[i], c[k] = c[k], c[i] })
		if got := PlanToleranceMatches(tolPass, 3, b, c); !reflect.DeepEqual(got, want) {
			t.Fatalf("order changed the plan: %+v vs %+v", got, want)
		}
	}
}

func wi(rec, journal, amt, date, status string) WindowItem {
	return WindowItem{RecordID: rec, JournalID: journal, Reference: "R", AccountCode: "1000", Amount: exact.Must(amt), Currency: "GBP",
		TransactionDate: date, JournalStatus: status}
}

func TestWindowCandidates_Exclusions(t *testing.T) {
	asOf := wi("r2", "J2", "50", "2026-11-29", "FINALIZED")
	asOf.InAsOf = true
	reversal := wi("r4", "J4", "-70", "2026-11-29", "FINALIZED")
	reversal.ReversalOf = "J3"
	items := []WindowItem{
		wi("r1", "J1", "100", "2026-11-29", "FINALIZED"), // offered
		asOf, // also in the as-of population
		wi("r3", "J3", "70", "2026-11-28", "REVERSED"), // reversed
		reversal,                               // a reversal of another
		wi("r5", "J5", "40", "2026-11-28", ""), // unknown status: fail closed
		wi("r6", "J6", "60", "2026-11-28", "FINALIZED"),
		wi("r7", "J6", "-60", "2026-11-28", "FINALIZED"), // nets to zero
		wi("r8", "J8", "15", "2026-11-27", "FINALIZED"),  // held by a live item
		wi("r9", "J9", "5", "2026-11-27", "FINALIZED"),
		wi("r10", "J9", "5", "2026-11-26", "FINALIZED"), // two dates: ambiguous journal
	}
	got := WindowCandidates(items, map[string]bool{"j8": true})
	if len(got) != 1 || got[0].JournalID != "j1" || got[0].Amount.String() != "100" || got[0].Date != "2026-11-29" {
		t.Fatalf("%+v", got)
	}
}

func TestWindowCandidates_NetsAJournalsCashLines(t *testing.T) {
	got := WindowCandidates([]WindowItem{wi("r1", "J1", "60", "2026-11-29", "FINALIZED"), wi("r2", "J1", "40", "2026-11-29", "FINALIZED")}, nil)
	if len(got) != 1 || got[0].Amount.String() != "100" {
		t.Fatalf("%+v", got)
	}
}

func TestWindowHash_StableAndSensitive(t *testing.T) {
	w := CandidateWindow{CashAccountCode: "1000", DateFrom: "2026-11-27", DateTo: "2026-11-30",
		Items: []WindowItem{wi("r2", "J2", "5", "2026-11-28", "FINALIZED"), wi("r1", "J1", "100.0", "2026-11-29", "FINALIZED")}}
	h := w.Hash()
	w2 := w
	w2.Items = []WindowItem{w.Items[1], w.Items[0]}
	if w2.Hash() != h {
		t.Fatal("record order must not change the hash")
	}
	w3 := w
	w3.Items = append([]WindowItem(nil), w.Items...)
	w3.Items[0].Amount = exact.Must("5.01")
	if w3.Hash() == h {
		t.Fatal("a changed amount must change the hash")
	}
	w4 := w
	w4.Items = append([]WindowItem(nil), w.Items...)
	w4.Items[0].JournalStatus = "REVERSED"
	if w4.Hash() == h {
		t.Fatal("a changed status must change the hash")
	}
}
