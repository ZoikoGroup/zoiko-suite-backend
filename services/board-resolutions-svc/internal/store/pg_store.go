package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/board-resolutions-svc/internal/domain"
	"zoiko.io/board-resolutions-svc/internal/middleware"
)

type Store interface {
	CreateMeeting(ctx context.Context, m *domain.BoardMeeting) error
	GetMeeting(ctx context.Context, id string) (*domain.BoardMeeting, error)
	ListMeetings(ctx context.Context, f domain.MeetingFilter) ([]domain.BoardMeeting, error)
	MeetingTransitionStore
	LifecycleStore
	RosterStore
	VotingStore

	CreateResolution(ctx context.Context, r *domain.BoardResolution) error
	GetResolution(ctx context.Context, id string) (*domain.BoardResolution, error)
	ListResolutions(ctx context.Context, f domain.ResolutionFilter) ([]domain.BoardResolution, error)

	// OpenVoting freezes the voter roster and quorum threshold and moves the
	// resolution PROPOSED -> OPEN. LEG-04 §6.1: quorum/eligibility are
	// evaluated against this frozen population, not whoever happens to vote.
	OpenVoting(ctx context.Context, id string, voterPrincipalIDs []string, quorumThreshold int, asOf string) (*domain.BoardResolution, error)
	// CastVote records one roster member's vote. Refuses a non-roster voter
	// and a second vote from the same voter.
	CastVote(ctx context.Context, id, voterPrincipalID string, vote domain.Vote, castBy string, viaConsent bool) (*domain.CastVoteRecord, error)
	// CloseVoting tallies the vote ledger against the frozen roster/threshold
	// and resolves PASSED or FAILED. closedBy is the authenticated principal,
	// checked against CreatedBy for segregation of duties the same way
	// PassResolution used to.
	CloseVoting(ctx context.Context, id, closedBy string, req *domain.CloseVotingRequest) (*domain.BoardResolution, error)
	// SupersedeResolution marks a PASSED resolution SUPERSEDED, recording
	// what superseded it. A later resolution replacing an earlier one does
	// not retroactively edit the earlier one's content or vote ledger.
	SupersedeResolution(ctx context.Context, id string, req *domain.SupersedeResolutionRequest) (*domain.BoardResolution, error)

	GetVoterRoster(ctx context.Context, id string) ([]domain.VoterRosterEntry, error)
	GetVoteLedger(ctx context.Context, id string) ([]domain.CastVoteRecord, error)
	GetQuorumEvidence(ctx context.Context, id string) (*domain.QuorumEvidence, error)
}

// effectiveDateColumns is the SELECT fragment for the two effective-date
// columns, which MUST be read as text.
//
// effective_from/effective_to are DATE columns, but domain.BoardMeeting and
// domain.BoardResolution declare them as string / *string because the API
// contract is a plain "YYYY-MM-DD", not an RFC3339 timestamp. pgx happily
// ENCODEs a Go string into a DATE parameter on write (INSERT/RETURNING
// worked), but cannot DECODE a DATE into a *string on a plain SELECT — every
// read here failed with a scan error, surfaced generically as "failed to
// get resolution"/"failed to get meeting" with no logged detail (same
// asymmetric read/write bug already fixed in contract-lifecycle-svc's
// store).
//
// TO_CHAR rather than ::TEXT so the format does not depend on the session's
// DateStyle. NULL effective_to passes through as NULL.
const effectiveDateColumns = `TO_CHAR(effective_from, 'YYYY-MM-DD'), TO_CHAR(effective_to, 'YYYY-MM-DD')`

const meetingColumns = `meeting_id, tenant_id, legal_entity_id, title, scheduled_at, COALESCE(location,''), status,
	       COALESCE(minutes_summary,''), ` + effectiveDateColumns + `, created_by, created_at, updated_at, row_version`

const resolutionColumns = `resolution_id, meeting_id, tenant_id, legal_entity_id, resolution_number, title, content, category,
	       status, votes_for, votes_against, abstentions, passed_at, passed_by, document_vault_id,
	       quorum_threshold, voting_opened_at, voting_closed_at, superseded_by,
	       mode, COALESCE(content_digest,''), text_version, proposed_at, TO_CHAR(roster_as_of,'YYYY-MM-DD'), roster_verification,
	       quorum_met_at, minutes_vault_id, minutes_digest, minutes_approved_by, minutes_approved_at,
	       executed_by, executed_at, execution_vault_id, execution_reference, archived_by, archived_at, archive_reason,
	       ` + effectiveDateColumns + `, created_by, created_at, updated_at, row_version, roster_snapshot_id::text,
	       voting_policy_id::text, entitlement_snapshot_id::text, voting_round, voting_opened_by, opened_content_digest,
	       opened_policy_hash, opened_entitlement_hash`

