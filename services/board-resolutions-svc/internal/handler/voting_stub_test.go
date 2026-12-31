package handler

import (
	"context"
	"time"

	"zoiko.io/board-resolutions-svc/internal/domain"
)

// Stub implementations of the policy-voting surface the legacy-shaped tests drive. By convention of this fake, the
// principal "p" holds the entitlement "ent-p"; the real eligibility, binding and tally rules are exercised against
// Postgres in the store package and as pure functions in the domain package.

func (s *stubStore) OpenPolicyVoting(_ context.Context, id, actorID, policyID, snapshotID string) (*domain.BoardResolution, error) {
	r, ok := s.resolutions[id]
	if !ok {
		return nil, domain.ErrResolutionNotFound
	}
	if r.Status != domain.ResolutionStatusProposed {
		if r.Status.IsFinal() {
			return nil, domain.ErrResolutionAlreadyFinalized
		}
		return nil, domain.ErrResolutionNotOpen
	}
	r.Status = domain.ResolutionStatusOpen
	r.Lifecycle.VotingPolicyID, r.Lifecycle.EntitlementSnapshotID, r.Lifecycle.VotingOpenedBy = &policyID, &snapshotID, &actorID
	return r, nil
}

func (s *stubStore) CastBallot(_ context.Context, id, actorID string, req domain.CastBallotRequest, _ bool) (*domain.Ballot, error) {
	r, ok := s.resolutions[id]
	if !ok {
		return nil, domain.ErrResolutionNotFound
	}
	if r.Status != domain.ResolutionStatusOpen {
		return nil, domain.ErrVotingNotOpen
	}
	if req.EntitlementID == "" {
		return nil, domain.ErrEntitlementRequired
	}
	if req.EntitlementID != "ent-"+actorID {
		return nil, domain.ErrProxyNotAuthorized
	}
	for _, v := range s.votes[id] {
		if v.VoterPrincipalID == req.EntitlementID {
			return nil, domain.ErrDuplicateBallot
		}
	}
	s.votes[id] = append(s.votes[id], domain.CastVoteRecord{ResolutionID: id, VoterPrincipalID: req.EntitlementID, Vote: req.Vote, CastBy: actorID})
	switch req.Vote {
	case domain.VoteFor:
		r.VotesFor++
	case domain.VoteAgainst:
		r.VotesAgainst++
	default:
		r.Abstentions++
	}
	return &domain.Ballot{BallotID: "b-1", ResolutionID: id, EntitlementID: req.EntitlementID, Vote: req.Vote, CastBy: actorID, CastAt: time.Now()}, nil
}

func (s *stubStore) CertifyVoting(_ context.Context, id, certifierID string, req *domain.CloseVotingRequest) (*domain.BoardResolution, *domain.Certification, error) {
	r, ok := s.resolutions[id]
	if !ok {
		return nil, nil, domain.ErrResolutionNotFound
	}
	if r.Status != domain.ResolutionStatusOpen {
		return nil, nil, domain.ErrResolutionNotOpen
	}
	if r.Lifecycle.VotingOpenedBy != nil && *r.Lifecycle.VotingOpenedBy == certifierID {
		return nil, nil, domain.ErrNotIndependent
	}
	if r.CreatedBy == certifierID {
		return nil, nil, domain.ErrSelfApprovalNotAllowed
	}
	outcome := "FAILED"
	r.Status = domain.ResolutionStatusFailed
	if r.VotesFor > r.VotesAgainst {
		outcome, r.Status = "PASSED", domain.ResolutionStatusPassed
		r.PassedBy, r.DocumentVaultID = &certifierID, req.DocumentVaultID
	}
	return r, &domain.Certification{CertificationID: "cert-1", ResolutionID: id, Outcome: outcome, CertifiedBy: certifierID, AuthorityEvidenceOnly: true}, nil
}

func (s *stubStore) RestartVoting(_ context.Context, id, actorID string, req domain.RestartVotingRequest) (*domain.BoardResolution, *domain.VotingRestart, error) {
	r, ok := s.resolutions[id]
	if !ok {
		return nil, nil, domain.ErrResolutionNotFound
	}
	if r.Lifecycle.VotingPolicyID == nil {
		return nil, nil, domain.ErrVotingPolicyRequired
	}
	if r.Status != domain.ResolutionStatusOpen {
		return nil, nil, domain.ErrResolutionNotOpen
	}
	n := len(s.votes[id])
	s.votes[id] = nil
	r.Status, r.Lifecycle.VotingPolicyID, r.Lifecycle.EntitlementSnapshotID = domain.ResolutionStatusProposed, nil, nil
	r.Lifecycle.VotingRound++
	return r, &domain.VotingRestart{RestartID: "rs-1", ResolutionID: id, Reason: req.Reason, RestartedBy: actorID, BallotsInvalidated: n}, nil
}
