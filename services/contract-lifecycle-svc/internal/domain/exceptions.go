package domain

// ExceptionCode names one thing wrong, or waiting, on a commercial row. Each is
// derived from a fact another axis already reports; none is stored, so none can
// drift from the source it came from.
type ExceptionCode string

const (
	ExceptionRenewalPastEnd       ExceptionCode = "RENEWAL_PAST_END"
	ExceptionRenewalNoticePassed  ExceptionCode = "RENEWAL_NOTICE_PASSED"
	ExceptionDeliveryException    ExceptionCode = "DELIVERY_EXCEPTION"
	ExceptionDeliveryAtRisk       ExceptionCode = "DELIVERY_AT_RISK"
	ExceptionVariationNeedsDecide ExceptionCode = "VARIATION_AWAITING_DECISION"
	ExceptionVariationNotApplied  ExceptionCode = "VARIATION_APPROVED_NOT_APPLIED"
)

// Exception is one derived exception. Severity is "critical" for something that
// has already gone wrong, "warning" for something at risk or waiting on a person.
type Exception struct {
	Code     ExceptionCode `json:"code"`
	Severity string        `json:"severity"`
	Detail   string        `json:"detail"`
}

// VariationPosition is the variation axis of a commercial row. Available is
// false when the variation table could not be read, which is not the same as
// having none.
type VariationPosition struct {
	Available bool `json:"available"`
	VariationSummary
}

// NextAction is the one thing a person should do next on a row, in a fixed
// order of precedence, or nil when nothing is pending. It names an action; it
// does not assign an owner, because no owner model exists for it.
type NextAction struct {
	Code   string `json:"code"`
	Label  string `json:"label"`
	Reason string `json:"reason"`
}

// ComputeExceptions derives the exceptions for a row. Unavailable axes produce
// no exception: not being able to read a source is shown on that axis, not
// turned into a finding about the contract.
func ComputeExceptions(r RenewalPosition, d DeliveryPosition, v VariationPosition) []Exception {
	out := []Exception{}
	switch r.State {
	case RenewalPastEnd:
		out = append(out, Exception{ExceptionRenewalPastEnd, "critical", "the end date has passed and the contract is still in force"})
	case RenewalNoticePassed:
		out = append(out, Exception{ExceptionRenewalNoticePassed, "critical", "the notice deadline has passed before a renewal decision"})
	}
	switch d.State {
	case DeliveryException:
		out = append(out, Exception{ExceptionDeliveryException, "critical", "one or more obligations are overdue"})
	case DeliveryAtRisk:
		out = append(out, Exception{ExceptionDeliveryAtRisk, "warning", "an open obligation carries high or critical risk"})
	}
	if v.Available {
		if v.Proposed > 0 {
			out = append(out, Exception{ExceptionVariationNeedsDecide, "warning", "a proposed variation is waiting for a decision"})
		}
		if v.Approved > 0 {
			out = append(out, Exception{ExceptionVariationNotApplied, "warning", "an approved variation has not been applied to the contract"})
		}
	}
	return out
}

// ComputeNextAction picks the first pending item in this order: past end,
// notice passed, delivery exception, approved variation to apply, variation to
// decide, renewal decision due, delivery at risk.
func ComputeNextAction(r RenewalPosition, d DeliveryPosition, v VariationPosition) *NextAction {
	switch {
	case r.State == RenewalPastEnd:
		return &NextAction{"RENEW_OR_CLOSE", "Renew or close out the contract", "the end date has passed"}
	case r.State == RenewalNoticePassed:
		return &NextAction{"DECIDE_RENEWAL", "Decide renewal now", "the notice deadline has passed"}
	case d.State == DeliveryException:
		return &NextAction{"RESOLVE_DELIVERY", "Resolve overdue obligations", "obligations are overdue"}
	case v.Available && v.Approved > 0:
		return &NextAction{"APPLY_VARIATION", "Apply the approved variation", "approval has not changed the contract"}
	case v.Available && v.Proposed > 0:
		return &NextAction{"DECIDE_VARIATION", "Decide the proposed variation", "a variation is waiting"}
	case r.State == RenewalUpcoming:
		return &NextAction{"PREPARE_RENEWAL", "Prepare the renewal decision", "the notice deadline is approaching"}
	case d.State == DeliveryAtRisk:
		return &NextAction{"REVIEW_DELIVERY_RISK", "Review delivery risk", "an open obligation is high or critical risk"}
	}
	return nil
}