// mapPgError translates the Postgres failures that are really caller mistakes
// into domain errors, so they stop arriving at the handler as a generic
// "failed to …" 500.
//
// 22007/22008 are what a malformed effective_from ("next tuesday") does to a
// DATE column: it dies inside the driver before any row is written, and used
// to answer 500 — an outage status for a bad date in a form.
func mapPgError(err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}
	switch pgErr.Code {
	case "22007", "22008", "22P02":
		return domain.ErrInvalidField
	}
	return err
}

type PgStore struct {
	pool *pgxpool.Pool
}

func NewPgStore(pool *pgxpool.Pool) *PgStore {
	return &PgStore{pool: pool}
}

// setRLS installs the caller's tenant for the transaction and returns it, so
// callers add the explicit predicate below from the same value rather than
// reading the context twice.
//
// This was `fmt.Sprintf("SET LOCAL app.tenant_id = '%s'", tenantID)` — the
// tenant id arrives on a request header, so it was raw caller input
// interpolated into SQL. `X-Tenant-Id: x'; ALTER TABLE board_resolutions
// DISABLE ROW LEVEL SECURITY; --` ran as written, on the statement whose whole
// job is enforcing tenant isolation. set_config() takes it as a parameter, so
// there is no longer a string being assembled at all.
func (s *PgStore) setRLS(ctx context.Context, tx pgx.Tx) (string, error) {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
		return "", err
	}
	return tenantID, nil
}

// tenantOf is the explicit predicate every query carries in addition to RLS,
// and it refuses an empty tenant rather than defaulting one.
//
// Relying on the policy alone was a single point of failure with no defence in
// depth: these services connect as the database OWNER, and Postgres exempts
// the owner from row-level security unless the table is declared FORCE ROW
// LEVEL SECURITY — which this schema did not. So `WHERE resolution_id = $1`
// with no tenant predicate read across every tenant in the database, and the
// policy that was supposed to stop it never applied to this connection at all.
// Migration 000002 adds FORCE; these predicates mean the isolation does not
// depend on it having been applied.
//
// An empty tenant is refused for a related reason: under RLS alone the
// predicate would simply match nothing, so every query would return zero rows
// and read as "this tenant has no board resolutions" rather than as the
// missing scope it is.
func tenantOf(ctx context.Context) (string, error) {
	tenantID := middleware.GetTenantID(ctx)
	if tenantID == "" {
		return "", domain.ErrTenantMissing
	}
	return tenantID, nil
}

// pageClause appends the LIMIT/OFFSET for a register read.
//
// Both lists were unbounded: every meeting and every resolution a tenant had
// ever recorded, in one response, growing forever. The ORDER BY carries the
// primary key as a tiebreaker because the sort columns are not unique — two
// resolutions created in the same transaction share created_at, and Postgres
// is free to order them differently between queries, so a paged read could
// show one row twice and skip another.
func pageClause(args []any, limit, offset int) ([]any, string) {
	args = append(args, limit)
	clause := fmt.Sprintf(" LIMIT $%d", len(args))
	args = append(args, offset)
	clause += fmt.Sprintf(" OFFSET $%d", len(args))
	return args, clause
}

func (s *PgStore) CreateMeeting(ctx context.Context, m *domain.BoardMeeting) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return err
	}

	if m.MeetingID == "" {
		m.MeetingID = "mtg-" + uuid.New().String()
	}
	m.TenantID = tenantID
	now := time.Now().UTC()
	m.CreatedAt = now
	m.UpdatedAt = now
	m.RowVersion = 1
	if m.Status == "" {
		m.Status = domain.MeetingStatusScheduled
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO board_meetings
			(meeting_id, tenant_id, legal_entity_id, title, scheduled_at, location, status,
			 minutes_summary, effective_from, effective_to, created_by, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
		m.MeetingID, m.TenantID, m.LegalEntityID, m.Title, m.ScheduledAt, m.Location, string(m.Status),
		m.MinutesSummary, m.EffectiveFrom, m.EffectiveTo, m.CreatedBy, m.CreatedAt, m.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("insert meeting: %w", mapPgError(err))
	}

	return s.commit(ctx, tx, m)
}

