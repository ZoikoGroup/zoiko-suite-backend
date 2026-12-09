package domain

import "time"

// RenewalState says where a contract stands against its end date and notice
// deadline. It is derived from the contract's own recorded facts; nothing here
// is stored, so it cannot drift from the contract.
type RenewalState string

const (
	// RenewalClosed: the contract has ended (TERMINATED, EXPIRED, ARCHIVED).
	RenewalClosed RenewalState = "CLOSED"
	// RenewalOpenEnded: no end date is recorded, so nothing is due.
	RenewalOpenEnded RenewalState = "OPEN_ENDED"
	// RenewalUpcoming: the end date is ahead and the notice deadline (if one
	// can be computed) has not been reached.
	RenewalUpcoming RenewalState = "UPCOMING"
	// RenewalNoticePassed: the notice deadline has passed and the contract has
	// not yet ended. With auto_renew set this is the point after which it
	// renews unless a notice was already given.
	RenewalNoticePassed RenewalState = "NOTICE_PASSED"
	// RenewalPastEnd: the end date has passed but the contract is still not
	// marked EXPIRED, TERMINATED or ARCHIVED. Someone has to decide.
	RenewalPastEnd RenewalState = "PAST_END"
)

// RenewalBasis names how the deadline was computed. Jurisdiction- and
// contract-specific notice rules need Legal sign-off (spec decision D06), so
// the figure is a calendar-day count only and says so.
const RenewalBasis = "calendar days before effective_to; not adjusted for jurisdiction or business days"

// RenewalPosition is the renewal view of one contract on one day.
type RenewalPosition struct {
	State     RenewalState `json:"state"`
	EndDate   *string      `json:"end_date,omitempty"`
	AutoRenew bool         `json:"auto_renew"`
	// NoticeDays is the contract's configured notice period; nil means none was
	// recorded, in which case no deadline is computed.
	NoticeDays     *int    `json:"notice_days,omitempty"`
	NoticeDeadline *string `json:"notice_deadline,omitempty"`
	// DaysToEnd is negative once the end date has passed.
	DaysToEnd *int `json:"days_to_end,omitempty"`
	// DaysToNotice is negative once the notice deadline has passed.
	DaysToNotice *int   `json:"days_to_notice,omitempty"`
	Basis        string `json:"basis"`
}

const dateLayout = "2006-01-02"

func daysBetween(from, to time.Time) int {
	return int(to.Sub(from).Hours() / 24)
}

// ComputeRenewal derives the renewal position of c as of now (UTC calendar
// day). It never guesses: with no end date there is no deadline, and with no
// notice period recorded there is no notice deadline.
func ComputeRenewal(c Contract, now time.Time) RenewalPosition {
	p := RenewalPosition{AutoRenew: c.AutoRenew, NoticeDays: c.RenewalNoticeDays, Basis: RenewalBasis}
	if c.Status.IsFinal() {
		p.State = RenewalClosed
		return p
	}
	if c.EffectiveTo == nil || *c.EffectiveTo == "" {
		p.State = RenewalOpenEnded
		return p
	}
	end, err := time.Parse(dateLayout, *c.EffectiveTo)
	if err != nil {
		// A malformed stored date is reported as open-ended rather than invented
		// into a deadline; the raw value is not echoed back.
		p.State = RenewalOpenEnded
		return p
	}
	today := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day(), 0, 0, 0, 0, time.UTC)
	endStr := end.Format(dateLayout)
	p.EndDate = &endStr
	toEnd := daysBetween(today, end)
	p.DaysToEnd = &toEnd

	if c.RenewalNoticeDays != nil && *c.RenewalNoticeDays >= 0 {
		deadline := end.AddDate(0, 0, -*c.RenewalNoticeDays)
		ds := deadline.Format(dateLayout)
		p.NoticeDeadline = &ds
		toNotice := daysBetween(today, deadline)
		p.DaysToNotice = &toNotice
	}

	switch {
	case toEnd < 0:
		p.State = RenewalPastEnd
	case p.DaysToNotice != nil && *p.DaysToNotice < 0:
		p.State = RenewalNoticePassed
	default:
		p.State = RenewalUpcoming
	}
	return p
}

