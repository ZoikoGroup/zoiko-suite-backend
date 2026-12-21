package domain

import (
	"math/big"
	"testing"
	"time"
)

// All rule values below are SYNTHETIC test data, not any jurisdiction's law.

func tb(b bool) *bool { return &b }

func rules(mod func(*PolicyRules)) *PolicyRules {
	r := &PolicyRules{
		VotingMethod: VotingMethodPoll, WeightBasis: WeightEntitlement, PermittedCapacities: []string{CapacitySeat, CapacityHolding},
		Quorum: QuorumRule{Required: tb(true), Numerator: 1, Denominator: 2}, AbstentionsCountTowardQuorum: tb(true),
		Threshold:        ThresholdRule{Numerator: 1, Denominator: 2, Comparison: CompareGreaterThan, DenominatorBasis: BasisExcludingAbstentions, Rounding: RoundExact},
		ConflictedVoters: ConflictCount, ProxiesAllowed: tb(false), JointHolderRule: JointAnyOne, RequireRegisterSourced: tb(false),
		Tie: TieRule{Mode: TieFail},
	}
	if mod != nil {
		mod(r)
	}
	return r
}

func te(id string, w int64) TallyEntitlement {
	return TallyEntitlement{ID: id, Weight: big.NewRat(w, 1), Eligible: true}
}

func vote(id string, v Vote) TallyBallot { return TallyBallot{EntitlementID: id, Vote: v} }

func TestTally_PollVersusShowOfHands(t *testing.T) {
	ents := []TallyEntitlement{te("a", 900), te("b", 50), te("c", 50)}
	ballots := []TallyBallot{vote("a", VoteAgainst), vote("b", VoteFor), vote("c", VoteFor)}
	poll, err := ComputeTally(rules(nil), ents, ballots)
	if err != nil || poll.Outcome != "FAILED" || poll.For != "100" || poll.Against != "900" {
		t.Fatalf("poll by weight: %v %+v", err, poll)
	}
	hands, err := ComputeTally(rules(func(r *PolicyRules) {
		r.WeightBasis = WeightOnePerEntitlement
		r.VotingMethod = VotingMethodShowOfHands
	}), ents, ballots)
	if err != nil || hands.Outcome != "PASSED" || hands.For != "2" || hands.Against != "1" {
		t.Fatalf("show of hands by head: %v %+v", err, hands)
	}
}

func TestTally_ExactThreshold_NoFloats(t *testing.T) {
	// 2/3 of 3 voting entitlements of weight 1: exactly 2 is "at least" but not "greater than".
	ents := []TallyEntitlement{te("a", 1), te("b", 1), te("c", 1)}
	ballots := []TallyBallot{vote("a", VoteFor), vote("b", VoteFor), vote("c", VoteAgainst)}
	mod := func(cmp string) func(*PolicyRules) {
		return func(r *PolicyRules) {
			r.Threshold = ThresholdRule{Numerator: 2, Denominator: 3, Comparison: cmp, DenominatorBasis: BasisEligiblePopulation, Rounding: RoundExact}
		}
	}
	at, _ := ComputeTally(rules(mod(CompareAtLeast)), ents, ballots)
	gt, _ := ComputeTally(rules(mod(CompareGreaterThan)), ents, ballots)
	if at.Outcome != "PASSED" || gt.Outcome != "FAILED" || at.RequiredWeight != "2" {
		t.Fatalf("exact boundary: at=%+v gt=%+v", at, gt)
	}
	// A huge weight that a float64 could not hold exactly: 10^30 + 1 against 10^30.
	big1, _ := new(big.Int).SetString("1000000000000000000000000000001", 10)
	big0, _ := new(big.Int).SetString("1000000000000000000000000000000", 10)
	e2 := []TallyEntitlement{{ID: "x", Weight: new(big.Rat).SetInt(big1), Eligible: true}, {ID: "y", Weight: new(big.Rat).SetInt(big0), Eligible: true}}
	r2, _ := ComputeTally(rules(nil), e2, []TallyBallot{vote("x", VoteFor), vote("y", VoteAgainst)})
	if r2.Outcome != "PASSED" || r2.For != big1.String() {
		t.Fatalf("big integers must be exact: %+v", r2)
	}
	// Rounding is only what the policy states: 1/2 of 3 = 3/2 -> up to 2.
	e3 := []TallyEntitlement{te("a", 1), te("b", 1), te("c", 1)}
	b3 := []TallyBallot{vote("a", VoteFor), vote("b", VoteFor), vote("c", VoteAgainst)}
	up, _ := ComputeTally(rules(func(r *PolicyRules) {
		r.Threshold = ThresholdRule{Numerator: 1, Denominator: 2, Comparison: CompareAtLeast, DenominatorBasis: BasisEligiblePopulation, Rounding: RoundUp}
	}), e3, b3)
	if up.RequiredWeight != "2" || up.Outcome != "PASSED" {
		t.Fatalf("round up: %+v", up)
	}
	down, _ := ComputeTally(rules(func(r *PolicyRules) {
		r.Threshold = ThresholdRule{Numerator: 1, Denominator: 2, Comparison: CompareAtLeast, DenominatorBasis: BasisEligiblePopulation, Rounding: RoundDown}
	}), e3, []TallyBallot{vote("a", VoteFor), vote("b", VoteAbstain)})
	if down.RequiredWeight != "1" || down.Outcome != "PASSED" {
		t.Fatalf("round down: %+v", down)
	}
}