func (s *PgStore) GetMeeting(ctx context.Context, id string) (*domain.BoardMeeting, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}

	var m domain.BoardMeeting
	var status string
	err = tx.QueryRow(ctx, `
		SELECT `+meetingColumns+`
		FROM board_meetings WHERE meeting_id = $1 AND tenant_id = $2`, id, tenantID,
	).Scan(
		&m.MeetingID, &m.TenantID, &m.LegalEntityID, &m.Title, &m.ScheduledAt, &m.Location, &status,
		&m.MinutesSummary, &m.EffectiveFrom, &m.EffectiveTo, &m.CreatedBy, &m.CreatedAt, &m.UpdatedAt, &m.RowVersion,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrMeetingNotFound
		}
		return nil, mapPgError(err)
	}
	m.Status = domain.MeetingStatus(status)
	_ = tx.Commit(ctx)
	return &m, nil
}

func (s *PgStore) ListMeetings(ctx context.Context, f domain.MeetingFilter) ([]domain.BoardMeeting, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}

	args := []any{tenantID, f.LegalEntityID}
	args, page := pageClause(args, f.Limit, f.Offset)
	rows, err := tx.Query(ctx, `
		SELECT `+meetingColumns+`
		FROM board_meetings
		WHERE tenant_id = $1
		  AND ($2 = '' OR legal_entity_id = $2)
		ORDER BY scheduled_at DESC, meeting_id DESC`+page, args...,
	)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()

	var out []domain.BoardMeeting
	for rows.Next() {
		var m domain.BoardMeeting
		var status string
		if err := rows.Scan(
			&m.MeetingID, &m.TenantID, &m.LegalEntityID, &m.Title, &m.ScheduledAt, &m.Location, &status,
			&m.MinutesSummary, &m.EffectiveFrom, &m.EffectiveTo, &m.CreatedBy, &m.CreatedAt, &m.UpdatedAt, &m.RowVersion,
		); err != nil {
			return nil, err
		}
		m.Status = domain.MeetingStatus(status)
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	_ = tx.Commit(ctx)
	return out, nil
}

func (s *PgStore) CreateResolution(ctx context.Context, r *domain.BoardResolution) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return err
	}

	if r.ResolutionID == "" {
		r.ResolutionID = "res-" + uuid.New().String()
	}
	r.TenantID = tenantID
	now := time.Now().UTC()
	r.CreatedAt = now
	r.UpdatedAt = now
	r.RowVersion = 1
	if r.Status == "" {
		r.Status = domain.ResolutionStatusProposed
	}
	if r.Lifecycle.Mode == "" {
		r.Lifecycle.Mode = domain.ModeMeeting
	}
	r.Lifecycle.ContentDigest = domain.ContentDigest(r.Content)
	r.Lifecycle.TextVersion = 1
	if r.Status == domain.ResolutionStatusProposed {
		r.Lifecycle.ProposedAt = &now
	}

	// A resolution may cite a meeting, but only one of this tenant's meetings.
	// meeting_id was written verbatim with no check at all, so a resolution
	// could be filed against a meeting id that belonged to another tenant or
	// to nothing — and then listing that meeting's resolutions silently
	// omitted it, because the join it implies was never real.
	if r.MeetingID != "" {
		var meetingStatus string
		if err := tx.QueryRow(ctx,
			`SELECT status FROM board_meetings WHERE meeting_id = $1 AND tenant_id = $2`,
			r.MeetingID, tenantID,
		).Scan(&meetingStatus); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrMeetingNotFound
			}
			return mapPgError(err)
		}
		// A cancelled or completed meeting takes no new resolutions.
		if domain.MeetingStatus(meetingStatus).IsClosed() {
			return domain.ErrMeetingClosed
		}
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO board_resolutions
			(resolution_id, meeting_id, tenant_id, legal_entity_id, resolution_number, title, content, category,
			 status, votes_for, votes_against, abstentions, effective_from, effective_to, created_by, created_at, updated_at,
			 mode, content_digest, text_version, proposed_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,1,$20)`,
		r.ResolutionID, r.MeetingID, r.TenantID, r.LegalEntityID, r.ResolutionNumber, r.Title, r.Content,
		string(r.Category), string(r.Status), r.VotesFor, r.VotesAgainst, r.Abstentions,
		r.EffectiveFrom, r.EffectiveTo, r.CreatedBy, r.CreatedAt, r.UpdatedAt,
		r.Lifecycle.Mode, r.Lifecycle.ContentDigest, r.Lifecycle.ProposedAt,
	)
	if err != nil {
		return fmt.Errorf("insert resolution: %w", mapPgError(err))
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO board_resolution_text_versions (resolution_id, tenant_id, version, content, content_digest, changed_by, changed_at, reason)
		VALUES ($1,$2,1,$3,$4,$5,$6,'initial text')`,
		r.ResolutionID, tenantID, r.Content, r.Lifecycle.ContentDigest, r.CreatedBy, now); err != nil {
		return fmt.Errorf("insert text version: %w", mapPgError(err))
	}
	r.Lifecycle.EffectiveState = domain.DeriveEffectiveState(r.Status, r.EffectiveFrom, r.EffectiveTo, now)

	return s.commit(ctx, tx, r)
}

