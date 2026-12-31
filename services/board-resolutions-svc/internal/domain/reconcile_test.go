package domain

import "testing"

func seat(id, party, appt string) Entitlement {
	return Entitlement{EntitlementID: id, EntitlementInput: EntitlementInput{PartyID: party, CapacityKind: CapacitySeat, SeatID: appt, VotingRights: RightsVoting}}
}

func holding(id, party, class string) Entitlement {
	return Entitlement{EntitlementID: id, EntitlementInput: EntitlementInput{PartyID: party, CapacityKind: CapacityHolding, HoldingID: "h-" + id, ShareClassID: class, VotingRights: RightsVoting}}
}

func read(include []string, entries ...RosterEntry) *RosterSnapshot {
	return &RosterSnapshot{Status: RosterStatusRegister, Include: include, Entries: entries}
}

func kinds(d []RegisterDiscrepancy) map[string]int {
	m := map[string]int{}
	for _, x := range d {
		m[x.Kind]++
	}
	return m
}

func TestReconcileWithRegister(t *testing.T) {
	both := []string{RosterIncludeDirectors, RosterIncludeVotingHolders}
	dirA := RosterEntry{VoterID: "a", Capacity: CapacityDirector, SourceRef: "appt-a"}
	dirB := RosterEntry{VoterID: "b", Capacity: CapacityDirector, SourceRef: "appt-b"}
	holdC := RosterEntry{VoterID: "c", Capacity: CapacityShareholder, SourceRef: "cls-1"}

	nonVoting := holding("e9", "z", "cls-9")
	nonVoting.VotingRights = RightsNonVoting
	excluded := seat("e2", "b", "appt-b")
	excluded.Excluded, excluded.ExclusionReason = true, "conflicted"

	cases := []struct {
		name string
		ents []Entitlement
		rs   *RosterSnapshot
		want map[string]int // discrepancy kind -> count; empty means they agree
	}{
		{"agree", []Entitlement{seat("e1", "a", "appt-a"), holding("e3", "c", "cls-1")}, read(both, dirA, holdC), nil},
		{"an excluded entitlement still represents its register row", []Entitlement{seat("e1", "a", "appt-a"), excluded}, read(both, dirA, dirB), nil},
		{"a non-voting entitlement need not be in a voting read", []Entitlement{seat("e1", "a", "appt-a"), nonVoting}, read(both, dirA), nil},
		{"entitlement with no register row", []Entitlement{seat("e1", "a", "appt-a"), seat("e2", "x", "appt-x")}, read(both, dirA), map[string]int{DiscEntitlementNotInRegister: 1}},
		{"register row with no entitlement", []Entitlement{seat("e1", "a", "appt-a")}, read(both, dirA, dirB), map[string]int{DiscRegisterRowNotInEntitlements: 1}},
		{"same person, wrong appointment", []Entitlement{seat("e1", "a", "appt-other")}, read(both, dirA), map[string]int{DiscEntitlementNotInRegister: 1, DiscRegisterRowNotInEntitlements: 1}},
		{"wrong share class", []Entitlement{holding("e3", "c", "cls-2")}, read(both, holdC), map[string]int{DiscEntitlementNotInRegister: 1, DiscRegisterRowNotInEntitlements: 1}},
		{"two entitlements claim one row", []Entitlement{seat("e1", "a", "appt-a"), seat("e2", "a", "appt-a")}, read(both, dirA), map[string]int{DiscDuplicateEntitlement: 1}},
		{"directors not read", []Entitlement{seat("e1", "a", "appt-a")}, read([]string{RosterIncludeVotingHolders}), map[string]int{DiscCapacityNotCoveredByRead: 1}},
		{"same person in two capacities is two rows", []Entitlement{seat("e1", "a", "appt-a"), holding("e3", "a", "cls-1")},
			read(both, dirA, RosterEntry{VoterID: "a", Capacity: CapacityShareholder, SourceRef: "cls-1"}), nil},
	}
	for _, c := range cases {
		got := kinds(ReconcileWithRegister(c.ents, c.rs))
		if len(got) != len(c.want) {
			t.Fatalf("%s: got %v, want %v", c.name, got, c.want)
		}
		for k, n := range c.want {
			if got[k] != n {
				t.Fatalf("%s: got %v, want %v", c.name, got, c.want)
			}
		}
	}
}

func TestSummarizeDiscrepanciesIsBounded(t *testing.T) {
	var d []RegisterDiscrepancy
	for i := 0; i < 8; i++ {
		d = append(d, RegisterDiscrepancy{Kind: DiscEntitlementNotInRegister, PartyID: "p"})
	}
	if s := SummarizeDiscrepancies(d); s == "" || len(s) > 400 {
		t.Fatalf("summary: %q", s)
	}
}
