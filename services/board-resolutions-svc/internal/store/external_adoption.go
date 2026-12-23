package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/board-resolutions-svc/internal/domain"
)

// External (paper / minuted) adoption. The decision was taken outside this service, so no votes are simulated:
// the record carries the adoption evidence and an independent verifier, and the resolution moves to
// ADOPTED_EXTERNAL, a status distinct from PASSED (digitally voted).

func getAdoptionTx(ctx context.Context, tx pgx.Tx, tenantID, id string) (*domain.ExternalAdoption, error) {
	var a domain.ExternalAdoption
	var digest *string
	err := tx.QueryRow(ctx, `SELECT resolution_id, adoption_method, TO_CHAR(adopted_on,'YYYY-MM-DD'), evidence_vault_id, evidence_digest, statement,
		text_digest, recorded_by, recorded_at, verified_by, verified_at, verification_evidence_ref
		FROM board_resolution_external_adoptions WHERE resolution_id=$1 AND tenant_id=$2`, id, tenantID).Scan(
		&a.ResolutionID, &a.AdoptionMethod, &a.AdoptedOn, &a.EvidenceVaultID, &digest, &a.Statement, &a.TextDigest, &a.RecordedBy,
		&a.RecordedAt, &a.VerifiedBy, &a.VerifiedAt, &a.VerificationEvidenceRef)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrNotFound.WithDetail("external adoption")
	}
	if err != nil {
		return nil, mapPgError(err)
	}
	a.EvidenceDigest = derefStr(digest)
	a.Status, a.VoteLedger = "PENDING_VERIFICATION", "NOT_APPLICABLE"
	if a.VerifiedBy != nil {
		a.Status = "VERIFIED"
	}
	return &a, nil
}

func (s *PgStore) GetExternalAdoption(ctx context.Context, id string) (*domain.ExternalAdoption, error) {
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := scanResolution(ctx, tx, id, tenantID, false); err != nil {
		return nil, err
	}
	return getAdoptionTx(ctx, tx, tenantID, id)
}

func (s *PgStore) RecordExternalAdoption(ctx context.Context, id, actorID string, req domain.RecordExternalAdoptionRequest) (*domain.ExternalAdoption, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	r, err := scanResolution(ctx, tx, id, tenantID, true)
	if err != nil {
		return nil, err
	}
	// Only an undecided resolution that voting has not been opened on: a digital vote and an external adoption are
	// two different ways of deciding it, never both.
	if r.Status != domain.ResolutionStatusProposed || r.Lifecycle.VotingPolicyID != nil {
		return nil, domain.ErrInvalidState.WithDetail("an external adoption can only be recorded on a PROPOSED resolution with no voting open")
	}
	now := time.Now().UTC()
	if _, err := tx.Exec(ctx, `
		INSERT INTO board_resolution_external_adoptions (resolution_id, tenant_id, adoption_method, adopted_on, evidence_vault_id, evidence_digest,
		  statement, text_digest, recorded_by, recorded_at)
		VALUES ($1,$2,$3,$4::date,$5,$6,$7,$8,$9,$10)`,
		id, tenantID, req.AdoptionMethod, req.AdoptedOn, strings.TrimSpace(req.EvidenceVaultID), nullableText(strings.TrimSpace(req.EvidenceDigest)),
		strings.TrimSpace(req.Statement), domain.ContentDigest(r.Content), actorID, now); err != nil {
		if isUniqueViolation(err) {
			return nil, domain.ErrExternalAdoptionExists
		}
		return nil, mapPgError(err)
	}
	a, err := getAdoptionTx(ctx, tx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if err := s.commit(ctx, tx, a); err != nil {
		return nil, err
	}
	return a, nil
}

func (s *PgStore) VerifyExternalAdoption(ctx context.Context, id, actorID string, req domain.VerifyExternalAdoptionRequest) (*domain.BoardResolution, *domain.ExternalAdoption, error) {
	if strings.TrimSpace(req.VerificationEvidenceRef) == "" {
		return nil, nil, domain.ErrInvalidField
	}
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	r, err := scanResolution(ctx, tx, id, tenantID, true)
	if err != nil {
		return nil, nil, err
	}
	a, err := getAdoptionTx(ctx, tx, tenantID, id)
	if err != nil {
		return nil, nil, err
	}
	if a.VerifiedBy != nil || r.Status != domain.ResolutionStatusProposed {
		return nil, nil, domain.ErrExternalAdoptionState
	}
	// Independent: not whoever recorded it, and not the resolution's drafter.
	if actorID == a.RecordedBy || actorID == r.CreatedBy {
		return nil, nil, domain.ErrSelfApprovalNotAllowed
	}
	// The adopted text is the text that was recorded; a change since is a new decision.
	if domain.ContentDigest(r.Content) != a.TextDigest {
		return nil, nil, domain.ErrProposalTextChanged
	}
	now := time.Now().UTC()
	if _, err := tx.Exec(ctx, `UPDATE board_resolution_external_adoptions SET verified_by=$1, verified_at=$2, verification_evidence_ref=$3
		WHERE resolution_id=$4 AND tenant_id=$5`, actorID, now, strings.TrimSpace(req.VerificationEvidenceRef), id, tenantID); err != nil {
		return nil, nil, mapPgError(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE board_resolutions SET status='ADOPTED_EXTERNAL', adopted_external=true, voting_closed_at=$1, updated_at=$1
		WHERE resolution_id=$2 AND tenant_id=$3`, now, id, tenantID); err != nil {
		return nil, nil, mapPgError(err)
	}
	if a, err = getAdoptionTx(ctx, tx, tenantID, id); err != nil {
		return nil, nil, err
	}
	if r, err = scanResolution(ctx, tx, id, tenantID, false); err != nil {
		return nil, nil, err
	}
	if err := s.commit(ctx, tx, []any{r, a}); err != nil {
		return nil, nil, err
	}
	return r, a, nil
}
