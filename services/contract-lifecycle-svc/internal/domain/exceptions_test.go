package domain

import "testing"

func codes(es []Exception) []ExceptionCode {
	var out []ExceptionCode
	for _, e := range es {
		out = append(out, e.Code)
	}
	return out
}

func TestExceptions_NoneWhenClean(t *testing.T) {
	r, d, v := RenewalPosition{State: RenewalOpenEnded}, DeliveryPosition{State: DeliveryOnTrack}, VariationPosition{Available: true}
	if es := ComputeExceptions(r, d, v); len(es) != 0 {
		t.Fatalf("expected none, got %v", codes(es))
	}
	if ComputeNextAction(r, d, v) != nil {
		t.Fatal("expected no next action")
	}
}

func TestExceptions_UnavailableAxesAreNotFindings(t *testing.T) {
	es := ComputeExceptions(RenewalPosition{State: RenewalOpenEnded}, DeliveryPosition{State: DeliveryUnavailable},
		VariationPosition{Available: false, VariationSummary: VariationSummary{Proposed: 2}})
	if len(es) != 0 {
		t.Fatalf("an unreadable axis must not create exceptions, got %v", codes(es))
	}
}

func TestExceptions_AllRaisedAndNextActionPrecedence(t *testing.T) {
	v := VariationPosition{Available: true, VariationSummary: VariationSummary{Proposed: 1, Approved: 1}}
	r, d := RenewalPosition{State: RenewalNoticePassed}, DeliveryPosition{State: DeliveryException}
	if n := len(ComputeExceptions(r, d, v)); n != 4 {
		t.Fatalf("expected 4 exceptions, got %d", n)
	}
	if a := ComputeNextAction(r, d, v); a == nil || a.Code != "DECIDE_RENEWAL" {
		t.Fatalf("notice passed should come first, got %+v", a)
	}
	if a := ComputeNextAction(RenewalPosition{State: RenewalPastEnd}, d, v); a.Code != "RENEW_OR_CLOSE" {
		t.Fatalf("past end should outrank notice passed, got %s", a.Code)
	}
	if a := ComputeNextAction(RenewalPosition{State: RenewalOpenEnded}, DeliveryPosition{State: DeliveryOnTrack}, v); a.Code != "APPLY_VARIATION" {
		t.Fatalf("apply should outrank decide, got %s", a.Code)
	}
}
