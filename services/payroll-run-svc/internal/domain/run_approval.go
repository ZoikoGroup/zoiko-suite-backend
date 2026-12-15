package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Payroll run approval (spec ZS-PP-PAY-021-R P05, F07, AT-12 to AT-14).
//
// Independent signers approve the EXACT calculation snapshot: every receipt is bound to the
// run's calculation version and hash, so a recalculation voids every signature on the old
// snapshot. Who may sign, for how much and under which delegation is policy (D04): it is
// decided by authorization-svc's authority limits and delegations, never by this service.
// The number of independent signers a run needs is deployment configuration.

const (
	ActionRunApprove = "PAYROLL_RUN_APPROVE"

	ApprovalDecisionApprove = "APPROVE"
	ApprovalDecisionReject  = "REJECT"

	// ApprovalAmountBasisNet: the signer's authority limit is checked against total net pay,
	// the money that leaves the bank (owner decision, 2026-12-04).
	ApprovalAmountBasisNet = "NET_PAY"

	EventRunApprovalRecorded = "payroll.run.approval_recorded"
)

var (
	ErrApprovalSnapshotStale    = errorString("the run was recalculated: approve the current calculation snapshot")
	ErrApprovalNotAwaiting      = errorString("only a CALCULATED run awaits approval")
	ErrApprovalMakerChecker     = errorString("the principal who initiated or calculated the run cannot sign it")
	ErrApprovalAlreadySigned    = errorString("this principal already signed this calculation snapshot")
	ErrApprovalIdempotencyReuse = errorString("the idempotency key was already used for a different approval request")
	ErrApprovalsIncomplete      = errorString("the run does not have the required independent approvals for its current calculation")
	ErrApprovalRejected         = errorString("the current calculation snapshot was rejected; recalculate before finalizing")
	ErrApprovalNoCurrency       = errorString("the run has no payment currency, so no signer limit can be checked")
	ErrApprovalNoSnapshot       = errorString("the run has no calculation snapshot yet")
)

// RunApprovalRequest is POST /v1/payroll/runs/{id}/approval.
type RunApprovalRequest struct {
	Decision                string `json:"decision"`
	ExpectedCalculationHash string `json:"expected_calculation_hash"`
	Reason                  string `json:"reason"`
	// PolicyVersion is the signatory policy version the signer saw, recorded as declared.
	// The authoritative policy version is authorization-svc's, recorded alongside.
	PolicyVersion string `json:"policy_version,omitempty"`
}

func (r *RunApprovalRequest) Validate() error {
	r.Decision = strings.ToUpper(strings.TrimSpace(r.Decision))
	if r.Decision != ApprovalDecisionApprove && r.Decision != ApprovalDecisionReject {
		return fmt.Errorf("decision must be APPROVE or REJECT")
	}
	if !hashRE(r.ExpectedCalculationHash) {
		return fmt.Errorf("expected_calculation_hash must be the 64-character calculation hash being approved")
	}
	r.Reason = strings.TrimSpace(r.Reason)
	if r.Reason == "" || len(r.Reason) > 1000 {
		return fmt.Errorf("reason is required (at most 1000 characters)")
	}
	if len(r.PolicyVersion) > 128 {
		return fmt.Errorf("policy_version must be at most 128 characters")
	}
	return nil
}

func hashRE(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// RunApprovalReceipt is one append-only signature (or rejection) on a calculation snapshot.
type RunApprovalReceipt struct {
	ReceiptID          string    `json:"receipt_id"`
	RunID              string    `json:"payroll_run_id"`
	LegalEntityID      string    `json:"legal_entity_id"`
	CalculationVersion int       `json:"calculation_version"`
	CalculationHash    string    `json:"calculation_hash"`
	Decision           string    `json:"decision"`
	ApproverID         string    `json:"approver_id"`
	Reason             string    `json:"reason"`
	AmountBasis        string    `json:"amount_basis"`
	Amount             string    `json:"amount"`
	Currency           string    `json:"currency"`
	AccessDecisionID   string    `json:"access_decision_id"`
	DecisionBasis      string    `json:"decision_basis"`
	PolicySetVersion   string    `json:"policy_set_version,omitempty"`
	PolicyVersion      string    `json:"policy_version,omitempty"`
	IdempotencyKey     string    `json:"-"`
	RequestHash        string    `json:"-"`
	CorrelationID      string    `json:"correlation_id,omitempty"`
	DecidedAt          time.Time `json:"decided_at"`
}

// RunApprovals is the approval state of a run's current calculation snapshot.
type RunApprovals struct {
	RunID              string               `json:"payroll_run_id"`
	Status             string               `json:"run_status"`
	CalculationVersion int                  `json:"calculation_version"`
	CalculationHash    string               `json:"calculation_hash,omitempty"`
	Required           int                  `json:"required_approvals"`
	Collected          int                  `json:"approvals_collected"`
	Rejected           bool                 `json:"rejected"`
	Complete           bool                 `json:"complete"`
	InitiatedBy        string               `json:"initiated_by,omitempty"`
	CalculatedBy       string               `json:"calculated_by,omitempty"`
	Receipts           []RunApprovalReceipt `json:"receipts"`
	Note               string               `json:"note"`
}

// Summarize counts the receipts on the current snapshot. Receipts on an earlier snapshot are
// kept (append-only) but count for nothing.
func (a *RunApprovals) Summarize() {
	signers := map[string]bool{}
	a.Collected, a.Rejected = 0, false
	for _, r := range a.Receipts {
		if r.CalculationVersion != a.CalculationVersion || r.CalculationHash != a.CalculationHash {
			continue
		}
		switch r.Decision {
		case ApprovalDecisionReject:
			a.Rejected = true
		case ApprovalDecisionApprove:
			signers[r.ApproverID] = true
		}
	}
	a.Collected = len(signers)
	a.Complete = a.CalculationHash != "" && !a.Rejected && a.Collected >= a.Required
}

// SlipDigestInput is the part of a pay slip the calculation snapshot covers.
type SlipDigestInput struct {
	EmployeeID string
	Gross      float64
	Tax        float64
	Deductions float64
	Net        float64
	Currency   string
}

// CalculationHash is the digest of one calculation snapshot: the run, its version and totals,
// and every slip in employee order. Amounts are fixed to two decimals so the same result always
// hashes the same.
func CalculationHash(runID string, version int, currency string, gross, net, tax, other float64, employees int, slips []SlipDigestInput) string {
	sorted := append([]SlipDigestInput(nil), slips...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].EmployeeID < sorted[j].EmployeeID })
	var b strings.Builder
	fmt.Fprintf(&b, "payroll-calculation/v1|%s|%d|%s|%.2f|%.2f|%.2f|%.2f|%d", runID, version, currency, gross, net, tax, other, employees)
	for _, s := range sorted {
		fmt.Fprintf(&b, "\n%s|%.2f|%.2f|%.2f|%.2f|%s", s.EmployeeID, s.Gross, s.Tax, s.Deductions, s.Net, s.Currency)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// ApprovalRequestHash fingerprints what was asked, so an idempotency key replayed with a
// different request is refused instead of returning an unrelated receipt.
func ApprovalRequestHash(runID, approver string, r RunApprovalRequest) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{runID, approver, r.Decision, r.ExpectedCalculationHash, r.Reason, r.PolicyVersion}, "\x1f")))
	return hex.EncodeToString(sum[:])
}