func (s *PgStore) GetResolution(ctx context.Context, id string) (*domain.BoardResolution, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}

	r, err := scanResolution(ctx, tx, id, tenantID, false)
	if err != nil {
		return nil, err
	}
	_ = tx.Commit(ctx)
	return r, nil
}

// scanResolution reads one resolution inside an open transaction. forUpdate
// takes the row lock that makes a read-then-write transition atomic.
func scanResolution(ctx context.Context, tx pgx.Tx, id, tenantID string, forUpdate bool) (*domain.BoardResolution, error) {
	query := `
		SELECT ` + resolutionColumns + `
		FROM board_resolutions WHERE resolution_id = $1 AND tenant_id = $2`
	if forUpdate {
		query += ` FOR UPDATE`
	}

	var r domain.BoardResolution
	err := scanResolutionRow(tx.QueryRow(ctx, query, id, tenantID), &r)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrResolutionNotFound
		}
		return nil, mapPgError(err)
	}
	if forUpdate {
		// Optional optimistic concurrency: checked under the row lock, before any change is made.
		if err := domain.CheckExpectedVersion(ctx, r.RowVersion); err != nil {
			return nil, err
		}
	}
	return &r, nil
}

// scanResolutionRow scans one resolutionColumns row (a QueryRow or a Rows cursor) and derives the read-only fields.
func scanResolutionRow(row pgx.Row, r *domain.BoardResolution) error {
	var category, status string
	var rosterAsOf *string
	var rosterVerification *string
	lc := &r.Lifecycle
	err := row.Scan(
		&r.ResolutionID, &r.MeetingID, &r.TenantID, &r.LegalEntityID, &r.ResolutionNumber, &r.Title, &r.Content, &category,
		&status, &r.VotesFor, &r.VotesAgainst, &r.Abstentions, &r.PassedAt, &r.PassedBy, &r.DocumentVaultID,
		&r.QuorumThreshold, &r.VotingOpenedAt, &r.VotingClosedAt, &r.SupersededBy,
		&lc.Mode, &lc.ContentDigest, &lc.TextVersion, &lc.ProposedAt, &rosterAsOf, &rosterVerification,
		&lc.QuorumMetAt, &lc.MinutesVaultID, &lc.MinutesDigest, &lc.MinutesApprovedBy, &lc.MinutesApprovedAt,
		&lc.ExecutedBy, &lc.ExecutedAt, &lc.ExecutionVaultID, &lc.ExecutionReference, &lc.ArchivedBy, &lc.ArchivedAt, &lc.ArchiveReason,
		&r.EffectiveFrom, &r.EffectiveTo, &r.CreatedBy, &r.CreatedAt, &r.UpdatedAt, &r.RowVersion,
		&lc.RosterSnapshotID,
		&lc.VotingPolicyID, &lc.EntitlementSnapshotID, &lc.VotingRound, &lc.VotingOpenedBy, &lc.OpenedContentDigest,
		&lc.OpenedPolicyHash, &lc.OpenedEntitlementHash,
	)
	if err != nil {
		return err
	}
	r.Category = domain.ResolutionCategory(category)
	r.Status = domain.ResolutionStatus(status)
	lc.RosterAsOf = rosterAsOf
	if rosterVerification != nil {
		lc.RosterVerification = *rosterVerification
	}
	lc.EffectiveState = domain.DeriveEffectiveState(r.Status, r.EffectiveFrom, r.EffectiveTo, time.Now())
	return nil
}

