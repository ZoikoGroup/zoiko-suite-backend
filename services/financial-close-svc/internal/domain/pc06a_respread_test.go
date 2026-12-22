package domain

import (
	"errors"
	"math/rand"
	"reflect"
	"testing"
)

func mustPeriods(t *testing.T, start string, n int) []string {
	t.Helper()
	p, err := SchedulePeriods(start, n)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// The CTO directive's worked example (ZS-FIN-CTO-003 Q13): 2,400 less 300 over 9 months -> eight of 233.33, one of 233.36.
func TestComputeRespread_DirectiveExample(t *testing.T) {
	horizon := mustPeriods(t, "2026-01", 12)
	rec := []RecognizedPeriod{{"2026-01", 10000}, {"2026-02", 10000}, {"2026-03", 10000}}
	r, err := ComputeRespread(240000, horizon, rec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.RecognizedCents != 30000 || r.RemainingCents != 210000 || len(r.EligiblePeriods) != 9 || r.EligiblePeriods[0] != "2026-04" || r.EligiblePeriods[8] != "2026-12" {
		t.Fatalf("respread: %+v", r)
	}
	b := SpreadBasis{RecognizedPeriods: r.RecognizedPeriods, EligiblePeriods: r.EligiblePeriods, RemainingCents: r.RemainingCents}
	var sum int64
	for i, p := range r.EligiblePeriods {
		st, c := b.PeriodState(p)
		want := int64(23333)
		if i == 8 {
			want = 23336
		}
		if st != SpreadPeriodEligible || c != want {
			t.Fatalf("%s: %v %d, want %d", p, st, c, want)
		}
		sum += c
	}
	if sum+r.RecognizedCents != 240000 {
		t.Fatalf("sum %d", sum+r.RecognizedCents)
	}
	if st, _ := b.PeriodState("2026-02"); st != SpreadPeriodRecognizedBefore {
		t.Fatal("recognized period not reported as preserved")
	}
	if st, _ := b.PeriodState("2027-01"); st != SpreadPeriodNotEligible {
		t.Fatal("period beyond the horizon reported eligible")
	}
	if b.PeriodsToComplete() != 12 {
		t.Fatalf("periods to complete %d", b.PeriodsToComplete())
	}
}

func TestSpreadCents_RoundsHalfUpAndTheLastTakesTheRest(t *testing.T) {
	cases := []struct {
		remaining int64
		n         int
		base      int64
		last      int64
	}{
		{100, 3, 33, 34},   // 0.333.. rounds down; last 34
		{200, 3, 67, 66},   // 0.666.. rounds up; last absorbs a negative residual
		{5, 2, 3, 2},       // exactly half rounds up
		{100, 1, 100, 100}, // one period takes everything
		{-1, 1, -1, -1},    // not refused here: ComputeRespread refuses it
	}
	for _, c := range cases {
		if got := SpreadCents(c.remaining, c.n, 0); c.n > 1 && got != c.base {
			t.Errorf("%d/%d base %d want %d", c.remaining, c.n, got, c.base)
		}
		if got := SpreadCents(c.remaining, c.n, c.n-1); got != c.last {
			t.Errorf("%d/%d last %d want %d", c.remaining, c.n, got, c.last)
		}
	}
}

// Whatever the inputs, a re-spread that is accepted gives every eligible period a positive amount and sums, with the
// recognized amounts, to the revised total exactly.
func TestComputeRespread_SumsExactly(t *testing.T) {
	rng := rand.New(rand.NewSource(20261222))
	for i := 0; i < 5000; i++ {
		n := 1 + rng.Intn(36)
		horizon := mustPeriods(t, "2025-07", n)
		var rec []RecognizedPeriod
		for _, p := range horizon {
			if rng.Intn(3) == 0 {
				rec = append(rec, RecognizedPeriod{p, int64(rng.Intn(100000))})
			}
		}
		total := int64(rng.Intn(5000000))
		r, err := ComputeRespread(total, horizon, rec, func(p string) bool { return rng.Intn(10) == 0 })
		if err != nil {
			continue
		}
		sum := r.RecognizedCents
		for idx := range r.EligiblePeriods {
			c := SpreadCents(r.RemainingCents, len(r.EligiblePeriods), idx)
			if c <= 0 {
				t.Fatalf("non-positive amount %d (total %d, %+v)", c, total, r)
			}
			sum += c
		}
		if sum != total {
			t.Fatalf("sum %d != total %d (%+v)", sum, total, r)
		}
	}
}

func TestComputeRespread_RoutesToTheController(t *testing.T) {
	horizon := mustPeriods(t, "2026-01", 4)
	rec := []RecognizedPeriod{{"2026-01", 10000}, {"2026-02", 10000}}
	cases := []struct {
		name   string
		total  int64
		h      []string
		rec    []RecognizedPeriod
		closed func(string) bool
		want   error
	}{
		{"revised total below recognized", 15000, horizon, rec, nil, ErrRespreadBalanceNotSpreadable},
		{"revised total equal to recognized", 20000, horizon, rec, nil, ErrRespreadBalanceNotSpreadable},
		{"one cent over two periods", 20001, horizon, rec, nil, ErrRespreadBalanceNotSpreadable},
		{"recognized period dropped from the horizon", 50000, mustPeriods(t, "2026-01", 1), rec, nil, ErrRespreadRecognizedOutsideHorizon},
		{"recognized period before a moved start", 50000, mustPeriods(t, "2026-02", 4), rec, nil, ErrRespreadRecognizedOutsideHorizon},
		{"every remaining period recognized", 50000, mustPeriods(t, "2026-01", 2), rec, nil, ErrRespreadNoEligiblePeriods},
		{"every remaining period closed", 50000, horizon, rec, func(string) bool { return true }, ErrRespreadNoEligiblePeriods},
	}
	for _, c := range cases {
		if _, err := ComputeRespread(c.total, c.h, c.rec, c.closed); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v want %v", c.name, err, c.want)
		}
	}
	// Two cents over two periods is spreadable: one each.
	if r, err := ComputeRespread(20002, horizon, rec, nil); err != nil || r.RemainingCents != 2 {
		t.Fatalf("smallest spreadable balance: %+v %v", r, err)
	}
}

// A closed, unrecognized period carries nothing; a gap left by out-of-order recognition is eligible.
func TestComputeRespread_ClosedPeriodsAndGaps(t *testing.T) {
	horizon := mustPeriods(t, "2026-11", 4) // 2026-11 .. 2027-02, across a year end
	rec := []RecognizedPeriod{{"2026-12", 5000}}
	r, err := ComputeRespread(40000, horizon, rec, func(p string) bool { return p == "2027-01" })
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"2026-11", "2027-02"}; !reflect.DeepEqual(r.EligiblePeriods, want) || r.RemainingCents != 35000 {
		t.Fatalf("eligible %v remaining %d", r.EligiblePeriods, r.RemainingCents)
	}
}

func TestChangeClassAndPeriods(t *testing.T) {
	for _, c := range []string{"", ChangeClassEstimate, ChangeClassError, ChangeClassPolicy, ChangeClassUnspecified} {
		if !ValidChangeClass(c) {
			t.Errorf("%q refused", c)
		}
	}
	if ValidChangeClass("estimate_change") {
		t.Error("class is case-sensitive")
	}
	if _, err := SchedulePeriods("2026-13", 2); err == nil {
		t.Error("invalid start accepted")
	}
}