func TestTally_Quorum_AbstentionsAndNothingInFavour(t *testing.T) {
	ents := []TallyEntitlement{te("a", 1), te("b", 1), te("c", 1), te("d", 1)}
	// Only one of four present: quorum 1/2 not met even though everyone present is in favour.
	low, _ := ComputeTally(rules(nil), ents, []TallyBallot{vote("a", VoteFor)})
	if low.QuorumMet || low.Outcome != "FAILED" || low.Reason != "quorum_not_met" {
		t.Fatalf("insufficient quorum: %+v", low)
	}
	// Abstentions count toward quorum only when the policy says so.
	ab := []TallyBallot{vote("a", VoteFor), vote("b", VoteAbstain)}
	yes, _ := ComputeTally(rules(nil), ents, ab)
	no, _ := ComputeTally(rules(func(r *PolicyRules) { r.AbstentionsCountTowardQuorum = tb(false) }), ents, ab)
	if !yes.QuorumMet || no.QuorumMet || yes.Abstain != "1" {
		t.Fatalf("abstentions and quorum: yes=%+v no=%+v", yes, no)
	}
	// Minimum present head-count floor.
	floor, _ := ComputeTally(rules(func(r *PolicyRules) { r.Quorum.MinimumPresentEntitlements = 3 }), ents, ab)
	if floor.QuorumMet {
		t.Fatalf("head-count floor ignored: %+v", floor)
	}
	// Nothing in favour never passes.
	none, _ := ComputeTally(rules(func(r *PolicyRules) { r.Quorum.Required = tb(false) }), ents, nil)
	if none.Outcome != "FAILED" {
		t.Fatalf("empty ballot box passed: %+v", none)
	}
}

func TestTally_ClassesNonVotingExcludedAndConflicted(t *testing.T) {
	// A non-voting or excluded entitlement is not in the population, whatever its share count.
	ents := []TallyEntitlement{te("a", 10), {ID: "nv", Weight: big.NewRat(1000, 1), Eligible: false}, te("c", 10)}
	got, _ := ComputeTally(rules(nil), ents, []TallyBallot{vote("a", VoteFor), vote("c", VoteAgainst)})
	if got.QuorumPopulation != "20" || got.EligibleEntitlements != 2 {
		t.Fatalf("population: %+v", got)
	}
	if _, err := ComputeTally(rules(nil), ents, []TallyBallot{vote("nv", VoteFor)}); err == nil {
		t.Fatal("a ballot on a non-voting entitlement was tallied")
	}
	// Conflicted voter, by policy.
	ce := []TallyEntitlement{te("a", 10), {ID: "k", Weight: big.NewRat(30, 1), Eligible: true, Conflicted: true}, te("c", 10)}
	bs := []TallyBallot{vote("a", VoteAgainst), vote("k", VoteFor), vote("c", VoteAgainst)}
	counted, _ := ComputeTally(rules(nil), ce, bs)
	exTally, _ := ComputeTally(rules(func(r *PolicyRules) { r.ConflictedVoters = ConflictExcludeFromTally }), ce, bs)
	exAll, _ := ComputeTally(rules(func(r *PolicyRules) { r.ConflictedVoters = ConflictExcludeFromAll }), ce, bs)
	if counted.Outcome != "PASSED" || exTally.Outcome != "FAILED" || exTally.ConflictedExcluded != 1 || exTally.QuorumPresent != "50" ||
		exAll.QuorumPopulation != "20" || exAll.QuorumPresent != "20" || exAll.ConflictedExcluded != 1 {
		t.Fatalf("conflicts: counted=%+v exTally=%+v exAll=%+v", counted, exTally, exAll)
	}
}

