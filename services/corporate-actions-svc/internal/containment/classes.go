package containment

import "strings"

// CommandClass names a class of command a switch can block. Per service: only commands that certify something are
// classes; reads, evidence capture, mitigation, alerts, reconciliation and the authenticated registry callback are
// deliberately not.
type CommandClass string

const (
	// ClassShareFilingCertification is a human certifying the outcome of a share filing: acknowledging the registry's
	// answer, recording the second-person review that acknowledgement rests on, and resolving an unknown outcome as never
	// received. Submitting a filing, attaching evidence and the registry callback (transport evidence) stay open.
	ClassShareFilingCertification CommandClass = "SHARE_FILING_CERTIFICATION"

	// ClassOwnershipSnapshotCertification is a human certifying a cap table (L20): submitting a cap-table certification and
	// approving or rejecting one. It blocks NEW certifications only. Reads, ownership snapshots, revoking a certification
	// (it only reduces reliance), the registry callback, evidence capture and the share-transaction lifecycle stay open, and
	// an existing certification is NOT retracted by a switch but, while containment applies, it cannot satisfy a gate (directive 083 C7: the cap-table gate and the current read refuse it, re-evaluated live on restore).
	ClassOwnershipSnapshotCertification CommandClass = "OWNERSHIP_SNAPSHOT_CERTIFICATION"
)

var classes = []CommandClass{ClassShareFilingCertification, ClassOwnershipSnapshotCertification}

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