func (s *PgStore) ListResolutions(ctx context.Context, f domain.ResolutionFilter) ([]domain.BoardResolution, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}

	args := []any{tenantID, f.LegalEntityID, f.MeetingID, f.Status}
	args, page := pageClause(args, f.Limit, f.Offset)
	rows, err := tx.Query(ctx, `
		SELECT `+resolutionColumns+`
		FROM board_resolutions
		WHERE tenant_id = $1
		  AND ($2 = '' OR legal_entity_id = $2)
		  AND ($3 = '' OR meeting_id = $3)
		  AND ($4 = '' OR status = $4)
		ORDER BY created_at DESC, resolution_id DESC`+page, args...,
	)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()

	var out []domain.BoardResolution
	for rows.Next() {
		var r domain.BoardResolution
		if err := scanResolutionRow(rows, &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	_ = tx.Commit(ctx)
	return out, nil
}

// OpenVoting freezes the voter roster and quorum threshold and moves the
// resolution PROPOSED -> OPEN.
//
// The roster is written inside the same transaction and row lock as the
// status transition: a resolution read as PROPOSED by two concurrent
// OpenVoting calls must not both succeed in writing a roster, since the
// second write would silently redefine "frozen" for a resolution that was
// already open for voting under the first roster.
func (s *PgStore) OpenVoting(ctx context.Context, id string, voterPrincipalIDs []string, quorumThreshold int, asOf string) (*domain.BoardResolution, error) {
	if len(voterPrincipalIDs) == 0 {
		return nil, domain.ErrEmptyRoster
	}
	if quorumThreshold < 1 || quorumThreshold > len(voterPrincipalIDs) {
		return nil, domain.ErrInvalidQuorumThreshold
	}
	return s.openVoting(ctx, id, voterPrincipalIDs, quorumThreshold, asOf, "")
}

// OpenVotingFromSnapshot is OpenVoting with the roster taken from a REGISTER roster snapshot instead of the caller.
// The snapshot is read inside the same transaction and row lock as the status transition, and must be a successful
// register read of this resolution's own legal entity no older than domain.MaxRosterSnapshotAge. The resolution is
// then labelled REGISTER_SOURCED with the snapshot's as-of date and id.
func (s *PgStore) OpenVotingFromSnapshot(ctx context.Context, id, snapshotID string, quorumThreshold int) (*domain.BoardResolution, error) {
	return s.openVoting(ctx, id, nil, quorumThreshold, "", snapshotID)
}

func (s *PgStore) openVoting(ctx context.Context, id string, voterPrincipalIDs []string, quorumThreshold int, asOf, snapshotID string) (*domain.BoardResolution, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}

	r, err := scanResolution(ctx, tx, id, tenantID, true)
	if err != nil {
		return nil, err
	}
	if r.Status != domain.ResolutionStatusProposed {
		if r.Status.IsFinal() {
			return nil, domain.ErrResolutionAlreadyFinalized
		}
		return nil, domain.ErrResolutionNotOpen
	}

	now := time.Now().UTC()
	verification := domain.MarkerUnverified
	if snapshotID != "" {
		snap, err := getRosterSnapshotTx(ctx, tx, id, tenantID, snapshotID)
		if err != nil {
			return nil, err
		}
		if snap.Status != domain.RosterStatusRegister || snap.LegalEntityID != r.LegalEntityID ||
			now.Sub(snap.FetchedAt) > domain.MaxRosterSnapshotAge {
			return nil, domain.ErrRosterSnapshotUnusable
		}
		voterPrincipalIDs = snap.VoterIDs()
		asOf = snap.AsOf
		verification = domain.MarkerRegisterSourced
	}
	if len(voterPrincipalIDs) == 0 {
		return nil, domain.ErrEmptyRoster
	}
	if quorumThreshold < 1 || quorumThreshold > len(voterPrincipalIDs) {
		return nil, domain.ErrInvalidQuorumThreshold
	}
	if asOf == "" {
		asOf = now.Format("2006-01-02")
	}
	seen := make(map[string]bool, len(voterPrincipalIDs))
	for _, voterID := range voterPrincipalIDs {
		if voterID == "" || seen[voterID] {
			continue
		}
		seen[voterID] = true
		if _, err := tx.Exec(ctx, `
			INSERT INTO board_resolution_voter_roster (resolution_id, tenant_id, voter_principal_id, frozen_at)
			VALUES ($1,$2,$3,$4)`,
			id, tenantID, voterID, now,
		); err != nil {
			return nil, mapPgError(err)
		}
	}

	r.Status = domain.ResolutionStatusOpen
	r.QuorumThreshold = &quorumThreshold
	r.VotingOpenedAt = &now
	r.UpdatedAt = now

	// The roster is asserted by the caller, not read from a director or shareholder register, so it is stored labelled
	// as such; the as-of date is the date the caller says the population is entitled on.
	_, err = tx.Exec(ctx, `
		UPDATE board_resolutions
		SET status=$1, quorum_threshold=$2, voting_opened_at=$3, updated_at=$4,
		    roster_as_of=$7, roster_verification=$8, roster_snapshot_id=$9::uuid
		WHERE resolution_id=$5 AND tenant_id=$6`,
		string(r.Status), quorumThreshold, r.VotingOpenedAt, r.UpdatedAt, id, tenantID, asOf, verification,
		nullableText(snapshotID),
	)
	if err != nil {
		return nil, mapPgError(err)
	}
	r.Lifecycle.RosterAsOf = &asOf
	r.Lifecycle.RosterVerification = verification
	if snapshotID != "" {
		r.Lifecycle.RosterSnapshotID = &snapshotID
	}

	if err := refreshRowVersion(ctx, tx, id, tenantID, r); err != nil {
		return nil, err
	}
	if err := s.commit(ctx, tx, r); err != nil {
		return nil, err
	}
	return r, nil
}

