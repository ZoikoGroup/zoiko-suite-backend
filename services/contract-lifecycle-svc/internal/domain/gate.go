package domain

// CheckStatus is the outcome of one execution-gate check.
type CheckStatus string

const (
	CheckPass    CheckStatus = "PASS"
	CheckBlocked CheckStatus = "BLOCKED"
	// CheckUnavailable means the check could not be made (a dependency was
	// unreachable or not configured). The gate fails closed on it.
	CheckUnavailable CheckStatus = "UNAVAILABLE"
	// CheckNotEvaluated means the check needs an input the caller did not give.
	// It blocks, like any check that is not PASS.
	CheckNotEvaluated CheckStatus = "NOT_EVALUATED"
)

// Execution-gate check codes. The UI keys on these.
const (
	CheckContractApproved   = "contract_approved"
	CheckSignatureSent      = "signature_sent"
	CheckDeviationsCleared  = "deviations_cleared"
	CheckSignatoryAuthority = "signatory_authority"
	// CheckSignatureCompleted: an e-signature envelope bound to the contract is
	// SIGNED with sealed completion evidence. Advisory unless enforcement is on.
	CheckSignatureCompleted = "signature_completed"
)

// ExecutionCheck is one line of the execution gate.
type ExecutionCheck struct {
	Code   string      `json:"code"`
	Status CheckStatus `json:"status"`
	Detail string      `json:"detail,omitempty"`
	// Advisory checks are reported but never block execution (see the
	// signature_completed check, which is advisory until enforcement is configured).
	Advisory bool `json:"advisory,omitempty"`
}

// ExecutionReadiness is the gate's verdict for one contract. Ready is true only
// when every check passed.
type ExecutionReadiness struct {
	ContractID           string           `json:"contract_id"`
	SignatoryPrincipalID string           `json:"signatory_principal_id,omitempty"`
	Ready                bool             `json:"ready"`
	Checks               []ExecutionCheck `json:"checks"`
}

// Unavailable reports whether any check could not be made.
func (r *ExecutionReadiness) Unavailable() bool {
	for _, c := range r.Checks {
		if c.Status == CheckUnavailable && !c.Advisory {
			return true
		}
	}
	return false
}
