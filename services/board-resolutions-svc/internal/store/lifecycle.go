package store

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/board-resolutions-svc/internal/domain"
)

// LifecycleStore is the persistence for the LEG-04 lifecycle commands added by the spec audit. PgStore implements it.
type LifecycleStore interface {
	ProposeResolution(ctx context.Context, id, actorID string) (*domain.BoardResolution, error)
	// AmendResolutionText replaces the text. While voting is Open it voids every vote already cast (kept in the
	// invalidation ledger) and returns how many it voided.
	AmendResolutionText(ctx context.Context, id, actorID string, req domain.AmendTextRequest) (*domain.BoardResolution, int, error)
	DeclareConflict(ctx context.Context, id, declarantID string, req domain.DeclareConflictRequest) (*domain.ConflictDeclaration, error)
	ApproveMinutes(ctx context.Context, id, actorID string, req domain.ApproveMinutesRequest) (*domain.BoardResolution, error)
	ExecuteResolution(ctx context.Context, id, actorID string, req domain.ExecuteResolutionRequest) (*domain.BoardResolution, error)
	ArchiveResolution(ctx context.Context, id, actorID string, req domain.ArchiveRequest) (*domain.BoardResolution, error)
	GetResolutionEvidence(ctx context.Context, id string) (*domain.ResolutionEvidence, error)
}

// begin opens a tenant-scoped transaction and, when lock is set, reads the resolution FOR UPDATE.
func (s *PgStore) beginResolution(ctx context.Context, id string) (pgx.Tx, string, *domain.BoardResolution, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, "", nil, err
	}
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		_ = tx.Rollback(ctx)
		return nil, "", nil, err
	}
	r, err := scanResolution(ctx, tx, id, tenantID, true)
	if err != nil {
		_ = tx.Rollback(ctx)
		return nil, "", nil, err
	}
	return tx, tenantID, r, nil
}

