package domain

import "time"

// CheckStatus is the outcome of one validation check.
type CheckStatus string

const (
	CheckPass        CheckStatus = "PASS"
	CheckFail        CheckStatus = "FAIL"
	CheckWarn        CheckStatus = "WARN"
	CheckNotRequired CheckStatus = "NOT_REQUIRED"
	// CheckUnavailable means the authority that decides could not be asked.
	// It is never reported as a pass.
	CheckUnavailable CheckStatus = "UNAVAILABLE"
)

// ValidationCheck is one line of a validation result.
type ValidationCheck struct {
	Code   string      `json:"code"`
	Status CheckStatus `json:"status"`
	Detail string      `json:"detail,omitempty"`
}

// BudgetPreview is the dry-run budget decision for one controlled category.
// Nothing was consumed to produce it.
type BudgetPreview struct {
	Category         string      `json:"category"`
	Amount           float64     `json:"amount"`
	CurrencyCode     string      `json:"currency_code"`
	Status           CheckStatus `json:"status"`
	Outcome          string      `json:"outcome,omitempty"` // ALLOWED | BLOCKED from spend-controls-svc
	Basis            string      `json:"basis,omitempty"`
	SpendPolicyID    string      `json:"spend_policy_id,omitempty"`
	ThresholdAmount  float64     `json:"threshold_amount,omitempty"`
	PriorConsumption float64     `json:"prior_consumption,omitempty"`
	ProjectedTotal   float64     `json:"projected_total,omitempty"`
	Detail           string      `json:"detail,omitempty"`
}

// ApprovalPreview says how approval would be routed under the configured rules.
type ApprovalPreview struct {
	ApprovalThreshold         float64 `json:"approval_threshold"`
	AboveThreshold            bool    `json:"above_threshold"`
	IndependentApproverNeeded bool    `json:"independent_approver_needed"`
	MakerChecker              bool    `json:"maker_checker"`
}

// ValidationResult is the answer to a dry-run of "could this be submitted now".
// It changes nothing: no status, no budget consumption, no event.
type ValidationResult struct {
	RequestID      string            `json:"request_id"`
	Version        int               `json:"version"`
	Status         RequestStatus     `json:"status"`
	EvaluatedAt    time.Time         `json:"evaluated_at"`
	ReadyToSubmit  bool              `json:"ready_to_submit"`
	Checks         []ValidationCheck `json:"checks"`
	Budget         []BudgetPreview   `json:"budget"`
	Approval       ApprovalPreview   `json:"approval"`
	ControlledCats []string          `json:"controlled_categories"`
}

// PO states reported next to a requisition. Anything else is the purchase
// order's own status (DRAFT, PENDING_APPROVAL, APPROVED, ISSUED, ...).
const (
	POStateNotIssued   = "NOT_ISSUED"
	POStateUnavailable = "UNAVAILABLE"
	POStateRestricted  = "RESTRICTED"
)

// POState is the purchase-order position of one requisition, read from
// purchase-order-svc, which owns it.
type POState struct {
	State           string  `json:"state"`
	PurchaseOrderID *string `json:"purchase_order_id,omitempty"`
	PONumber        *string `json:"po_number,omitempty"`
}
