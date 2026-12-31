package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/evidence-manifest-svc/internal/domain"
	svcmiddleware "zoiko.io/evidence-manifest-svc/internal/middleware"
)

// CompleteLegalManifest persists a sealed LEGAL_EVIDENCE manifest: the manifest
// row, every record, the checksum, GENERATED status and the
// evidence.manifest.generated outbox event commit in one transaction, exactly as
// CompleteManifest does for pulled manifests. The seal is computed over the
// records as read back from the database.
//
// With m.IdempotencyKey set the seal is idempotent per (tenant, key): an
// identical request (same m.RequestHash) returns the stored manifest with
// Replayed=true and writes nothing; a different request is
// domain.ErrIdempotencyKeyConflict. Two concurrent first calls resolve on the
// unique index; the loser replays the winner's row.
func (s *PgStore) CompleteLegalManifest(ctx context.Context, m *domain.EvidenceManifest, records []domain.ManifestRecord, correlationID string) (*domain.EvidenceManifest, error) {
	out, err := s.completeLegalManifestOnce(ctx, m, records, correlationID)
	if err != nil && m.IdempotencyKey != "" && isLegalKeyViolation(err) {
		// Lost the race for the key: the winner's row is committed now.
		out, err = s.completeLegalManifestOnce(ctx, m, records, correlationID)
	}
	if err != nil {
		if errors.Is(err, domain.ErrIdempotencyKeyConflict) {
			return nil, err
		}
		return nil, fmt.Errorf("evidence manifest store unavailable: %w", err)
	}
	return out, nil
}

func isLegalKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "uq_evidence_manifests_legal_idempotency"
}