// CastVote records one roster member's vote. One row per (resolution, voter)
// — the primary key refuses a second vote from the same voter rather than
// overwriting it.
func (s *PgStore) CastVote(ctx context.Context, id, voterPrincipalID string, vote domain.Vote, castBy string, viaConsent bool) (*domain.CastVoteRecord, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}

	r, err := scanResolution(ctx, tx, id, tenantID, true)
	if err != nil {
		return nil, err
	}
	if r.Status != domain.ResolutionStatusOpen {
		return nil, domain.ErrResolutionNotOpen
	}
	// A meeting resolution is decided by votes, a written-consent one by consents.
	if viaConsent != (r.Lifecycle.Mode == domain.ModeWrittenConsent) {
		return nil, domain.ErrWrongMode
	}

	var onRoster bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM board_resolution_voter_roster WHERE resolution_id=$1 AND tenant_id=$2 AND voter_principal_id=$3)`,
		id, tenantID, voterPrincipalID,
	).Scan(&onRoster); err != nil {
		return nil, mapPgError(err)
	}
	if !onRoster {
		return nil, domain.ErrNotEligibleVoter
	}

	var alreadyVoted bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM board_resolution_votes WHERE resolution_id=$1 AND tenant_id=$2 AND voter_principal_id=$3)`,
		id, tenantID, voterPrincipalID,
	).Scan(&alreadyVoted); err != nil {
		return nil, mapPgError(err)
	}
	if alreadyVoted {
		return nil, domain.ErrAlreadyVoted
	}

	now := time.Now().UTC()
	if _, err := tx.Exec(ctx, `
		INSERT INTO board_resolution_votes (resolution_id, tenant_id, voter_principal_id, vote, cast_at, cast_by)
		VALUES ($1,$2,$3,$4,$5,$6)`,
		id, tenantID, voterPrincipalID, string(vote), now, castBy,
	); err != nil {
		return nil, mapPgError(err)
	}

	// QuorumSatisfied: note the first vote that reaches the frozen threshold, once.
	var votesCast int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM board_resolution_votes WHERE resolution_id=$1 AND tenant_id=$2`, id, tenantID,
	).Scan(&votesCast); err != nil {
		return nil, mapPgError(err)
	}
	reached := false
	if r.QuorumThreshold != nil && votesCast >= *r.QuorumThreshold && r.Lifecycle.QuorumMetAt == nil {
		if _, err := tx.Exec(ctx,
			`UPDATE board_resolutions SET quorum_met_at=$1 WHERE resolution_id=$2 AND tenant_id=$3`, now, id, tenantID); err != nil {
			return nil, mapPgError(err)
		}
		reached = true
	}
	var conflicted bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM board_resolution_conflicts WHERE resolution_id=$1 AND tenant_id=$2 AND voter_principal_id=$3)`,
		id, tenantID, voterPrincipalID).Scan(&conflicted); err != nil {
		return nil, mapPgError(err)
	}

	rec := &domain.CastVoteRecord{
		ResolutionID: id, VoterPrincipalID: voterPrincipalID, Vote: vote, CastAt: now, CastBy: castBy,
		ConflictDeclared: conflicted, QuorumReachedByThisVote: reached,
	}
	if err := s.commit(ctx, tx, rec); err != nil {
		return nil, err
	}
	return rec, nil
}

