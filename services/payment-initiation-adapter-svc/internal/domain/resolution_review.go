package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

// Two-person resolution of an ambiguous attempt (tracker PY-03, CTO directive ZS-FIN-CTO-002 P1, SPEC_DEVIATIONS B19).
//
// An independent resolver proposes the outcome (SUBMITTED, or confirmed not submitted) with its evidence; a second
// authorized reviewer, who is neither the payment's creator nor the proposer, confirms it or declines it. Only a
// confirmation changes the attempt and publishes its outcome, once. A declined proposal leaves the attempt
// PENDING_UNKNOWN: an inconclusive case stays unknown and is escalated, never guessed.

// Resolution proposal statuses.
const (
	ProposalPendingReview = "PENDING_REVIEW"
	ProposalConfirmed     = "CONFIRMED"
	ProposalDeclined      = "DECLINED"
)

// Attempt events recorded by the review (attempt_events; not outbox events).
const (
	EventResolutionProposed = "PAYMENT_SUBMISSION_RESOLUTION_PROPOSED"
	EventResolutionDeclined = "PAYMENT_SUBMISSION_RESOLUTION_DECLINED"
)

// ResolutionProposal is one proposed resolution of a PENDING_UNKNOWN attempt and its review.
type ResolutionProposal struct {
	ProposalID     string
	TenantID       *string
	AttemptID      string
	ProposedStatus AttemptStatus
	Note           string
	EvidenceRef    string
	ProviderRef    string
	// PayloadDigest is ResolutionDigest of what was proposed: the identity of the proposal, carried on the outcome
	// event so a consumer can tell a replay of the same outcome from a conflicting one.
	PayloadDigest         string
	ProposedByPrincipalID string
	ProposedAt            time.Time
	Status                string
	ReviewedByPrincipalID string
	ReviewedAt            *time.Time
	ReviewNote            string
}

// DeclineResolutionRequest is the reviewer's reason for not confirming a proposal.
type DeclineResolutionRequest struct {
	Reason string
}

// ResolutionDigest is the sha256 (hex) of the attempt id and the normalized proposal: the outcome, the note, the
// evidence and the provider reference. req must be normalized (NormalizeResolution).
func ResolutionDigest(attemptID string, req ResolveAmbiguousRequest) string {
	b, _ := json.Marshal([]string{strings.ToLower(attemptID), string(req.ResolvedStatus), req.Note, req.EvidenceRef, req.ProviderRef})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

const (
	ErrReviewerIsProposer         = sentinel("the principal who proposed a resolution cannot review it")
	ErrReviewerIsCreator          = sentinel("the principal who created the payment cannot review its outcome")
	ErrResolutionPendingReview    = sentinel("another resolution of this attempt is pending review; it must be confirmed or declined first")
	ErrResolutionProposalNotFound = sentinel("resolution proposal not found")
	ErrResolutionProposalDecided  = sentinel("resolution proposal has already been reviewed")
	// ErrResolutionProposalStale: the attempt was sent again after the proposal, so the evidence judged an earlier send.
	ErrResolutionProposalStale = sentinel("the attempt was sent again after this proposal; decline it and propose again from the latest evidence")
	ErrDeclineReasonRequired   = sentinel("declining a resolution needs a Reason (at most 2000 characters)")
)
