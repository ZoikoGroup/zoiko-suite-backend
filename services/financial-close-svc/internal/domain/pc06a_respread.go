package domain

import (
	"fmt"
	"time"
)

// Re-spread of a schedule that already has recognized periods (CTO directive ZS-FIN-CTO-003 Q13, "qualified option A";
// tracker PC-06a).
//
// For a genuine change in estimate under a straight-line policy, the periods already recognized are preserved exactly as
// posted. The revised authorized total, less what was recognized, is spread evenly over the remaining eligible periods; the
// last eligible period absorbs the rounding residual. Worked example from the directive: total 2,400, 300 recognized, 9
// eligible periods: 2,100 / 9 = 233.33, so eight periods of 233.33 and a last one of 233.36.
//
// All arithmetic is in integer cents (the money columns are NUMERIC(18,2)), never floating point.
//
// What is NOT re-spread, and goes to the Controller instead (ErrScheduleChangeRoutedToController and the Respread errors):
// a correction of an error, a change of policy, a revised balance that is not positive or cannot give every eligible period
// a positive amount, a schedule with no eligible period left, and a recognized period outside the new horizon. The schedules
// of this service are straight-line only (no spread-method column exists), so "a non-straight-line rule" cannot arise until
// one is added; that addition must route its schedules to the Controller here.

// Why a change was made. Only a change in estimate may be re-spread after recognition began.
const (
	ChangeClassEstimate    = "ESTIMATE_CHANGE"
	ChangeClassError       = "ERROR_CORRECTION"
	ChangeClassPolicy      = "POLICY_CHANGE"
	ChangeClassUnspecified = "UNSPECIFIED"
)

// ValidChangeClass reports whether c is one of the recognized classes; "" means the caller did not say.
func ValidChangeClass(c string) bool {
	switch c {
	case "", ChangeClassEstimate, ChangeClassError, ChangeClassPolicy, ChangeClassUnspecified:
		return true
	}
	return false
}

const (
	// ErrScheduleChangeRoutedToController: after recognition began, only a declared change in estimate is re-spread.
	ErrScheduleChangeRoutedToController = errorString("a schedule with recognized periods is re-spread only for a change in estimate (change_class ESTIMATE_CHANGE); an error correction, a policy change or an unclassified change is decided by the Controller")
	// ErrRespreadBalanceNotSpreadable: the revised total leaves nothing, or too little, to spread.
	ErrRespreadBalanceNotSpreadable = errorString("the revised total less the amount already recognized is not enough to give every remaining period a positive amount; the Controller decides how to correct it")
	// ErrRespreadNoEligiblePeriods: no period is left to carry the remaining balance.
	ErrRespreadNoEligiblePeriods = errorString("no eligible period remains to carry the revised balance; the Controller decides how to settle it")
	// ErrRespreadRecognizedOutsideHorizon: a recognized period lies outside the revised period count.
	ErrRespreadRecognizedOutsideHorizon = errorString("a recognized period lies outside the revised period count; recognized periods cannot be removed")
)

// RecognizedPeriod is one period recognized before the amendment, with the amount posted.
type RecognizedPeriod struct {
	Period string
	Cents  int64
}

// Respread is the result of ComputeRespread: what is preserved and what is left to spread.
type Respread struct {
	RecognizedCents   int64
	RecognizedPeriods []string // in the order given
	EligiblePeriods   []string // chronological; the last absorbs the residual
	RemainingCents    int64
}

// SchedulePeriods returns the count consecutive fiscal periods ('YYYY-MM') from start.
func SchedulePeriods(start string, count int) ([]string, error) {
	s, err := time.Parse("2006-01", start)
	if err != nil {
		return nil, fmt.Errorf("start fiscal period %q: %w", start, err)
	}
	out := make([]string, count)
	for i := range out {
		out[i] = s.AddDate(0, i, 0).Format("2006-01")
	}
	return out, nil
}

// ComputeRespread decides the periods and balance of a re-spread. totalCents is the revised authorized total; horizon is
// every period of the revised schedule (SchedulePeriods); recognized are the instances already recorded; closed reports a
// period that can no longer take a close journal (it is not eligible, and, being unrecognized, it carries nothing).
func ComputeRespread(totalCents int64, horizon []string, recognized []RecognizedPeriod, closed func(period string) bool) (Respread, error) {
	var r Respread
	inHorizon := make(map[string]bool, len(horizon))
	for _, p := range horizon {
		inHorizon[p] = true
	}
	done := make(map[string]bool, len(recognized))
	for _, rp := range recognized {
		if !inHorizon[rp.Period] {
			return r, ErrRespreadRecognizedOutsideHorizon
		}
		done[rp.Period] = true
		r.RecognizedCents += rp.Cents
		r.RecognizedPeriods = append(r.RecognizedPeriods, rp.Period)
	}
	for _, p := range horizon {
		if done[p] || (closed != nil && closed(p)) {
			continue
		}
		r.EligiblePeriods = append(r.EligiblePeriods, p)
	}
	if len(r.EligiblePeriods) == 0 {
		return r, ErrRespreadNoEligiblePeriods
	}
	r.RemainingCents = totalCents - r.RecognizedCents
	if r.RemainingCents <= 0 {
		return r, ErrRespreadBalanceNotSpreadable
	}
	// Every period, the last included, must get a positive amount.
	if SpreadCents(r.RemainingCents, len(r.EligiblePeriods), len(r.EligiblePeriods)-1) <= 0 {
		return r, ErrRespreadBalanceNotSpreadable
	}
	return r, nil
}

// SpreadCents is the amount of eligible period number idx (0-based) of n carrying remaining cents: remaining/n rounded half
// up to the cent for all but the last, and the last takes what is left, so the amounts sum to remaining exactly.
func SpreadCents(remaining int64, n, idx int) int64 {
	base := (remaining*2 + int64(n)) / (2 * int64(n))
	if idx == n-1 {
		return remaining - base*int64(n-1)
	}
	return base
}

// SpreadBasis is the approved re-spread a schedule currently recognizes by: it is the decision columns of the APPROVED
// amendment whose ScheduleVersion the schedule is at.
type SpreadBasis struct {
	ScheduleVersion   int
	RecognizedPeriods []string
	EligiblePeriods   []string
	RemainingCents    int64
}

// SpreadPeriodState tells how a period relates to a SpreadBasis.
type SpreadPeriodState int

const (
	SpreadPeriodEligible SpreadPeriodState = iota
	SpreadPeriodRecognizedBefore
	SpreadPeriodNotEligible
)

// PeriodState classifies period; for an eligible one it also returns the amount in cents.
func (b *SpreadBasis) PeriodState(period string) (SpreadPeriodState, int64) {
	for i, p := range b.EligiblePeriods {
		if p == period {
			return SpreadPeriodEligible, SpreadCents(b.RemainingCents, len(b.EligiblePeriods), i)
		}
	}
	for _, p := range b.RecognizedPeriods {
		if p == period {
			return SpreadPeriodRecognizedBefore, 0
		}
	}
	return SpreadPeriodNotEligible, 0
}

// PeriodsToComplete is how many recognition instances finish the schedule under this basis.
func (b *SpreadBasis) PeriodsToComplete() int {
	return len(b.RecognizedPeriods) + len(b.EligiblePeriods)
}
