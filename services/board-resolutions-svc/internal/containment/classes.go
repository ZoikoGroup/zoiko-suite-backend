package containment

import "strings"

// CommandClass names a class of command a switch can block. Per service: only commands that start or certify something
// are classes; reads, evidence capture, mitigation, alerts and reconciliation are deliberately not.
type CommandClass string

const (
	// ClassVotingInitiation is opening voting on a resolution (initiation).
	ClassVotingInitiation CommandClass = "VOTING_INITIATION"
	// ClassVoteCast is casting a ballot or recording a written consent (the act that counts toward a decision).
	ClassVoteCast CommandClass = "VOTE_CAST"
	// ClassResolutionCertification is certifying a resolution: closing voting (the tally that makes it PASSED or FAILED)
	// and verifying an external adoption (ADOPTED_EXTERNAL). Reads of the tally, certification, ledger and roster are not
	// commands and stay available while it is engaged. Directive ZS-LEG-DEC-055 L20.
	ClassResolutionCertification CommandClass = "RESOLUTION_CERTIFICATION"
)

var classes = []CommandClass{ClassVotingInitiation, ClassVoteCast, ClassResolutionCertification}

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
