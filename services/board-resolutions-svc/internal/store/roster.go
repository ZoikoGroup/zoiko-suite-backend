package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/board-resolutions-svc/internal/domain"
)

// RosterStore is the persistence for register-sourced voter roster snapshots (migration 000008). PgStore implements it.
type RosterStore interface {
	// RecordRosterSnapshot appends one snapshot (REGISTER or NOT_CHECKED) of the resolution's voter population. It is
	// refused (ErrRosterSyncNotAllowed) once voting has opened. The store assigns snapshot_id, fetched_at and the
	// legal entity; the caller supplies status, as_of, provenance and entries.
	RecordRosterSnapshot(ctx context.Context, resolutionID string, snap *domain.RosterSnapshot) error
	ListRosterSnapshots(ctx context.Context, resolutionID string) ([]domain.RosterSnapshot, error)
	// OpenVotingFromSnapshot is OpenVoting with the roster frozen from a REGISTER snapshot (REGISTER_SOURCED).
	OpenVotingFromSnapshot(ctx context.Context, id, snapshotID string, quorumThreshold int) (*domain.BoardResolution, error)
}

const rosterSnapshotColumns = `snapshot_id::text, resolution_id, legal_entity_id, status, source, include_sources,
	       TO_CHAR(as_of,'YYYY-MM-DD'), fetched_at, fetched_by, COALESCE(source_version,''), COALESCE(source_hash,''),
	       COALESCE(roster_hash,''), identity_mapping, COALESCE(failure_reason,''), entries`

func scanRosterSnapshot(row pgx.Row) (*domain.RosterSnapshot, error) {
	var s domain.RosterSnapshot
	var entries []byte
	if err := row.Scan(&s.SnapshotID, &s.ResolutionID, &s.LegalEntityID, &s.Status, &s.Source, &s.Include,
		&s.AsOf, &s.FetchedAt, &s.FetchedBy, &s.SourceVersion, &s.SourceHash, &s.RosterHash, &s.IdentityMapping,
		&s.FailureReason, &entries); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(entries, &s.Entries); err != nil {
		return nil, err
	}
	if s.Entries == nil {
		s.Entries = []domain.RosterEntry{}
	}
	return &s, nil
}

// getRosterSnapshotTx reads one snapshot of the resolution inside an open tenant-scoped transaction. A malformed id
// or one belonging to another resolution/tenant is the same ErrRosterSnapshotNotFound.
func getRosterSnapshotTx(ctx context.Context, tx pgx.Tx, resolutionID, tenantID, snapshotID string) (*domain.RosterSnapshot, error) {
	if _, err := uuid.Parse(snapshotID); err != nil {
		return nil, domain.ErrRosterSnapshotNotFound
	}
	snap, err := scanRosterSnapshot(tx.QueryRow(ctx, `
		SELECT `+rosterSnapshotColumns+` FROM board_resolution_roster_snapshots
		WHERE snapshot_id=$1::uuid AND resolution_id=$2 AND tenant_id=$3`, snapshotID, resolutionID, tenantID))
	if err == pgx.ErrNoRows {
		return nil, domain.ErrRosterSnapshotNotFound
	}
	if err != nil {
		return nil, mapPgError(err)
	}
	return snap, nil
}

func (s *PgStore) RecordRosterSnapshot(ctx context.Context, resolutionID string, snap *domain.RosterSnapshot) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return err
	}
	r, err := scanResolution(ctx, tx, resolutionID, tenantID, false)
	if err != nil {
		return err
	}
	if r.Status != domain.ResolutionStatusDraft && r.Status != domain.ResolutionStatusProposed {
		return domain.ErrRosterSyncNotAllowed
	}
	if snap.Entries == nil {
		snap.Entries = []domain.RosterEntry{}
	}
	entries, err := json.Marshal(snap.Entries)
	if err != nil {
		return err
	}
	snap.SnapshotID = uuid.NewString()
	snap.ResolutionID = resolutionID
	snap.TenantID = tenantID
	snap.LegalEntityID = r.LegalEntityID
	snap.Source = domain.RosterSourceRegister
	snap.IdentityMapping = domain.IdentityMappingUnverified
	snap.FetchedAt = time.Now().UTC()
	if _, err := tx.Exec(ctx, `
		INSERT INTO board_resolution_roster_snapshots
		  (snapshot_id, tenant_id, resolution_id, legal_entity_id, status, source, include_sources, as_of, fetched_at,
		   fetched_by, source_version, source_hash, roster_hash, identity_mapping, failure_reason, entries)
		VALUES ($1::uuid,$2,$3,$4,$5,$6,$7,$8::date,$9,$10,$11,$12,$13,$14,$15,$16::jsonb)`,
		snap.SnapshotID, tenantID, resolutionID, snap.LegalEntityID, snap.Status, snap.Source, snap.Include, snap.AsOf,
		snap.FetchedAt, snap.FetchedBy, nullableText(snap.SourceVersion), nullableText(snap.SourceHash),
		nullableText(snap.RosterHash), snap.IdentityMapping, nullableText(snap.FailureReason), string(entries),
	); err != nil {
		return mapPgError(err)
	}
	return s.commit(ctx, tx, snap)
}

func (s *PgStore) ListRosterSnapshots(ctx context.Context, resolutionID string) ([]domain.RosterSnapshot, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}
	if _, err := scanResolution(ctx, tx, resolutionID, tenantID, false); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT `+rosterSnapshotColumns+` FROM board_resolution_roster_snapshots
		WHERE resolution_id=$1 AND tenant_id=$2 ORDER BY fetched_at, snapshot_id`, resolutionID, tenantID)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()
	out := []domain.RosterSnapshot{}
	for rows.Next() {
		snap, err := scanRosterSnapshot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *snap)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func nullableText(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// voterPopulationMarker is what the evidence package says about the frozen roster: REGISTER_SOURCED only when it was
// frozen from a register snapshot, UNVERIFIED for everything else (including a caller-asserted roster).
func voterPopulationMarker(rosterVerification string) string {
	if rosterVerification == domain.MarkerRegisterSourced {
		return domain.MarkerRegisterSourced
	}
	return domain.MarkerUnverified
}
