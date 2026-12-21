package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"sort"
	"strings"
)

// The tally is exact: weights are big rationals, thresholds are compared by cross-multiplication, and the only
// rounding is the one the policy states (applied to the required weight, still in exact integers). No floats.

// TallyEntitlement is one entitlement as the tally sees it.
type TallyEntitlement struct {
	ID         string
	SeatID     string
	Weight     *big.Rat
	Eligible   bool
	Conflicted bool
}

// TallyBallot is one accepted ballot of the current round.
type TallyBallot struct {
	EntitlementID string
	Vote          Vote
}

// Tally is the authoritative count. Every quantity is a rational rendered "n" or "n/d".
type Tally struct {
	Outcome string `json:"outcome"` // PASSED or FAILED
	Reason  string `json:"reason"`

	EligibleEntitlements int    `json:"eligible_entitlements"`
	QuorumPopulation     string `json:"quorum_population"`
	QuorumRequired       bool   `json:"quorum_required"`
	QuorumPresent        string `json:"quorum_present"`
	PresentEntitlements  int    `json:"present_entitlements"`
	QuorumMet            bool   `json:"quorum_met"`

	For          string `json:"for"`
	Against      string `json:"against"`
	Abstain      string `json:"abstain"`
	ForCount     int    `json:"for_count"`
	AgainstCount int    `json:"against_count"`
	AbstainCount int    `json:"abstain_count"`
	// ConflictedExcluded counts ballots preserved but left out of the tally by the policy's conflict rule.
	ConflictedExcluded int `json:"conflicted_excluded"`

	ThresholdBasisWeight string `json:"threshold_basis_weight"`
	RequiredWeight       string `json:"required_weight"`
	ThresholdMet         bool   `json:"threshold_met"`

	Tie                      bool `json:"tie"`
	TieResolvedByCastingVote bool `json:"tie_resolved_by_casting_vote"`
}

func ratStr(r *big.Rat) string { return r.RatString() }

func ratFloor(r *big.Rat) *big.Rat {
	q := new(big.Int).Div(r.Num(), r.Denom()) // Euclidean division; denominators are positive, so this is floor
	return new(big.Rat).SetInt(q)
}

func ratCeil(r *big.Rat) *big.Rat {
	f := ratFloor(r)
	if f.Cmp(r) == 0 {
		return f
	}
	return f.Add(f, big.NewRat(1, 1))
}