// CloseVoting tallies the vote ledger against the frozen roster/threshold and
// resolves PASSED or FAILED.
//
// closedBy carries the same segregation-of-duties check PassResolution used
// to make directly: the resolution's own drafter may not be the principal who
// closes voting on it, because closing is what finalizes the result into
// force, same as the old PassResolution was.
func (s *PgStore) CloseVoting(ctx context.Context, id, closedBy string, req *domain.CloseVotingRequest) (*domain.BoardResolution, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}

	r, err := scanResolution(ctx, tx, id, tenantID, true)
	if err != nil {
		return nil, err
	}
	if r.Status != domain.ResolutionStatusOpen {
		return nil, domain.ErrResolutionNotOpen
	}
	if r.CreatedBy == closedBy {
		return nil, domain.ErrSelfApprovalNotAllowed
	}
	// The votes were cast on the text frozen at proposal; refuse to resolve if the stored text has drifted from it.
	if r.Lifecycle.ContentDigest != "" && domain.ContentDigest(r.Content) != r.Lifecycle.ContentDigest {
		return nil, domain.ErrTextChanged
	}

	var votesFor, votesAgainst, abstentions, votesCast int
	rows, err := tx.Query(ctx,
		`SELECT vote FROM board_resolution_votes WHERE resolution_id=$1 AND tenant_id=$2`, id, tenantID)
	if err != nil {
		return nil, mapPgError(err)
	}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return nil, err
		}
		votesCast++
		switch domain.Vote(v) {
		case domain.VoteFor:
			votesFor++
		case domain.VoteAgainst:
			votesAgainst++
		case domain.VoteAbstain:
			abstentions++
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	quorumThreshold := 0
	if r.QuorumThreshold != nil {
		quorumThreshold = *r.QuorumThreshold
	}
	quorumMet := votesCast >= quorumThreshold

	now := time.Now().UTC()
	r.VotesFor, r.VotesAgainst, r.Abstentions = votesFor, votesAgainst, abstentions
	r.VotingClosedAt = &now
	r.UpdatedAt = now

	if quorumMet && votesFor > votesAgainst {
		r.Status = domain.ResolutionStatusPassed
		r.PassedBy = &closedBy
		r.PassedAt = &now
		r.DocumentVaultID = req.DocumentVaultID
	} else {
		r.Status = domain.ResolutionStatusFailed
	}

	_, err = tx.Exec(ctx, `
		UPDATE board_resolutions
		SET status=$1, votes_for=$2, votes_against=$3, abstentions=$4, voting_closed_at=$5,
		    passed_by=$6, passed_at=$7, document_vault_id=$8, updated_at=$9
		WHERE resolution_id=$10 AND tenant_id=$11`,
		string(r.Status), r.VotesFor, r.VotesAgainst, r.Abstentions, r.VotingClosedAt,
		r.PassedBy, r.PassedAt, r.DocumentVaultID, r.UpdatedAt, id, tenantID,
	)
	if err != nil {
		return nil, mapPgError(err)
	}

	if err := refreshRowVersion(ctx, tx, id, tenantID, r); err != nil {
		return nil, err
	}
	if err := s.commit(ctx, tx, r); err != nil {
		return nil, err
	}
	return r, nil
}

// SupersedeResolution marks a PASSED resolution SUPERSEDED. It does not touch
// the resolution's content or vote ledger — superseding records that a later
// resolution replaced this one's force, not that this one never happened.
func (s *PgStore) SupersedeResolution(ctx context.Context, id string, req *domain.SupersedeResolutionRequest) (*domain.BoardResolution, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}

	r, err := scanResolution(ctx, tx, id, tenantID, true)
	if err != nil {
		return nil, err
	}
	if r.Status != domain.ResolutionStatusPassed && r.Status != domain.ResolutionStatusExecuted {
		return nil, domain.ErrResolutionNotPassed
	}
	// The replacing resolution must be a different, decided resolution of this tenant and entity.
	if req.SupersededBy == id {
		return nil, domain.ErrInvalidSupersession
	}
	var replStatus, replEntity string
	if err := tx.QueryRow(ctx,
		`SELECT status, legal_entity_id FROM board_resolutions WHERE resolution_id=$1 AND tenant_id=$2`,
		req.SupersededBy, tenantID).Scan(&replStatus, &replEntity); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrInvalidSupersession
		}
		return nil, mapPgError(err)
	}
	if replEntity != r.LegalEntityID ||
		(domain.ResolutionStatus(replStatus) != domain.ResolutionStatusPassed && domain.ResolutionStatus(replStatus) != domain.ResolutionStatusExecuted) {
		return nil, domain.ErrInvalidSupersession
	}

	now := time.Now().UTC()
	r.Status = domain.ResolutionStatusSuperseded
	r.SupersededBy = &req.SupersededBy
	r.UpdatedAt = now

	_, err = tx.Exec(ctx, `
		UPDATE board_resolutions
		SET status=$1, superseded_by=$2, updated_at=$3
		WHERE resolution_id=$4 AND tenant_id=$5`,
		string(r.Status), r.SupersededBy, r.UpdatedAt, id, tenantID,
	)
	if err != nil {
		return nil, mapPgError(err)
	}

	if err := refreshRowVersion(ctx, tx, id, tenantID, r); err != nil {
		return nil, err
	}
	if err := s.commit(ctx, tx, r); err != nil {
		return nil, err
	}
	return r, nil
}

