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
)

var classes = []CommandClass{ClassPermitEvidenceVerification, ClassPermitConflictResolution}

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
