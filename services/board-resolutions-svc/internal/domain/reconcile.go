package domain

import (
	"fmt"
	"strings"
)

// Reconciliation of a frozen entitlement snapshot against the register read it names (Round 2 directive Q6(a)).
//
// Corporate-actions is the authority for who held office or shares on the record date; board-resolutions owns the
// frozen entitlement decision derived from those facts. When a snapshot says it is sourced from a register read, every
// voting entitlement must be backed by a row of that read, and every row of the read (for the capacities it covers)
// must be represented in the snapshot, either counted or carried as an excluded entitlement with its reason. Any
// difference is an unexplained discrepancy: it stops opening and certification, and is resolved by an independent
// person and a fresh snapshot, never by silently choosing one side.
//
// What is matched:
//   - SEAT      <-> a DIRECTOR row: party_id = voter_id and seat_id = the appointment id (source_ref).
//   - HOLDING   <-> a SHAREHOLDER row: party_id = voter_id and share_class_id = the share class (source_ref).
//   - one register row backs at most one entitlement (a second claim on it is a duplicate entitlement).
//   - NON_VOTING entitlements are not required to appear in a voting register read.
//
// What is NOT matched, and is said so rather than assumed: the vote weight. A holding's weight depends on the policy's
// weighting (votes per share, class rules), which this check does not recompute, so quantities are not compared with
// weights. WeightsCheckedAgainstRegister is always NOT_CHECKED.

const (
	ReconciliationMatched       = "MATCHED"
	ReconciliationDiscrepant    = "DISCREPANT"
	ReconciliationNotApplicable = "NOT_APPLICABLE"

	CodeRegisterDiscrepancy = "register_discrepancy"

	// WeightsCheckedAgainstRegister is the honest status of the vote weights in a reconciliation.
	WeightsCheckedAgainstRegister = MarkerNotChecked
)

var ErrRegisterDiscrepancy = codedErr(CodeRegisterDiscrepancy, "the entitlement snapshot does not match the register read it names")

// Discrepancy kinds.
const (
	DiscEntitlementNotInRegister     = "ENTITLEMENT_NOT_IN_REGISTER"
	DiscDuplicateEntitlement         = "DUPLICATE_ENTITLEMENT_FOR_ONE_REGISTER_ROW"
	DiscRegisterRowNotInEntitlements = "REGISTER_ROW_NOT_IN_ENTITLEMENTS"
	DiscCapacityNotCoveredByRead     = "CAPACITY_NOT_COVERED_BY_THE_REGISTER_READ"
)

// RegisterDiscrepancy is one unexplained difference between the snapshot and the register read.
type RegisterDiscrepancy struct {
	Kind          string `json:"kind"`
	EntitlementID string `json:"entitlement_id,omitempty"`
	PartyID       string `json:"party_id"`
	SourceRef     string `json:"source_ref,omitempty"`
	Detail        string `json:"detail"`
}

func (d RegisterDiscrepancy) String() string {
	return fmt.Sprintf("%s (%s %s)", d.Kind, d.PartyID, d.SourceRef)
}

// ReconcileWithRegister compares the entitlements with a successful register read. The result is empty when they agree.
func ReconcileWithRegister(ents []Entitlement, rs *RosterSnapshot) []RegisterDiscrepancy {
	covers := func(include string) bool {
		for _, i := range rs.Include {
			if i == include {
				return true
			}
		}
		return false
	}
	type key struct{ party, capacity, ref string }
	rows := map[key]int{}
	for _, e := range rs.Entries {
		rows[key{e.VoterID, e.Capacity, e.SourceRef}]++
	}
	used := map[key]int{}
	var out []RegisterDiscrepancy

	for _, e := range ents {
		if e.VotingRights == RightsNonVoting {
			continue
		}
		var k key
		var covered bool
		switch e.CapacityKind {
		case CapacitySeat:
			k, covered = key{e.PartyID, CapacityDirector, e.SeatID}, covers(RosterIncludeDirectors)
		case CapacityHolding:
			k, covered = key{e.PartyID, CapacityShareholder, e.ShareClassID}, covers(RosterIncludeVotingHolders)
		default:
			continue
		}
		switch {
		case !covered:
			out = append(out, RegisterDiscrepancy{Kind: DiscCapacityNotCoveredByRead, EntitlementID: e.EntitlementID, PartyID: e.PartyID, SourceRef: k.ref,
				Detail: "the register read did not include the " + strings.ToLower(k.capacity) + " register, so this entitlement cannot be checked"})
		case rows[k] == 0:
			out = append(out, RegisterDiscrepancy{Kind: DiscEntitlementNotInRegister, EntitlementID: e.EntitlementID, PartyID: e.PartyID, SourceRef: k.ref,
				Detail: "no " + strings.ToLower(k.capacity) + " row of the register read matches this party and reference"})
		case used[k] >= rows[k]:
			out = append(out, RegisterDiscrepancy{Kind: DiscDuplicateEntitlement, EntitlementID: e.EntitlementID, PartyID: e.PartyID, SourceRef: k.ref,
				Detail: "the register row behind this entitlement already backs another entitlement"})
		default:
			used[k]++
		}
	}
	// Register rows nobody was given an entitlement for (an excluded entitlement still counts as representing the row).
	represented := map[key]int{}
	for _, e := range ents {
		switch e.CapacityKind {
		case CapacitySeat:
			represented[key{e.PartyID, CapacityDirector, e.SeatID}]++
		case CapacityHolding:
			represented[key{e.PartyID, CapacityShareholder, e.ShareClassID}]++
		}
	}
	for _, e := range rs.Entries {
		k := key{e.VoterID, e.Capacity, e.SourceRef}
		if represented[k] > 0 {
			represented[k]--
			continue
		}
		out = append(out, RegisterDiscrepancy{Kind: DiscRegisterRowNotInEntitlements, PartyID: e.VoterID, SourceRef: e.SourceRef,
			Detail: "the register read has a " + strings.ToLower(e.Capacity) + " row with no entitlement in the snapshot"})
	}
	return out
}

// SummarizeDiscrepancies renders up to five discrepancies for a blocker or an error detail.
func SummarizeDiscrepancies(d []RegisterDiscrepancy) string {
	n := len(d)
	if n > 5 {
		d = d[:5]
	}
	parts := make([]string, len(d))
	for i := range d {
		parts[i] = d[i].String()
	}
	s := strings.Join(parts, "; ")
	if n > len(d) {
		s += fmt.Sprintf("; and %d more", n-len(d))
	}
	return s
}