func TestTally_TieRules(t *testing.T) {
	ents := []TallyEntitlement{te("a", 1), te("b", 1), {ID: "chair", SeatID: "seat-chair", Weight: big.NewRat(1, 1), Eligible: true}}
	// a FOR, b AGAINST, chair ABSTAIN: tie 1-1.
	bs := []TallyBallot{vote("a", VoteFor), vote("b", VoteAgainst), vote("chair", VoteAbstain)}
	fail, _ := ComputeTally(rules(func(r *PolicyRules) { r.Threshold.Comparison = CompareAtLeast }), ents, bs)
	if fail.Outcome != "FAILED" || !fail.Tie || fail.Reason != "tie_fails" {
		t.Fatalf("tie must fail: %+v", fail)
	}
	// Casting vote is honoured only when the policy approved it, and only the named seat decides.
	cv := func(v Vote) *Tally {
		ts := []TallyBallot{vote("a", VoteFor), vote("b", VoteAgainst), vote("chair", v)}
		ents2 := []TallyEntitlement{te("a", 1), te("b", 1), {ID: "chair", SeatID: "seat-chair", Weight: big.NewRat(0, 1), Eligible: true}}
		out, _ := ComputeTally(rules(func(r *PolicyRules) {
			r.Tie = TieRule{Mode: TieCastingVote, CastingVoteSeatID: "seat-chair"}
		}), ents2, ts)
		return out
	}
	if got := cv(VoteFor); got.Outcome != "PASSED" || !got.TieResolvedByCastingVote {
		t.Fatalf("casting vote for: %+v", got)
	}
	if got := cv(VoteAgainst); got.Outcome != "FAILED" {
		t.Fatalf("casting vote against: %+v", got)
	}
}

func TestTally_DuplicateBallotRefused_AndRulesMustBeComplete(t *testing.T) {
	if _, err := ComputeTally(rules(nil), []TallyEntitlement{te("a", 1)}, []TallyBallot{vote("a", VoteFor), vote("a", VoteAgainst)}); err == nil {
		t.Fatal("the same entitlement was counted twice")
	}
	empty := &PolicyRules{}
	if err := empty.Validate(); err == nil {
		t.Fatal("an empty rule set validated: no rule may be defaulted")
	}
	bad := rules(func(r *PolicyRules) { r.Tie = TieRule{Mode: TieCastingVote} })
	if bad.Validate() == nil {
		t.Fatal("casting vote without a named seat validated")
	}
}

func TestEligibility_ShareCountAloneDoesNotDecide(t *testing.T) {
	r := rules(func(r *PolicyRules) { r.EligibleShareClassIDs = []string{"A"} })
	mk := func(mod func(*Entitlement)) Entitlement {
		e := Entitlement{EntitlementID: "e", EntitlementInput: EntitlementInput{PartyID: "p", CapacityKind: CapacityHolding, HoldingID: "h", ShareClassID: "A", VotingRights: RightsVoting, Weight: Weight{Numerator: "1000000"}}}
		mod(&e)
		return e
	}
	cases := map[string]Entitlement{
		"non voting":  mk(func(e *Entitlement) { e.VotingRights = RightsNonVoting }),
		"other class": mk(func(e *Entitlement) { e.ShareClassID = "B" }),
		"excluded":    mk(func(e *Entitlement) { e.Excluded, e.ExclusionReason = true, "disenfranchised" }),
		"restricted":  mk(func(e *Entitlement) { e.Restrictions = []Restriction{{Code: "SUSPENDED", BlocksVoting: true}} }),
		"capacity barred": mk(func(e *Entitlement) {
			e.CapacityKind, e.SeatID, e.HoldingID, e.ShareClassID = CapacitySeat, "s", "", ""
		}),
	}
	r.PermittedCapacities = []string{CapacityHolding}
	for name, e := range cases {
		if ok, _ := e.Eligibility(r); ok {
			t.Errorf("%s: eligible despite a large holding", name)
		}
	}
	ok := mk(func(*Entitlement) {})
	if good, why := ok.Eligibility(r); !good {
		t.Fatalf("plain voting holding refused: %s", why)
	}
	// Joint holders: first-named only vs any one.
	j := mk(func(e *Entitlement) { e.JointPartyIDs = []string{"p2"} })
	if got := j.PartiesAllowedToVote(r); len(got) != 2 {
		t.Fatalf("any-one: %v", got)
	}
	r.JointHolderRule = JointFirstNamed
	if got := j.PartiesAllowedToVote(r); len(got) != 1 || got[0] != "p" {
		t.Fatalf("first-named: %v", got)
	}
}

func TestBindingValidity(t *testing.T) {
	now := time.Now()
	b := IdentityBinding{VerificationStatus: BindingVerified, ValidFrom: now.Add(-time.Hour)}
	if ok, _ := b.ValidAt(now); !ok {
		t.Fatal("verified current binding refused")
	}
	exp := now.Add(-time.Minute)
	b.ValidTo = &exp
	if ok, why := b.ValidAt(now); ok || why != "expired" {
		t.Fatalf("expired: %v %s", ok, why)
	}
	b.ValidTo = nil
	rev := now.Add(-time.Minute)
	b.RevocationEffectiveAt = &rev
	if ok, why := b.ValidAt(now); ok || why != "revoked" {
		t.Fatalf("revoked: %v %s", ok, why)
	}
	if ok, _ := b.ValidAt(now.Add(-30 * time.Minute)); !ok {
		t.Fatal("binding must be valid before its revocation took effect")
	}
	u := IdentityBinding{VerificationStatus: BindingUnverified, ValidFrom: now.Add(-time.Hour)}
	if ok, why := u.ValidAt(now); ok || why != "unverified" {
		t.Fatalf("unverified: %v %s", ok, why)
	}
}
