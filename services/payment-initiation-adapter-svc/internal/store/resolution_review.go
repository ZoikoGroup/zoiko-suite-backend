package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap"

	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
	"zoiko.io/payment-initiation-adapter-svc/internal/middleware"
)

// Two-person resolution of an ambiguous attempt (tracker PY-03, CTO directive ZS-FIN-CTO-002 P1, migration 000012).
// The service checks every rule first; the database holds them again (CHECKs, the guard trigger, the partial unique
// indexes) and its refusals are mapped to the same errors.

const proposalColumns = `proposal_id::text, tenant_id::text, attempt_id::text, proposed_status, note, evidence_ref, provider_ref,
	payload_digest, proposed_by_principal_id, proposed_at, status, reviewed_by_principal_id, reviewed_at, review_note`

func scanProposal(row pgx.Row) (*domain.ResolutionProposal, error) {
	p := &domain.ResolutionProposal{}
	err := row.Scan(&p.ProposalID, &p.TenantID, &p.AttemptID, &p.ProposedStatus, &p.Note, &p.EvidenceRef, &p.ProviderRef,
		&p.PayloadDigest, &p.ProposedByPrincipalID, &p.ProposedAt, &p.Status, &p.ReviewedByPrincipalID, &p.ReviewedAt, &p.ReviewNote)
	if err != nil {
		return nil, err
	}
	return p, nil
}

// lockedAttempt is what a review needs of the attempt, read under FOR UPDATE so a send, a provider answer or another
// review cannot change it meanwhile.
type lockedAttempt struct {
	tenantID  *string
	status    domain.AttemptStatus
	creator   string
	sendCount int
}

func lockAttemptForReview(ctx context.Context, tx pgx.Tx, attemptID string) (*lockedAttempt, error) {
	var a lockedAttempt
	err := tx.QueryRow(ctx, `
		SELECT tenant_id::text, status, created_by_principal_id, send_count FROM payment_initiation_attempts
		WHERE attempt_id = $1 AND (tenant_id IS NULL OR tenant_id::text = NULLIF($2, ''))
		FOR UPDATE`, attemptID, middleware.TenantFromContext(ctx)).Scan(&a.tenantID, &a.status, &a.creator, &a.sendCount)
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return nil, domain.ErrAttemptNotFound
	}
	return &a, err
}

// reviewConstraintErr maps the database's refusals to the service's own errors.
func reviewConstraintErr(err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}
	switch pgErr.ConstraintName {
	case "sod_resolution_proposer_not_creator", "payment_attempts_resolver_not_creator":
		return domain.ErrResolverIsCreator
	case "sod_resolution_reviewer_not_proposer":
		return domain.ErrReviewerIsProposer
	case "sod_resolution_reviewer_not_creator", "payment_attempts_resolution_reviewed":
		return domain.ErrReviewerIsCreator
	case "uq_resolution_proposal_one_pending":
		return domain.ErrResolutionPendingReview
	}
	return err
}

func (s *PgStore) reviewErr(op string, err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrInvalidTransition // the guarded UPDATE matched nothing: the attempt moved
	}
	if mapped := reviewConstraintErr(err); mapped != err {
		return mapped
	}
	for _, known := range []error{domain.ErrAttemptNotFound, domain.ErrInvalidTransition, domain.ErrResolverIsCreator,
		domain.ErrReviewerIsProposer, domain.ErrReviewerIsCreator, domain.ErrResolutionPendingReview,
		domain.ErrResolutionProposalNotFound, domain.ErrResolutionProposalDecided, domain.ErrResolutionProposalStale} {
		if errors.Is(err, known) {
			return err
		}
	}
	s.log.Error("pg "+op+" failed", zap.Error(err))
	return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
}

