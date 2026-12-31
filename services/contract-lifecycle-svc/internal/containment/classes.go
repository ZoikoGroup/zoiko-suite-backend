package containment

import "strings"

// CommandClass names a class of command a switch can block. Per service: only commands that dispatch or certify something
// are classes; reads, evidence capture, mitigation, alerts and reconciliation are deliberately not.
type CommandClass string

const (
	// ClassSignatureDispatch is sending a contract out for signature (dispatch).
	ClassSignatureDispatch CommandClass = "SIGNATURE_DISPATCH"
	// ClassExecutionCertification is recording a contract as executed (certification that it is signed and authorized).
	ClassExecutionCertification CommandClass = "EXECUTION_CERTIFICATION"
)

var classes = []CommandClass{ClassSignatureDispatch, ClassExecutionCertification}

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
