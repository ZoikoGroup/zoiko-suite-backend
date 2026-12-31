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
	// CheckNotConfigured means the service the check reads is not configured here. Like UNAVAILABLE it blocks a
	// check that is required, and it only reports on an advisory one.
	CheckNotConfigured CheckStatus = "NOT_CONFIGURED"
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
	// CheckEvidenceManifest: evidence-manifest-svc holds a sealed legal evidence manifest for the contract that
	// covers the signed artifact digest (LEG-CTRL-034, T49) or for the matter archive export (LEG-CTRL-039, T50).
	// Advisory unless CONTRACT_REQUIRE_EVIDENCE_MANIFEST / MATTER_REQUIRE_EVIDENCE_MANIFEST is on.
	CheckEvidenceManifest = "evidence_manifest"
)

// ExecutionCheck is one line of the execution gate.
type ExecutionCheck struct {
	Code   string      `json:"code"`
	Status CheckStatus `json:"status"`
	Detail string      `json:"detail,omitempty"`
	// Advisory checks are reported but never block execution (see the
	// signature_completed check, which is advisory until enforcement is configured).
	Advisory bool `json:"advisory,omitempty"`
	// Reasons are the stable reason codes a dependency gave for a refusal (evidence_manifest only).
	Reasons []string `json:"reasons,omitempty"`
}

// ArchiveReadiness is the matter-archive gate's verdict (T50): whether the archive may be released.
type ArchiveReadiness struct {
	MatterID string           `json:"matter_id"`
	Ready    bool             `json:"ready"`
	Checks   []ExecutionCheck `json:"checks"`
}

// Unavailable reports whether any required check could not be made.
func (r *ArchiveReadiness) Unavailable() bool { return checksUnavailable(r.Checks) }

func checksUnavailable(checks []ExecutionCheck) bool {
	for _, c := range checks {
		if (c.Status == CheckUnavailable || c.Status == CheckNotConfigured) && !c.Advisory {
			return true
		}
	}
	return false
}

// ExecutionReadiness is the gate's verdict for one contract. Ready is true only
// when every check passed.
type ExecutionReadiness struct {
	ContractID           string           `json:"contract_id"`
	SignatoryPrincipalID string           `json:"signatory_principal_id,omitempty"`
	Ready                bool             `json:"ready"`
	Checks               []ExecutionCheck `json:"checks"`
	// HighRiskClauseCount is how many live linked clauses clause-template-svc classed HIGH or CRITICAL. Informational
	// only: it never blocks. Absent when clause links could not be read; NOT_CHECKED clauses are not counted.
	HighRiskClauseCount *int `json:"high_risk_clause_count,omitempty"`
}

// Unavailable reports whether any check could not be made.
func (r *ExecutionReadiness) Unavailable() bool { return checksUnavailable(r.Checks) }