// ProposeResolution records a proposed outcome of a PENDING_UNKNOWN attempt. The attempt does not change. The same
// proposer repeating the same proposal gets it back (replayed true), whether it is still under review or was confirmed;
// anything else while a proposal is under review is ErrResolutionPendingReview.
func (s *PgStore) ProposeResolution(ctx context.Context, attemptID string, req domain.ResolveAmbiguousRequest, principalID string) (*domain.ResolutionProposal, bool, error) {
	digest := domain.ResolutionDigest(attemptID, req)
	var out *domain.ResolutionProposal
	replayed := false
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		a, err := lockAttemptForReview(ctx, tx, attemptID)
		if err != nil {
			return err
		}
		prior, err := scanProposal(tx.QueryRow(ctx, `
			SELECT `+proposalColumns+` FROM ambiguous_resolution_proposals
			WHERE attempt_id = $1 AND (tenant_id IS NULL OR tenant_id::text = NULLIF($2, '')) AND status IN ('PENDING_REVIEW', 'CONFIRMED')
			ORDER BY proposed_at DESC LIMIT 1`, attemptID, middleware.TenantFromContext(ctx)))
		switch {
		case err == nil && prior.PayloadDigest == digest && prior.ProposedByPrincipalID == principalID:
			out, replayed = prior, true
			return nil
		case err == nil && prior.Status == domain.ProposalPendingReview:
			return domain.ErrResolutionPendingReview
		case err != nil && !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		if !domain.CanResolveAmbiguous(a.status) {
			return domain.ErrInvalidTransition
		}
		if principalID == a.creator {
			return domain.ErrResolverIsCreator
		}
		out, err = scanProposal(tx.QueryRow(ctx, `
			INSERT INTO ambiguous_resolution_proposals (proposal_id, tenant_id, attempt_id, proposed_status, note, evidence_ref,
				provider_ref, payload_digest, send_count_at_proposal, proposed_by_principal_id)
			VALUES ($1, $2::uuid, $3, $4, $5, $6, $7, $8, $9, $10)
			RETURNING `+proposalColumns,
			uuid.NewString(), a.tenantID, attemptID, string(req.ResolvedStatus), req.Note, req.EvidenceRef, req.ProviderRef,
			digest, a.sendCount, principalID))
		if err != nil {
			return err
		}
		return s.recordEvent(ctx, tx, a.tenantID, attemptID, domain.EventResolutionProposed,
			fmt.Sprintf("%s proposed (proposal %s): %s", req.ResolvedStatus, out.ProposalID, req.Note), principalID)
	})
	if err != nil {
		return nil, false, s.reviewErr("ProposeResolution", err)
	}
	return out, replayed, nil
}

// lockProposal reads a proposal of attemptID under FOR UPDATE.
func lockProposal(ctx context.Context, tx pgx.Tx, attemptID, proposalID string) (*domain.ResolutionProposal, int, error) {
	var sendCount int
	p := &domain.ResolutionProposal{}
	err := tx.QueryRow(ctx, `
		SELECT `+proposalColumns+`, send_count_at_proposal FROM ambiguous_resolution_proposals
		WHERE proposal_id = $1 AND attempt_id = $2 AND (tenant_id IS NULL OR tenant_id::text = NULLIF($3, ''))
		FOR UPDATE`, proposalID, attemptID, middleware.TenantFromContext(ctx)).Scan(
		&p.ProposalID, &p.TenantID, &p.AttemptID, &p.ProposedStatus, &p.Note, &p.EvidenceRef, &p.ProviderRef,
		&p.PayloadDigest, &p.ProposedByPrincipalID, &p.ProposedAt, &p.Status, &p.ReviewedByPrincipalID, &p.ReviewedAt, &p.ReviewNote,
		&sendCount)
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return nil, 0, domain.ErrResolutionProposalNotFound
	}
	return p, sendCount, err
}

// ConfirmResolution is the second person's confirmation: in one transaction the proposal is CONFIRMED, the attempt
// takes the proposed outcome (resolved by the proposer, confirmed by the reviewer) and the outcome event is published,
// once. The same reviewer confirming again gets the resolved attempt back.
func (s *PgStore) ConfirmResolution(ctx context.Context, attemptID, proposalID, reviewerID, correlationID string) (*domain.PaymentInitiationAttempt, error) {
	var out *domain.PaymentInitiationAttempt
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		a, err := lockAttemptForReview(ctx, tx, attemptID)
		if err != nil {
			return err
		}
		p, sendCount, err := lockProposal(ctx, tx, attemptID, proposalID)
		if err != nil {
			return err
		}
		if p.Status == domain.ProposalConfirmed && p.ReviewedByPrincipalID == reviewerID {
			out, err = scanAttempt(tx.QueryRow(ctx, `SELECT `+attemptColumns+` FROM payment_initiation_attempts WHERE attempt_id = $1`, attemptID))
			return err
		}
		switch {
		case p.Status != domain.ProposalPendingReview:
			return domain.ErrResolutionProposalDecided
		case reviewerID == p.ProposedByPrincipalID:
			return domain.ErrReviewerIsProposer
		case reviewerID == a.creator:
			return domain.ErrReviewerIsCreator
		case !domain.CanResolveAmbiguous(a.status):
			return domain.ErrInvalidTransition
		case a.sendCount != sendCount:
			return domain.ErrResolutionProposalStale
		}
		if _, err := tx.Exec(ctx, `
			UPDATE ambiguous_resolution_proposals SET status = 'CONFIRMED', reviewed_by_principal_id = $2, reviewed_at = now()
			WHERE proposal_id = $1 AND status = 'PENDING_REVIEW'`, proposalID, reviewerID); err != nil {
			return err
		}
		out, err = scanAttempt(tx.QueryRow(ctx, `
			UPDATE payment_initiation_attempts SET status = $2, ambiguous_resolution_note = $3, resolved_at = NOW(), updated_at = NOW(),
				resolution_evidence_ref = $4, resolved_by_principal_id = $5, resolution_proposal_id = $7,
				resolution_confirmed_by_principal_id = $8,
				provider_request_id = CASE WHEN $2 = 'SUBMITTED' THEN $6 ELSE provider_request_id END,
				submitted_at = CASE WHEN $2 = 'SUBMITTED' THEN NOW() ELSE submitted_at END,
				rejection_reason = CASE WHEN $2 = 'REJECTED_BEFORE_SUBMISSION' THEN $3 ELSE rejection_reason END
			WHERE attempt_id = $1 AND status = 'PENDING_UNKNOWN' AND send_count = $9
			RETURNING `+attemptColumns,
			attemptID, string(p.ProposedStatus), p.Note, p.EvidenceRef, p.ProposedByPrincipalID, p.ProviderRef, proposalID, reviewerID, sendCount))
		if err != nil {
			return err
		}
		if err := s.recordEvent(ctx, tx, out.TenantID, attemptID, domain.EventAmbiguousResolved,
			fmt.Sprintf("%s confirmed (proposal %s, proposed by %s): %s", p.ProposedStatus, proposalID, p.ProposedByPrincipalID, p.Note), reviewerID); err != nil {
			return err
		}
		resolution := map[string]any{
			"resolution": "MANUAL", "evidence_ref": p.EvidenceRef, "resolution_proposal_id": proposalID,
			"resolution_digest": p.PayloadDigest, "proposed_by_principal_id": p.ProposedByPrincipalID,
			"confirmed_by_principal_id": reviewerID,
		}
		if p.ProposedStatus == domain.StatusSubmitted {
			resolution["provider_ref"] = p.ProviderRef
			return s.enqueueEvent(ctx, tx, "com.zoikosuite.banking.payment-initiation-attempt.submitted", "PAYMENT_SUBMITTED",
				"payment-initiation-attempt", attemptID, attemptTenantString(out), out.LegalEntityID, reviewerID, correlationID,
				attemptEventData(out, resolution))
		}
		resolution["reason"] = p.Note
		return s.enqueueEvent(ctx, tx, "com.zoikosuite.banking.payment-initiation-attempt.rejected", "PAYMENT_SUBMISSION_REJECTED",
			"payment-initiation-attempt", attemptID, attemptTenantString(out), out.LegalEntityID, reviewerID, correlationID,
			attemptEventData(out, resolution))
	})
	if err != nil {
		return nil, s.reviewErr("ConfirmResolution", err)
	}
	return out, nil
}

