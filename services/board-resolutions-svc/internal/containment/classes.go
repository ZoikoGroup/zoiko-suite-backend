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
)

var classes = []CommandClass{ClassVotingInitiation, ClassVoteCast}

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