// ComputeTally applies the approved rules to the frozen population and the accepted ballots. It is a pure function:
// the same inputs always give the same Tally.
func ComputeTally(rules *PolicyRules, ents []TallyEntitlement, ballots []TallyBallot) (*Tally, error) {
	if err := rules.Validate(); err != nil {
		return nil, err
	}
	byID := make(map[string]*TallyEntitlement, len(ents))
	one := big.NewRat(1, 1)
	weight := func(e *TallyEntitlement) *big.Rat {
		if rules.WeightBasis == WeightOnePerEntitlement {
			return one
		}
		return e.Weight
	}
	pop := new(big.Rat)
	eligible := 0
	for i := range ents {
		e := &ents[i]
		byID[e.ID] = e
		if !e.Eligible {
			continue
		}
		if e.Conflicted && rules.ConflictedVoters == ConflictExcludeFromAll {
			continue
		}
		pop.Add(pop, weight(e))
		eligible++
	}

	t := &Tally{EligibleEntitlements: eligible, QuorumPopulation: ratStr(pop), QuorumRequired: *rules.Quorum.Required}
	present := new(big.Rat)
	forW, againstW, abstainW := new(big.Rat), new(big.Rat), new(big.Rat)
	var castingVote Vote
	seen := map[string]bool{}
	for _, b := range ballots {
		e, ok := byID[b.EntitlementID]
		if !ok || !e.Eligible {
			return nil, ErrEntitlementNotEligible.WithDetail("a ballot exists for an entitlement that is not eligible: " + b.EntitlementID)
		}
		if seen[b.EntitlementID] {
			return nil, ErrDuplicateBallot.WithDetail(b.EntitlementID)
		}
		seen[b.EntitlementID] = true
		if e.Conflicted && rules.ConflictedVoters == ConflictExcludeFromAll {
			t.ConflictedExcluded++
			continue
		}
		w := weight(e)
		if b.Vote != VoteAbstain || *rules.AbstentionsCountTowardQuorum {
			present.Add(present, w)
			t.PresentEntitlements++
		}
		if e.Conflicted && rules.ConflictedVoters == ConflictExcludeFromTally {
			t.ConflictedExcluded++
			continue
		}
		if rules.Tie.Mode == TieCastingVote && e.SeatID != "" && e.SeatID == rules.Tie.CastingVoteSeatID {
			castingVote = b.Vote
		}
		switch b.Vote {
		case VoteFor:
			forW.Add(forW, w)
			t.ForCount++
		case VoteAgainst:
			againstW.Add(againstW, w)
			t.AgainstCount++
		case VoteAbstain:
			abstainW.Add(abstainW, w)
			t.AbstainCount++
		}
	}
	t.QuorumPresent, t.For, t.Against, t.Abstain = ratStr(present), ratStr(forW), ratStr(againstW), ratStr(abstainW)

	// Quorum: present/population >= n/d, compared by cross-multiplication.
	t.QuorumMet = true
	if t.QuorumRequired {
		lhs := new(big.Rat).Mul(present, big.NewRat(rules.Quorum.Denominator, 1))
		rhs := new(big.Rat).Mul(pop, big.NewRat(rules.Quorum.Numerator, 1))
		t.QuorumMet = pop.Sign() > 0 && lhs.Cmp(rhs) >= 0 && t.PresentEntitlements >= rules.Quorum.MinimumPresentEntitlements
	}

	// Threshold.
	base := new(big.Rat)
	switch rules.Threshold.DenominatorBasis {
	case BasisExcludingAbstentions:
		base.Add(forW, againstW)
	case BasisIncludingAbstentions:
		base.Add(forW, againstW)
		base.Add(base, abstainW)
	case BasisEligiblePopulation:
		base.Set(pop)
	}
	req := new(big.Rat).Mul(base, big.NewRat(rules.Threshold.Numerator, rules.Threshold.Denominator))
	switch rules.Threshold.Rounding {
	case RoundUp:
		req = ratCeil(req)
	case RoundDown:
		req = ratFloor(req)
	}
	t.ThresholdBasisWeight, t.RequiredWeight = ratStr(base), ratStr(req)
	cmp := forW.Cmp(req)
	if rules.Threshold.Comparison == CompareGreaterThan {
		t.ThresholdMet = cmp > 0
	} else {
		t.ThresholdMet = cmp >= 0
	}
	// Nothing in favour can never carry a resolution, whatever the arithmetic of a zero basis says.
	if forW.Sign() == 0 {
		t.ThresholdMet = false
	}

	t.Tie = forW.Sign() > 0 && forW.Cmp(againstW) == 0
	switch {
	case !t.QuorumMet:
		t.Outcome, t.Reason = "FAILED", "quorum_not_met"
	case t.Tie && rules.Tie.Mode == TieFail:
		t.Outcome, t.Reason = "FAILED", "tie_fails"
	case t.Tie && rules.Tie.Mode == TieCastingVote:
		t.TieResolvedByCastingVote = castingVote == VoteFor
		if castingVote == VoteFor {
			t.Outcome, t.Reason = "PASSED", "tie_resolved_by_casting_vote"
		} else {
			t.Outcome, t.Reason = "FAILED", "tie_not_resolved_in_favour_by_casting_vote"
		}
	case t.ThresholdMet:
		t.Outcome, t.Reason = "PASSED", "threshold_met"
	default:
		t.Outcome, t.Reason = "FAILED", "threshold_not_met"
	}
	return t, nil
}

// Hash is the sha256 of the tally's canonical JSON.
func (t *Tally) Hash() string {
	raw, _ := json.Marshal(t)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// HashLedger is the sha256 of the accepted ballots in canonical order.
func HashLedger(ballots []Ballot) string {
	lines := make([]string, 0, len(ballots))
	for _, b := range ballots {
		proxy := ""
		if b.ProxyDelegationID != nil {
			proxy = *b.ProxyDelegationID
		}
		lines = append(lines, strings.Join([]string{b.EntitlementID, string(b.Vote), b.CastBy, b.CastPartyID, b.BindingID, b.CapacityBasis, proxy}, "|"))
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}

// TallyEntitlements adapts snapshot entitlements for ComputeTally. conflicted holds the entitlement ids with a
// recorded conflict.
func TallyEntitlements(ents []Entitlement, rules *PolicyRules, conflicted map[string]bool) ([]TallyEntitlement, error) {
	out := make([]TallyEntitlement, 0, len(ents))
	for i := range ents {
		w, err := ents[i].Weight.Rat()
		if err != nil {
			return nil, err
		}
		ok, _ := ents[i].Eligibility(rules)
		out = append(out, TallyEntitlement{ID: ents[i].EntitlementID, SeatID: ents[i].SeatID, Weight: w, Eligible: ok, Conflicted: conflicted[ents[i].EntitlementID]})
	}
	return out, nil
}