func (s *PgStore) completeLegalManifestOnce(ctx context.Context, m *domain.EvidenceManifest, records []domain.ManifestRecord, correlationID string) (*domain.EvidenceManifest, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	var final domain.EvidenceManifest
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		if m.IdempotencyKey != "" {
			var storedHash string
			err := tx.QueryRow(ctx, `
				SELECT manifest_id, tenant_id, legal_entity_id, scenario_type, requested_by, status,
					checksum_sha256, failure_reason, requested_at, generated_at,
					subject_type, subject_id, purpose, access_expires_at, request_hash
				FROM evidence_manifests
				WHERE tenant_id::text = $1 AND scenario_type = 'LEGAL_EVIDENCE' AND idempotency_key = $2`,
				tenantID, m.IdempotencyKey).Scan(
				&final.ManifestID, &final.TenantID, &final.LegalEntityID, &final.ScenarioType, &final.RequestedBy, &final.Status,
				&final.ChecksumSHA256, &final.FailureReason, &final.RequestedAt, &final.GeneratedAt,
				&final.SubjectType, &final.SubjectID, &final.Purpose, &final.AccessExpiresAt, &storedHash)
			if err == nil {
				if storedHash != m.RequestHash {
					return domain.ErrIdempotencyKeyConflict
				}
				final.Replayed = true
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			final = domain.EvidenceManifest{}
		}
		var manifestID string
		if err := tx.QueryRow(ctx, `
			INSERT INTO evidence_manifests (tenant_id, legal_entity_id, scenario_type, requested_by, status,
				subject_type, subject_id, purpose, access_expires_at, idempotency_key, request_hash)
			VALUES ($1, $2, $3, $4, 'PENDING', $5, $6, $7, $8, $9, $10)
			RETURNING manifest_id
		`, tenantID, m.LegalEntityID, string(domain.ScenarioLegalEvidence), m.RequestedBy,
			m.SubjectType, m.SubjectID, m.Purpose, m.AccessExpiresAt,
			nullIfEmpty(m.IdempotencyKey), nullIfEmpty(m.RequestHash)).Scan(&manifestID); err != nil {
			return err
		}
		for _, r := range records {
			if _, err := tx.Exec(ctx, `
				INSERT INTO manifest_records (manifest_id, source_type, source_record_id, record_snapshot)
				VALUES ($1, $2, $3, $4)
			`, manifestID, string(r.SourceType), r.SourceRecordID, r.RecordSnapshot); err != nil {
				return fmt.Errorf("record %s/%s: %w", r.SourceType, r.SourceRecordID, err)
			}
		}
		stored, err := listRecordsTx(ctx, tx, manifestID, tenantID)
		if err != nil {
			return err
		}
		checksum := domain.ManifestChecksum(stored)
		if err := tx.QueryRow(ctx, `
			UPDATE evidence_manifests SET status = 'GENERATED', checksum_sha256 = $2, generated_at = now()
			WHERE manifest_id = $1 AND tenant_id::text = $3 AND status = 'PENDING'
			RETURNING manifest_id, tenant_id, legal_entity_id, scenario_type, requested_by, status,
				checksum_sha256, failure_reason, requested_at, generated_at,
				subject_type, subject_id, purpose, access_expires_at
		`, manifestID, checksum, tenantID).Scan(
			&final.ManifestID, &final.TenantID, &final.LegalEntityID, &final.ScenarioType, &final.RequestedBy, &final.Status,
			&final.ChecksumSHA256, &final.FailureReason, &final.RequestedAt, &final.GeneratedAt,
			&final.SubjectType, &final.SubjectID, &final.Purpose, &final.AccessExpiresAt); err != nil {
			return err
		}
		corrID := correlationID
		if corrID == "" {
			corrID = manifestID
		}
		return insertManifestGeneratedEvent(ctx, tx, &final, corrID)
	})
	if err != nil {
		return nil, err
	}
	return &final, nil
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ListLegalCandidates returns the GENERATED LEGAL_EVIDENCE manifests of one
// legal entity, subject and purpose, newest first, each with its records. It is
// what the readiness route evaluates. The tenant is enforced by predicate and
// RLS; the legal entity is part of the lookup, so a manifest of another entity
// can never satisfy a check made against this one.
func (s *PgStore) ListLegalCandidates(ctx context.Context, legalEntityID, subjectType, subjectID string, purpose domain.LegalPurpose, limit int) ([]domain.LegalCandidate, error) {
	var out []domain.LegalCandidate
	tenantID := svcmiddleware.TenantFromContext(ctx)
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT manifest_id, tenant_id, legal_entity_id, scenario_type, requested_by, status,
				checksum_sha256, failure_reason, requested_at, generated_at,
				subject_type, subject_id, purpose, access_expires_at
			FROM evidence_manifests
			WHERE tenant_id::text = $1 AND legal_entity_id::text = $2 AND scenario_type = 'LEGAL_EVIDENCE'
				AND status = 'GENERATED' AND subject_type = $3 AND subject_id = $4 AND purpose = $5
			ORDER BY generated_at DESC, manifest_id DESC LIMIT $6`,
			tenantID, legalEntityID, subjectType, subjectID, string(purpose), limit)
		if err != nil {
			return err
		}
		var ms []domain.EvidenceManifest
		for rows.Next() {
			var m domain.EvidenceManifest
			if err := rows.Scan(&m.ManifestID, &m.TenantID, &m.LegalEntityID, &m.ScenarioType, &m.RequestedBy, &m.Status,
				&m.ChecksumSHA256, &m.FailureReason, &m.RequestedAt, &m.GeneratedAt,
				&m.SubjectType, &m.SubjectID, &m.Purpose, &m.AccessExpiresAt); err != nil {
				rows.Close()
				return err
			}
			ms = append(ms, m)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, m := range ms {
			recs, err := listRecordsTx(ctx, tx, m.ManifestID, tenantID)
			if err != nil {
				return err
			}
			out = append(out, domain.LegalCandidate{Manifest: m, Records: recs})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("evidence manifest store unavailable: %w", err)
	}
	return out, nil
}
