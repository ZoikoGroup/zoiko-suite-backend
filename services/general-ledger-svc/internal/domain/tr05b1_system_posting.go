package domain

import (
	"regexp"
	"strings"
)

// System-generated postings (tracker TR-05b1; CTO directive ZS-FIN-CTO-003 Q12; SPEC_DEVIATIONS B36).
//
// Q12: "system-generated settlement records provider evidence and authorization lineage". When a workload posts an
// ordinary accounting event (treasury-svc: a settled cross-entity transfer's journal), nobody pressed a button at that
// moment, so no person is named accountable for the step. The posting records instead who authorized what it carries
// out (the people who made, approved, authorized and released the transfer) and the evidence it rests on (the payment
// attempt, each leg's bank evidence). The workload is the writer.

// PostingLineage is a system-generated posting's authorization lineage and evidence.
type PostingLineage struct {
	Authorizations []LineageAuthorization `json:"authorizations"`
	Evidence       []LineageEvidence      `json:"evidence"`
}

// LineageAuthorization is one person's part in authorizing what the posting carries out (role: MAKER, APPROVER, ...).
type LineageAuthorization struct {
	Role        string `json:"role"`
	PrincipalID string `json:"principal_id"`
}

// LineageEvidence is one piece of evidence the posting rests on (kind: PAYMENT_ATTEMPT, DEBIT_LEG, ...).
type LineageEvidence struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
}

// maxLineageEntries bounds each list; maxLineageValue is the width of a principal id or evidence reference.
const (
	maxLineageEntries = 16
	maxLineageValue   = 255
)

var lineageName = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// ErrLineageInvalid is a lineage that does not name at least one authorization and one piece of evidence, or names
// one malformed or twice.
const ErrLineageInvalid = errorString("lineage must name 1 to 16 authorizations (role, principal_id) and 1 to 16 pieces of evidence (kind, ref): roles and kinds in upper case (A-Z, 0-9, _), values trimmed, at most 255 characters, none twice")

func lineageValue(s string) bool {
	return s != "" && s == strings.TrimSpace(s) && len(s) <= maxLineageValue
}

// ValidPostingLineage reports whether l is a complete lineage.
func ValidPostingLineage(l *PostingLineage) bool {
	if l == nil || len(l.Authorizations) == 0 || len(l.Authorizations) > maxLineageEntries ||
		len(l.Evidence) == 0 || len(l.Evidence) > maxLineageEntries {
		return false
	}
	seen := map[[2]string]bool{}
	for _, a := range l.Authorizations {
		k := [2]string{"A" + a.Role, a.PrincipalID}
		if !lineageName.MatchString(a.Role) || !lineageValue(a.PrincipalID) || seen[k] {
			return false
		}
		seen[k] = true
	}
	for _, e := range l.Evidence {
		k := [2]string{"E" + e.Kind, e.Ref}
		if !lineageName.MatchString(e.Kind) || !lineageValue(e.Ref) || seen[k] {
			return false
		}
		seen[k] = true
	}
	return true
}
