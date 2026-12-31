package containment

import "strings"

// CommandClass names a class of command a switch can block. Per service: only commands that CERTIFY a legal result are
// classes (ZS-LEG-DEC-055 L21, design Q6). Reads, evidence capture, withdrawal and every command that RECORDS an act of
// an authority are deliberately not classes: L13 requires a regulator's act to be recordable at all times, and an
// ENTITY_INITIATED suspension is the entity's own emergency containment, which a switch must never stop.
type CommandClass string

const (
	// ClassPermitEvidenceVerification is an independent reviewer's verification of a piece of permit evidence
	// (POST /v1/permits/{id}/evidence/{evidence_id}/verify): the vault check that can mark evidence VERIFIED or REJECTED,
	// which certification of the permit rests on. Adding evidence (capture) is not gated.
	ClassPermitEvidenceVerification CommandClass = "PERMIT_EVIDENCE_VERIFICATION"
	// ClassPermitConflictResolution is Legal's resolution of an authority conflict
	// (POST /v1/permits/{id}/conflicts/{conflict_id}/resolve): it lifts the certification block on the permit. Recording
	// the authority facts that raise the conflict (authority-facts) is not gated.
	ClassPermitConflictResolution CommandClass = "PERMIT_CONFLICT_RESOLUTION"
	// ClassPermitChangeApproval is the checker's approval that executes a permit change request
	// (POST /v1/permits/{id}/change-requests/{request_id}/approve) when the approval certifies a recorded authority act or
	// creates or changes legally relied-on permit state: every REVOKE, REINSTATE, VARIATION and CORRECTION, and any
	// AUTHORITY_ORDERED suspension. NOT gated: raising a request, declining one, and approving an ENTITY_INITIATED SUSPEND
	// (the entity's own protective suspension) or an ENTITY_INITIATED REVOKE (Yash decision Q1, 28 Dec 2026, not yet ratified
	// by seniors: a loosening; see domain.ChangeApprovalGated). Directive ZS-LEG-DEC-083 H6.
	ClassPermitChangeApproval CommandClass = "PERMIT_CHANGE_APPROVAL"
	// ClassPermitRenewalAuthorization is the renewal of a permit (POST /v1/permits/{id}/renew), which extends the legally
	// relied-on validity. Recording the renewal application (renewal-application) is not gated.
	ClassPermitRenewalAuthorization CommandClass = "PERMIT_RENEWAL_AUTHORIZATION"
)

var classes = []CommandClass{ClassPermitEvidenceVerification, ClassPermitConflictResolution, ClassPermitChangeApproval, ClassPermitRenewalAuthorization}

func ValidClass(c CommandClass) bool {
	for _, k := range classes {
		if k == c {
			return true
		}
	}
	return false
}

func ClassList() string {
	s := make([]string, len(classes))
	for i, c := range classes {
		s[i] = string(c)
	}
	return strings.Join(s, ", ")
}
