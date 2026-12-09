package domain

import (
	"testing"
	"time"
)

func strp(s string) *string { return &s }
func intp(i int) *int       { return &i }

var today = time.Date(2026, 12, 9, 15, 30, 0, 0, time.UTC)

func TestComputeRenewal(t *testing.T) {
	cases := []struct {
		name       string
		c          Contract
		state      RenewalState
		daysToEnd  *int
		daysNotice *int
	}{
		{"closed contract", Contract{Status: ContractStatusTerminated, EffectiveTo: strp("2027-01-01")}, RenewalClosed, nil, nil},
		{"open ended", Contract{Status: ContractStatusEffective}, RenewalOpenEnded, nil, nil},
		{"malformed end date is not invented into a deadline", Contract{Status: ContractStatusEffective, EffectiveTo: strp("soon")}, RenewalOpenEnded, nil, nil},
		{"upcoming without a notice period", Contract{Status: ContractStatusEffective, EffectiveTo: strp("2027-03-10")}, RenewalUpcoming, intp(91), nil},
		{"upcoming before the notice deadline", Contract{Status: ContractStatusEffective, EffectiveTo: strp("2027-03-10"), RenewalNoticeDays: intp(30)}, RenewalUpcoming, intp(91), intp(61)},
		{"notice deadline is today, not passed", Contract{Status: ContractStatusEffective, EffectiveTo: strp("2027-01-08"), RenewalNoticeDays: intp(30)}, RenewalUpcoming, intp(30), intp(0)},
		{"notice deadline passed", Contract{Status: ContractStatusEffective, EffectiveTo: strp("2026-12-20"), RenewalNoticeDays: intp(30), AutoRenew: true}, RenewalNoticePassed, intp(11), intp(-19)},
		{"end date today is not past", Contract{Status: ContractStatusExecuted, EffectiveTo: strp("2026-12-09")}, RenewalUpcoming, intp(0), nil},
		{"past end but not marked expired", Contract{Status: ContractStatusEffective, EffectiveTo: strp("2026-12-01")}, RenewalPastEnd, intp(-8), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ComputeRenewal(tc.c, today)
			if got.State != tc.state {
				t.Fatalf("state: want %s, got %s", tc.state, got.State)
			}
			if !eqInt(got.DaysToEnd, tc.daysToEnd) || !eqInt(got.DaysToNotice, tc.daysNotice) {
				t.Fatalf("days: want end=%v notice=%v, got end=%v notice=%v", tc.daysToEnd, tc.daysNotice, got.DaysToEnd, got.DaysToNotice)
			}
			if got.Basis != RenewalBasis {
				t.Fatal("the calendar-day basis must always be stated")
			}
		})
	}
}

func eqInt(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func TestComputeDelivery(t *testing.T) {
	due := "2027-01-05"
	cases := []struct {
		name string
		r    *ObligationRollup
		want DeliveryState
	}{
		{"nothing recorded is not on track", nil, DeliveryNoCommitments},
		{"zero total is nothing recorded", &ObligationRollup{}, DeliveryNoCommitments},
		{"overdue is an exception", &ObligationRollup{Total: 3, Open: 2, Overdue: 1, HighestOpenRisk: "LOW"}, DeliveryException},
		{"overdue outranks high risk", &ObligationRollup{Total: 2, Open: 2, Overdue: 1, HighestOpenRisk: "CRITICAL"}, DeliveryException},
		{"high open risk is at risk", &ObligationRollup{Total: 2, Open: 1, HighestOpenRisk: "HIGH"}, DeliveryAtRisk},
		{"critical open risk is at risk", &ObligationRollup{Total: 1, Open: 1, HighestOpenRisk: "CRITICAL"}, DeliveryAtRisk},
		{"open and low risk is on track", &ObligationRollup{Total: 2, Open: 1, NextDueDate: &due, HighestOpenRisk: "MEDIUM"}, DeliveryOnTrack},
		{"all closed is complete", &ObligationRollup{Total: 4, Open: 0}, DeliveryComplete},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ComputeDelivery(tc.r)
			if got.State != tc.want {
				t.Fatalf("want %s, got %s", tc.want, got.State)
			}
			if got.Basis != DeliveryBasis {
				t.Fatal("the basis (no SLA model) must always be stated")
			}
		})
	}
}
