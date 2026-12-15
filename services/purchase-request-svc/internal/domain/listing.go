package domain

import "time"

// MaxListLimit caps an explicit page size. Paging is opt-in: a list request
// with no limit returns every match, as it always did, so existing clients are
// not silently truncated.
const MaxListLimit = 200

// DefaultExpiryWindowDays is the "expiring soon" window when none is given.
const DefaultExpiryWindowDays = 7

// RequestSummary is the aggregate behind the Purchase Requests tiles. Counts
// cover the caller's tenant (and legal entity, when given).
type RequestSummary struct {
	Total    int                   `json:"total"`
	ByStatus map[RequestStatus]int `json:"by_status"`

	Draft           int `json:"draft"`
	PendingApproval int `json:"pending_approval"`
	// ApprovedAwaitingConversion is APPROVED requests not yet converted to a purchase order.
	ApprovedAwaitingConversion int `json:"approved_awaiting_conversion"`

	// BudgetBlocked counts DRAFT or PENDING_APPROVAL requests whose budget check
	// came back BLOCKED. A blocked request cannot be approved.
	BudgetBlocked int `json:"budget_blocked"`
	// BudgetNotChecked counts DRAFT or PENDING_APPROVAL requests with no budget decision yet.
	BudgetNotChecked int `json:"budget_not_checked"`

	// PendingAboveThreshold counts PENDING_APPROVAL requests that need an
	// independent approver. The threshold is a single amount compared with the
	// request amount in whatever currency it is in: the service has no per-currency
	// threshold.
	PendingAboveThreshold int     `json:"pending_above_threshold"`
	ApprovalThreshold     float64 `json:"approval_threshold"`

	// PendingValueByCurrency sums the amount of PENDING_APPROVAL requests per currency.
	PendingValueByCurrency map[string]float64 `json:"pending_value_by_currency"`

	// OldestPendingSubmittedAt is when the longest-waiting pending request was
	// submitted. There is no SLA model, so this is age only, not "at risk".
	OldestPendingSubmittedAt *time.Time `json:"oldest_pending_submitted_at,omitempty"`

	// ExpiringSoon counts open requests (DRAFT, PENDING_APPROVAL, APPROVED) whose
	// expires_at falls within ExpiryWindowDays.
	ExpiringSoon     int       `json:"expiring_soon"`
	ExpiryWindowDays int       `json:"expiry_window_days"`
	AsOf             time.Time `json:"as_of"`
}