func (s *PgStore) GetVoterRoster(ctx context.Context, id string) ([]domain.VoterRosterEntry, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}

	rows, err := tx.Query(ctx,
		`SELECT resolution_id, voter_principal_id, frozen_at FROM board_resolution_voter_roster
		 WHERE resolution_id=$1 AND tenant_id=$2 ORDER BY voter_principal_id`, id, tenantID)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()

	var out []domain.VoterRosterEntry
	for rows.Next() {
		var e domain.VoterRosterEntry
		if err := rows.Scan(&e.ResolutionID, &e.VoterPrincipalID, &e.FrozenAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	_ = tx.Commit(ctx)
	return out, nil
}

func (s *PgStore) GetVoteLedger(ctx context.Context, id string) ([]domain.CastVoteRecord, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}

	rows, err := tx.Query(ctx,
		`SELECT v.resolution_id, v.voter_principal_id, v.vote, v.cast_at, v.cast_by,
		        EXISTS (SELECT 1 FROM board_resolution_conflicts c WHERE c.resolution_id=v.resolution_id AND c.tenant_id=v.tenant_id AND c.voter_principal_id=v.voter_principal_id)
		   FROM board_resolution_votes v
		 WHERE v.resolution_id=$1 AND v.tenant_id=$2 ORDER BY v.cast_at, v.voter_principal_id`, id, tenantID)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()

	var out []domain.CastVoteRecord
	for rows.Next() {
		var rec domain.CastVoteRecord
		var v string
		if err := rows.Scan(&rec.ResolutionID, &rec.VoterPrincipalID, &v, &rec.CastAt, &rec.CastBy, &rec.ConflictDeclared); err != nil {
			return nil, err
		}
		rec.Vote = domain.Vote(v)
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	_ = tx.Commit(ctx)
	return out, nil
}

func (s *PgStore) GetQuorumEvidence(ctx context.Context, id string) (*domain.QuorumEvidence, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}

	r, err := scanResolution(ctx, tx, id, tenantID, false)
	if err != nil {
		return nil, err
	}

	if r.Lifecycle.VotingPolicyID != nil {
		// Decided by entitlement under a voting policy: the head-count fields below do not apply, and a NOT_EVALUATED
		// answer is truer than a zero-based "quorum met". The tally endpoint carries the real figures.
		return &domain.QuorumEvidence{
			ResolutionID: id, RosterAsOf: derefStr(r.Lifecycle.RosterAsOf), RosterBasis: "ENTITLEMENT_SNAPSHOT_SEE_TALLY",
		}, nil
	}

	var rosterSize int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM board_resolution_voter_roster WHERE resolution_id=$1 AND tenant_id=$2`,
		id, tenantID,
	).Scan(&rosterSize); err != nil {
		return nil, mapPgError(err)
	}

	// Tallies come from the vote ledger, the same source as votesCast. The
	// counter columns on board_resolutions are only written by CloseVoting,
	// so while voting was OPEN this endpoint reported every tally as 0.
	var votesCast, votesFor, votesAgainst, abstentions int
	if err := tx.QueryRow(ctx,
		`SELECT count(*),
		        count(*) FILTER (WHERE vote = 'FOR'),
		        count(*) FILTER (WHERE vote = 'AGAINST'),
		        count(*) FILTER (WHERE vote = 'ABSTAIN')
		   FROM board_resolution_votes WHERE resolution_id=$1 AND tenant_id=$2`,
		id, tenantID,
	).Scan(&votesCast, &votesFor, &votesAgainst, &abstentions); err != nil {
		return nil, mapPgError(err)
	}

	quorumThreshold := 0
	if r.QuorumThreshold != nil {
		quorumThreshold = *r.QuorumThreshold
	}

	_ = tx.Commit(ctx)
	return &domain.QuorumEvidence{
		ResolutionID:    id,
		RosterSize:      rosterSize,
		QuorumThreshold: quorumThreshold,
		VotesCast:       votesCast,
		VotesFor:        votesFor,
		VotesAgainst:    votesAgainst,
		Abstentions:     abstentions,
		QuorumMet:       votesCast >= quorumThreshold,
		RosterAsOf:      derefStr(r.Lifecycle.RosterAsOf),
		RosterBasis:     rosterBasis(r.Lifecycle.RosterVerification),
	}, nil
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// rosterBasis states where the voter population came from: it is asserted by the caller at OpenVoting, not read from
// a director or shareholder register, so it is UNVERIFIED unless that ever changes.
func rosterBasis(v string) string {
	if v == "" {
		return domain.MarkerNotChecked
	}
	return v
}