// CommercialRow is one line of the commercial register: a contract (the
// commitment) with the axes that are read from the service that owns each.
// Axes are independent: executed does not mean delivered, renewed or billed.
type CommercialRow struct {
	Contract Contract        `json:"contract"`
	Renewal  RenewalPosition `json:"renewal"`
	// Delivery is always present: UNAVAILABLE says the obligation service could
	// not be read, which is different from NO_COMMITMENTS.
	Delivery DeliveryPosition `json:"delivery"`
	// Variations is the variation axis; Available=false means it could not be read.
	Variations VariationPosition `json:"variations"`
	// Supplier is what has been ordered under the contract and how far receipt and
	// invoicing have got, read from purchase-order-svc. Available=false means it
	// could not be read.
	Supplier SupplierPosition `json:"supplier"`
	// Exceptions and NextAction are derived from the axes above, never stored.
	Exceptions []Exception `json:"exceptions"`
	NextAction *NextAction `json:"next_action"`
}

// DeliveryState is the delivery position of a contract, derived from the
// obligations recorded against it in obligation-tracking-svc, which owns them.
type DeliveryState string

const (
	// DeliveryNoCommitments: no obligation is recorded against the contract.
	// That is not "on track": nothing is being tracked.
	DeliveryNoCommitments DeliveryState = "NO_COMMITMENTS"
	DeliveryOnTrack       DeliveryState = "ON_TRACK"
	DeliveryAtRisk        DeliveryState = "AT_RISK"
	DeliveryException     DeliveryState = "EXCEPTION"
	DeliveryComplete      DeliveryState = "COMPLETE"
	// DeliveryUnavailable: the obligation service could not be read.
	DeliveryUnavailable DeliveryState = "UNAVAILABLE"
)

// DeliveryBasis states what the position is built from. There is no SLA or
// service-level model behind it.
const DeliveryBasis = "recorded obligations: overdue is an exception, high or critical open risk is at risk; no SLA model"

// ObligationRollup is one contract's obligation position as obligation-tracking-svc
// reports it.
type ObligationRollup struct {
	Total           int     `json:"total"`
	Open            int     `json:"open"`
	Overdue         int     `json:"overdue"`
	NextDueDate     *string `json:"next_due_date,omitempty"`
	HighestOpenRisk string  `json:"highest_open_risk,omitempty"`
}

// DeliveryPosition is the delivery axis of a commercial row.
type DeliveryPosition struct {
	State           DeliveryState `json:"state"`
	Total           int           `json:"total_obligations"`
	Open            int           `json:"open_obligations"`
	Overdue         int           `json:"overdue_obligations"`
	NextDueDate     *string       `json:"next_due_date,omitempty"`
	HighestOpenRisk string        `json:"highest_open_risk,omitempty"`
	Basis           string        `json:"basis"`
	// Detail explains an UNAVAILABLE position.
	Detail string `json:"detail,omitempty"`
}

// ComputeDelivery derives the delivery position. r is nil when the obligation
// service holds no obligation for the contract.
func ComputeDelivery(r *ObligationRollup) DeliveryPosition {
	if r == nil || r.Total == 0 {
		return DeliveryPosition{State: DeliveryNoCommitments, Basis: DeliveryBasis}
	}
	p := DeliveryPosition{
		Total: r.Total, Open: r.Open, Overdue: r.Overdue,
		NextDueDate: r.NextDueDate, HighestOpenRisk: r.HighestOpenRisk, Basis: DeliveryBasis,
	}
	switch {
	case r.Overdue > 0:
		p.State = DeliveryException
	case r.Open == 0:
		p.State = DeliveryComplete
	case r.HighestOpenRisk == "HIGH" || r.HighestOpenRisk == "CRITICAL":
		p.State = DeliveryAtRisk
	default:
		p.State = DeliveryOnTrack
	}
	return p
}

// DeliveryUnavailablePosition is the answer when the obligation service could not be read.
func DeliveryUnavailablePosition(detail string) DeliveryPosition {
	return DeliveryPosition{State: DeliveryUnavailable, Basis: DeliveryBasis, Detail: detail}
}
