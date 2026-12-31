package containment

import "strings"

// CommandClass names a class of command a switch can block. Per service: only commands that finalize something are
// classes; reads, evidence capture, mitigation, alerts and reconciliation are deliberately not.
type CommandClass string

const (
	// ClassDisputeFinalization is deciding a dispute case on the merits (resolve) or rewriting that decision (successor
	// decision). Raising, reviewing, escalating, withdrawing, deadline relief and reconciliation stay open: they are
	// lawful mitigation or reconciliation, and none of them finalizes a decision.
	ClassDisputeFinalization CommandClass = "DISPUTE_FINALIZATION"
)

var classes = []CommandClass{ClassDisputeFinalization}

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