func (s *PgStore) ProposeResolution(ctx context.Context, id, actorID string) (*domain.BoardResolution, error) {
	tx, tenantID, r, err := s.beginResolution(ctx, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if r.Status != domain.ResolutionStatusDraft {
		return nil, domain.ErrNotDraft
	}
	now := time.Now().UTC()
	if _, err := tx.Exec(ctx,
		`UPDATE board_resolutions SET status='PROPOSED', proposed_at=$1, updated_at=$1 WHERE resolution_id=$2 AND tenant_id=$3`,
		now, id, tenantID); err != nil {
		return nil, mapPgError(err)
	}
	r.Status = domain.ResolutionStatusProposed
	r.Lifecycle.ProposedAt = &now
	r.UpdatedAt = now
	if err := refreshRowVersion(ctx, tx, id, tenantID, r); err != nil {
		return nil, err
	}
	if err := s.commit(ctx, tx, r); err != nil {
		return nil, err
	}
	return r, nil
}

func (s *PgStore) AmendResolutionText(ctx context.Context, id, actorID string, req domain.AmendTextRequest) (*domain.BoardResolution, int, error) {
	if strings.TrimSpace(req.Content) == "" {
		return nil, 0, domain.ErrInvalidField
	}
	if strings.TrimSpace(req.Reason) == "" {
		return nil, 0, domain.ErrReasonRequired
	}
	tx, tenantID, r, err := s.beginResolution(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	switch r.Status {
	case domain.ResolutionStatusDraft, domain.ResolutionStatusProposed, domain.ResolutionStatusOpen:
	default:
		return nil, 0, domain.ErrTextLocked
	}
	if r.Status == domain.ResolutionStatusOpen && r.Lifecycle.VotingPolicyID != nil {
		// Voting is open under a frozen policy and population: the text may not move under the ballots. A controlled
		// restart releases them first.
		return nil, 0, domain.ErrControlledRestartRequired
	}
	digest := domain.ContentDigest(req.Content)
	if digest == r.Lifecycle.ContentDigest {
		return nil, 0, domain.ErrTextUnchanged
	}

	now := time.Now().UTC()
	invalidated := 0
	if r.Status == domain.ResolutionStatusOpen {
		// LEG-04 6.1: changing the text after voting begins invalidates the votes already cast. They are copied to the
		// invalidation ledger first (a vote is evidence), then removed from the live ledger. A controlled-amendment
		// exception is a jurisdiction rule this service does not hold, so none is applied.
		tag, err := tx.Exec(ctx, `
			INSERT INTO board_resolution_vote_invalidations
				(resolution_id, tenant_id, voter_principal_id, vote, cast_at, cast_by, text_version, invalidated_at, invalidated_by, reason)
			SELECT resolution_id, tenant_id, voter_principal_id, vote, cast_at, cast_by, $3, $4, $5, $6
			  FROM board_resolution_votes WHERE resolution_id=$1 AND tenant_id=$2`,
			id, tenantID, r.Lifecycle.TextVersion, now, actorID, strings.TrimSpace(req.Reason))
		if err != nil {
			return nil, 0, mapPgError(err)
		}
		invalidated = int(tag.RowsAffected())
		if _, err := tx.Exec(ctx,
			`DELETE FROM board_resolution_votes WHERE resolution_id=$1 AND tenant_id=$2`, id, tenantID); err != nil {
			return nil, 0, mapPgError(err)
		}
	}
	version := r.Lifecycle.TextVersion + 1
	if _, err := tx.Exec(ctx, `
		INSERT INTO board_resolution_text_versions
			(resolution_id, tenant_id, version, content, content_digest, changed_by, changed_at, reason, votes_invalidated)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		id, tenantID, version, req.Content, digest, actorID, now, strings.TrimSpace(req.Reason), invalidated); err != nil {
		return nil, 0, mapPgError(err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE board_resolutions
		   SET content=$1, content_digest=$2, text_version=$3, quorum_met_at=NULL, updated_at=$4
		 WHERE resolution_id=$5 AND tenant_id=$6`,
		req.Content, digest, version, now, id, tenantID); err != nil {
		return nil, 0, mapPgError(err)
	}
	r.Content, r.Lifecycle.ContentDigest, r.Lifecycle.TextVersion, r.Lifecycle.QuorumMetAt, r.UpdatedAt = req.Content, digest, version, nil, now
	if err := refreshRowVersion(ctx, tx, id, tenantID, r); err != nil {
		return nil, 0, err
	}
	if err := s.commit(ctx, tx, []any{r, invalidated}); err != nil {
		return nil, 0, err
	}
	return r, invalidated, nil
}

func (s *PgStore) DeclareConflict(ctx context.Context, id, declarantID string, req domain.DeclareConflictRequest) (*domain.ConflictDeclaration, error) {
	if strings.TrimSpace(req.Nature) == "" {
		return nil, domain.ErrReasonRequired
	}
	tx, tenantID, r, err := s.beginResolution(ctx, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if r.Status != domain.ResolutionStatusOpen {
		return nil, domain.ErrResolutionNotOpen
	}
	var onRoster bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM board_resolution_voter_roster WHERE resolution_id=$1 AND tenant_id=$2 AND voter_principal_id=$3)`,
		id, tenantID, declarantID).Scan(&onRoster); err != nil {
		return nil, mapPgError(err)
	}
	if !onRoster {
		return nil, domain.ErrNotEligibleVoter
	}
	c := &domain.ConflictDeclaration{
		ConflictID: "cfl-" + uuid.New().String(), ResolutionID: id, VoterPrincipalID: declarantID,
		Nature: strings.TrimSpace(req.Nature), DeclaredAt: time.Now().UTC(), DeclaredBy: declarantID,
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO board_resolution_conflicts (conflict_id, resolution_id, tenant_id, voter_principal_id, nature, declared_at, declared_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		c.ConflictID, id, tenantID, declarantID, c.Nature, c.DeclaredAt, declarantID); err != nil {
		return nil, mapPgError(err)
	}
	if err := s.commit(ctx, tx, c); err != nil {
		return nil, err
	}
	return c, nil
}

func (s *PgStore) ApproveMinutes(ctx context.Context, id, actorID string, req domain.ApproveMinutesRequest) (*domain.BoardResolution, error) {
	if strings.TrimSpace(req.MinutesDocumentVaultID) == "" {
		return nil, domain.ErrInvalidField
	}
	tx, tenantID, r, err := s.beginResolution(ctx, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	switch r.Status {
	case domain.ResolutionStatusPassed, domain.ResolutionStatusFailed, domain.ResolutionStatusExecuted, domain.ResolutionStatusSuperseded,
		domain.ResolutionStatusAdoptedExternal:
	case domain.ResolutionStatusArchived:
		return nil, domain.ErrResolutionAlreadyFinalized
	default:
		return nil, domain.ErrNotDecided
	}
	if r.Lifecycle.MinutesApprovedAt != nil {
		return nil, domain.ErrMinutesAlreadyApproved
	}
	if r.CreatedBy == actorID {
		return nil, domain.ErrSelfApprovalNotAllowed
	}
	now := time.Now().UTC()
	var digest *string
	if d := strings.TrimSpace(req.MinutesDigest); d != "" {
		digest = &d
	}
	vault := strings.TrimSpace(req.MinutesDocumentVaultID)
	if _, err := tx.Exec(ctx, `
		UPDATE board_resolutions
		   SET minutes_vault_id=$1, minutes_digest=$2, minutes_approved_by=$3, minutes_approved_at=$4, updated_at=$4
		 WHERE resolution_id=$5 AND tenant_id=$6`,
		vault, digest, actorID, now, id, tenantID); err != nil {
		return nil, mapPgError(err)
	}
	r.Lifecycle.MinutesVaultID, r.Lifecycle.MinutesDigest, r.Lifecycle.MinutesApprovedBy, r.Lifecycle.MinutesApprovedAt = &vault, digest, &actorID, &now
	r.UpdatedAt = now
	if err := refreshRowVersion(ctx, tx, id, tenantID, r); err != nil {
		return nil, err
	}
	if err := s.commit(ctx, tx, r); err != nil {
		return nil, err
	}
	return r, nil
}

func (s *PgStore) ExecuteResolution(ctx context.Context, id, actorID string, req domain.ExecuteResolutionRequest) (*domain.BoardResolution, error) {
	if strings.TrimSpace(req.ExecutionDocumentVaultID) == "" {
		return nil, domain.ErrInvalidField
	}
	tx, tenantID, r, err := s.beginResolution(ctx, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if r.Status != domain.ResolutionStatusPassed && r.Status != domain.ResolutionStatusAdoptedExternal {
		return nil, domain.ErrNotPassedForExecution
	}
	if r.CreatedBy == actorID {
		return nil, domain.ErrSelfApprovalNotAllowed
	}
	// Execution applies to the text that was voted on; a stored text that drifted from its frozen digest is refused.
	if r.Lifecycle.ContentDigest != "" && domain.ContentDigest(r.Content) != r.Lifecycle.ContentDigest {
		return nil, domain.ErrTextChanged
	}
	now := time.Now().UTC()
	vault := strings.TrimSpace(req.ExecutionDocumentVaultID)
	var ref *string
	if v := strings.TrimSpace(req.ExecutionReference); v != "" {
		ref = &v
	}
	// Execution records authorization evidence only (LEG-04 6.1); the target action stays with its owning domain.
	if _, err := tx.Exec(ctx, `
		UPDATE board_resolutions
		   SET status='EXECUTED', executed_by=$1, executed_at=$2, execution_vault_id=$3, execution_reference=$4, updated_at=$2
		 WHERE resolution_id=$5 AND tenant_id=$6`,
		actorID, now, vault, ref, id, tenantID); err != nil {
		return nil, mapPgError(err)
	}
	r.Status = domain.ResolutionStatusExecuted
	r.Lifecycle.ExecutedBy, r.Lifecycle.ExecutedAt, r.Lifecycle.ExecutionVaultID, r.Lifecycle.ExecutionReference = &actorID, &now, &vault, ref
	r.Lifecycle.EffectiveState = domain.DeriveEffectiveState(r.Status, r.EffectiveFrom, r.EffectiveTo, now)
	r.UpdatedAt = now
	if err := refreshRowVersion(ctx, tx, id, tenantID, r); err != nil {
		return nil, err
	}
	if err := s.commit(ctx, tx, r); err != nil {
		return nil, err
	}
	return r, nil
}

func (s *PgStore) ArchiveResolution(ctx context.Context, id, actorID string, req domain.ArchiveRequest) (*domain.BoardResolution, error) {
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		return nil, domain.ErrReasonRequired
	}
	tx, tenantID, r, err := s.beginResolution(ctx, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	switch r.Status {
	case domain.ResolutionStatusFailed, domain.ResolutionStatusExecuted, domain.ResolutionStatusSuperseded:
	default:
		return nil, domain.ErrNotArchivable
	}
	now := time.Now().UTC()
	if _, err := tx.Exec(ctx, `
		UPDATE board_resolutions
		   SET status='ARCHIVED', archived_by=$1, archived_at=$2, archive_reason=$3, updated_at=$2
		 WHERE resolution_id=$4 AND tenant_id=$5`,
		actorID, now, reason, id, tenantID); err != nil {
		return nil, mapPgError(err)
	}
	r.Status = domain.ResolutionStatusArchived
	r.Lifecycle.ArchivedBy, r.Lifecycle.ArchivedAt, r.Lifecycle.ArchiveReason = &actorID, &now, &reason
	r.Lifecycle.EffectiveState = domain.EffectiveNotYetExec
	r.UpdatedAt = now
	if err := refreshRowVersion(ctx, tx, id, tenantID, r); err != nil {
		return nil, err
	}
	if err := s.commit(ctx, tx, r); err != nil {
		return nil, err
	}
	return r, nil
}

// GetResolutionEvidence assembles the LEG-04 evidence package from the stored records. Nothing in it is invented: what
// this service could not verify is labelled so in Verification.
func (s *PgStore) GetResolutionEvidence(ctx context.Context, id string) (*domain.ResolutionEvidence, error) {
	res, err := s.GetResolution(ctx, id)
	if err != nil {
		return nil, err
	}
	roster, err := s.GetVoterRoster(ctx, id)
	if err != nil {
		return nil, err
	}
	votes, err := s.GetVoteLedger(ctx, id)
	if err != nil {
		return nil, err
	}
	quorum, err := s.GetQuorumEvidence(ctx, id)
	if err != nil {
		return nil, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}

	versions := []domain.TextVersion{}
	vrows, err := tx.Query(ctx, `
		SELECT version, content, content_digest, changed_by, changed_at, COALESCE(reason,''), votes_invalidated
		  FROM board_resolution_text_versions WHERE resolution_id=$1 AND tenant_id=$2 ORDER BY version`, id, tenantID)
	if err != nil {
		return nil, mapPgError(err)
	}
	for vrows.Next() {
		var v domain.TextVersion
		if err := vrows.Scan(&v.Version, &v.Content, &v.ContentDigest, &v.ChangedBy, &v.ChangedAt, &v.Reason, &v.VotesInvalidated); err != nil {
			vrows.Close()
			return nil, err
		}
		versions = append(versions, v)
	}
	vrows.Close()

	invalidations := []domain.VoteInvalidation{}
	irows, err := tx.Query(ctx, `
		SELECT voter_principal_id, vote, cast_at, cast_by, text_version, invalidated_at, invalidated_by, COALESCE(reason,'')
		  FROM board_resolution_vote_invalidations WHERE resolution_id=$1 AND tenant_id=$2 ORDER BY invalidated_at, voter_principal_id`, id, tenantID)
	if err != nil {
		return nil, mapPgError(err)
	}
	for irows.Next() {
		var v domain.VoteInvalidation
		var vote string
		if err := irows.Scan(&v.VoterPrincipalID, &vote, &v.CastAt, &v.CastBy, &v.TextVersion, &v.InvalidatedAt, &v.InvalidatedBy, &v.Reason); err != nil {
			irows.Close()
			return nil, err
		}
		v.Vote = domain.Vote(vote)
		invalidations = append(invalidations, v)
	}
	irows.Close()

	conflicts := []domain.ConflictDeclaration{}
	crows, err := tx.Query(ctx, `
		SELECT conflict_id, resolution_id, voter_principal_id, nature, declared_at, declared_by
		  FROM board_resolution_conflicts WHERE resolution_id=$1 AND tenant_id=$2 ORDER BY declared_at, conflict_id`, id, tenantID)
	if err != nil {
		return nil, mapPgError(err)
	}
	for crows.Next() {
		var c domain.ConflictDeclaration
		if err := crows.Scan(&c.ConflictID, &c.ResolutionID, &c.VoterPrincipalID, &c.Nature, &c.DeclaredAt, &c.DeclaredBy); err != nil {
			crows.Close()
			return nil, err
		}
		conflicts = append(conflicts, c)
	}
	crows.Close()
	_ = tx.Commit(ctx)

	if roster == nil {
		roster = []domain.VoterRosterEntry{}
	}
	if votes == nil {
		votes = []domain.CastVoteRecord{}
	}
	textState := "MATCHES"
	if res.Lifecycle.ContentDigest != "" && domain.ContentDigest(res.Content) != res.Lifecycle.ContentDigest {
		textState = "MISMATCH"
	}
	ev := &domain.ResolutionEvidence{
		Resolution: res, TextVersions: versions, VoterPopulation: roster, Votes: votes,
		VoteInvalidations: invalidations, Conflicts: conflicts, Quorum: quorum,
		AuthorizationEvidenceOnly: true,
		Verification: domain.EvidenceVerification{
			VoterPopulation:   voterPopulationMarker(res.Lifecycle.RosterVerification),
			ConflictRules:     domain.MarkerNotEvaluated,
			MinutesDocument:   domain.MarkerNotChecked,
			ExecutionDocument: domain.MarkerNotChecked,
			TextDigest:        textState,
		},
	}
	pv, err := s.GetPolicyVotingEvidence(ctx, id)
	if err != nil {
		return nil, err
	}
	ev.PolicyVoting = pv
	return ev, nil
}

// refreshRowVersion reads the version the update trigger just assigned, so a successful response carries the
// aggregate's new row_version rather than the one it was read at.
func refreshRowVersion(ctx context.Context, tx pgx.Tx, id, tenantID string, r *domain.BoardResolution) error {
	return tx.QueryRow(ctx,
		`SELECT row_version FROM board_resolutions WHERE resolution_id=$1 AND tenant_id=$2`, id, tenantID).Scan(&r.RowVersion)
}