// DeclineResolution is the reviewer finding the proposal inconclusive or wrong: the proposal is DECLINED with the
// reason and the attempt stays PENDING_UNKNOWN (escalated, not guessed). It may be declined whatever the attempt's state,
// so a proposal overtaken by the provider's own answer can be closed. The same reviewer declining again gets it back.
func (s *PgStore) DeclineResolution(ctx context.Context, attemptID, proposalID, reviewerID, reason string) (*domain.ResolutionProposal, error) {
	var out *domain.ResolutionProposal
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		a, err := lockAttemptForReview(ctx, tx, attemptID)
		if err != nil {
			return err
		}
		p, _, err := lockProposal(ctx, tx, attemptID, proposalID)
		if err != nil {
			return err
		}
		if p.Status == domain.ProposalDeclined && p.ReviewedByPrincipalID == reviewerID && p.ReviewNote == reason {
			out = p
			return nil
		}
		switch {
		case p.Status != domain.ProposalPendingReview:
			return domain.ErrResolutionProposalDecided
		case reviewerID == p.ProposedByPrincipalID:
			return domain.ErrReviewerIsProposer
		case reviewerID == a.creator:
			return domain.ErrReviewerIsCreator
		}
		out, err = scanProposal(tx.QueryRow(ctx, `
			UPDATE ambiguous_resolution_proposals SET status = 'DECLINED', reviewed_by_principal_id = $2, reviewed_at = now(), review_note = $3
			WHERE proposal_id = $1 AND status = 'PENDING_REVIEW'
			RETURNING `+proposalColumns, proposalID, reviewerID, reason))
		if err != nil {
			return err
		}
		return s.recordEvent(ctx, tx, a.tenantID, attemptID, domain.EventResolutionDeclined,
			fmt.Sprintf("proposal %s declined: %s", proposalID, reason), reviewerID)
	})
	if err != nil {
		return nil, s.reviewErr("DeclineResolution", err)
	}
	return out, nil
}

// ListResolutionProposals returns an attempt's proposals, oldest first.
func (s *PgStore) ListResolutionProposals(ctx context.Context, attemptID string) ([]domain.ResolutionProposal, error) {
	out := []domain.ResolutionProposal{}
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+proposalColumns+` FROM ambiguous_resolution_proposals
			WHERE attempt_id = $1 AND (tenant_id IS NULL OR tenant_id::text = NULLIF($2, ''))
			ORDER BY proposed_at, proposal_id`, attemptID, middleware.TenantFromContext(ctx))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			p, err := scanProposal(rows)
			if err != nil {
				return err
			}
			out = append(out, *p)
		}
		return rows.Err()
	})
	if isInvalidUUID(err) {
		return []domain.ResolutionProposal{}, nil
	}
	if err != nil {
		s.log.Error("pg ListResolutionProposals failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}
