package domain

import "testing"

func TestHashEntries_OrderIndependentAndContentSensitive(t *testing.T) {
	q := int64(5)
	a := []RosterEntry{{VoterID: "a", Capacity: CapacityDirector, SourceRef: "1"}, {VoterID: "b", Capacity: CapacityShareholder, SourceRef: "2", Quantity: &q}}
	b := []RosterEntry{a[1], a[0]}
	if HashEntries(a) != HashEntries(b) {
		t.Fatal("hash must not depend on order")
	}
	q2 := int64(6)
	c := []RosterEntry{a[0], {VoterID: "b", Capacity: CapacityShareholder, SourceRef: "2", Quantity: &q2}}
	if HashEntries(a) == HashEntries(c) {
		t.Fatal("hash must change with a quantity")
	}
}

func TestNormalizeInclude(t *testing.T) {
	if got, err := NormalizeInclude(nil); err != nil || len(got) != 1 || got[0] != RosterIncludeDirectors {
		t.Fatalf("default: %v %v", got, err)
	}
	if got, err := NormalizeInclude([]string{"VOTING_SHAREHOLDERS", "DIRECTORS", "DIRECTORS"}); err != nil || len(got) != 2 || got[0] != "DIRECTORS" {
		t.Fatalf("dedupe+sort: %v %v", got, err)
	}
	if _, err := NormalizeInclude([]string{"ALL"}); err == nil {
		t.Fatal("unknown include must be refused")
	}
}
