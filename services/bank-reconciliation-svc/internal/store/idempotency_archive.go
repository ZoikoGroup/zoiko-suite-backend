package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// CTO directive D7: the archive that must exist before any purge of command_idempotency could be approved. NOTHING here
// deletes a row: the hot table keeps every claim (its DELETE guard is untouched), and archival only COPIES completed
// claims that no legal hold covers, after the directive's minimum replay age. Migration 000042.

// MinIdempotencyArchiveAge is the least a completed claim must have aged before it is archived: "at least 30 days after
// terminal completion" (ZS-API-001 Class A minimum). A configured age below it is refused.
const MinIdempotencyArchiveAge = 30 * 24 * time.Hour

var (
	// ErrArchiveAgeTooShort: olderThan is more recent than the minimum replay retention.
	ErrArchiveAgeTooShort = errors.New("idempotency archive: completed claims are archived only after the 30-day minimum replay retention")
	// ErrLegalHoldNotFound: no such ACTIVE hold for this tenant (unknown, other tenant, or already released).
	ErrLegalHoldNotFound = errors.New("legal hold not found or already released")
	// ErrLegalHoldReasonRequired: a hold states why.
	ErrLegalHoldReasonRequired = errors.New("a legal hold needs a reason")
)

// ArchiveCompletedCommands copies up to limit completed claims of the tenant, completed before olderThan and covered by
// no active legal hold, into the archive, with the SHA-256 of the stored result. Claims already archived, claims without a
// result (in flight or unknown: never archived), and held claims are skipped. Returns how many were copied. Idempotent.
func (s *PgStore) ArchiveCompletedCommands(ctx context.Context, tenantID string, olderThan time.Time, limit int) (int, error) {
	if olderThan.After(time.Now().Add(-MinIdempotencyArchiveAge)) {
		return 0, ErrArchiveAgeTooShort
	}
	if limit <= 0 {
		return 0, fmt.Errorf("idempotency archive: limit must be positive")
	}
	n := 0
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO command_idempotency_archive (tenant_id, principal_id, route_template, idempotency_key, request_hash,
				result_status, result_digest, result_body, authz_checks, created_at, completed_at)
			SELECT c.tenant_id, c.principal_id, c.route_template, c.idempotency_key, c.request_hash, c.result_status,
			       encode(sha256(convert_to(c.result_body, 'UTF8')), 'hex'), c.result_body, c.authz_checks, c.created_at, c.completed_at
			  FROM command_idempotency c
			 WHERE c.tenant_id = $1::uuid AND c.result_status IS NOT NULL AND c.completed_at < $2
			   AND NOT EXISTS (SELECT 1 FROM command_idempotency_archive a
			                    WHERE a.tenant_id = c.tenant_id AND a.principal_id = c.principal_id
			                      AND a.route_template = c.route_template AND a.idempotency_key = c.idempotency_key)
			   AND NOT EXISTS (SELECT 1 FROM command_idempotency_legal_holds h
			                    WHERE h.tenant_id = c.tenant_id AND h.released_at IS NULL
			                      AND (h.route_template IS NULL OR h.route_template = c.route_template))
			 ORDER BY c.completed_at
			 LIMIT $3
			ON CONFLICT DO NOTHING`, tenantID, olderThan, limit)
		if err != nil {
			return err
		}
		n = int(tag.RowsAffected())
		return nil
	})
	return n, mapPgError(err)
}

// VerifyCommandArchive recomputes, for up to limit archived claims whose hot row still exists, the digest of the hot
// result and compares it (and the request hash and status) with the archived tombstone. It returns the keys that DIFFER;
// an empty list means the archive matches. A deletion of hot rows must wait for this to be clean ("verify archive
// integrity and restore before deleting hot records").
func (s *PgStore) VerifyCommandArchive(ctx context.Context, tenantID string, limit int) ([]string, error) {
	var bad []string
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT a.principal_id || '|' || a.route_template || '|' || a.idempotency_key
			  FROM command_idempotency_archive a
			  JOIN command_idempotency c ON c.tenant_id = a.tenant_id AND c.principal_id = a.principal_id
			   AND c.route_template = a.route_template AND c.idempotency_key = a.idempotency_key
			 WHERE a.tenant_id = $1::uuid
			   AND (c.request_hash <> a.request_hash OR c.result_status IS DISTINCT FROM a.result_status
			        OR encode(sha256(convert_to(c.result_body, 'UTF8')), 'hex') <> a.result_digest
			        OR (a.result_body IS NOT NULL AND a.result_body IS DISTINCT FROM c.result_body))
			 LIMIT $2`, tenantID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				return err
			}
			bad = append(bad, k)
		}
		return rows.Err()
	})
	return bad, mapPgError(err)
}

// PlaceLegalHold stops archival of the tenant's claims (all routes, or one route template). Returns the hold id.
func (s *PgStore) PlaceLegalHold(ctx context.Context, tenantID, routeTemplate, reason, principalID string) (string, error) {
	if strings.TrimSpace(reason) == "" {
		return "", ErrLegalHoldReasonRequired
	}
	var id string
	var route *string
	if routeTemplate != "" {
		route = &routeTemplate
	}
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `INSERT INTO command_idempotency_legal_holds (tenant_id, route_template, reason, placed_by)
			VALUES ($1::uuid, $2, $3, $4) RETURNING hold_id::text`, tenantID, route, strings.TrimSpace(reason), principalID).Scan(&id)
	})
	return id, mapPgError(err)
}

// ReleaseLegalHold records the release of an active hold; the hold row stays as evidence.
func (s *PgStore) ReleaseLegalHold(ctx context.Context, tenantID, holdID, principalID string) error {
	return mapPgError(s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE command_idempotency_legal_holds SET released_by = $3, released_at = now()
			WHERE hold_id = $1::uuid AND tenant_id = $2::uuid AND released_at IS NULL`, holdID, tenantID, principalID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrLegalHoldNotFound
		}
		return nil
	}))
}

// IdempotencyStats are the figures the directive asks to monitor: claim age, archive lag and storage.
type IdempotencyStats struct {
	HotClaims          int64
	ArchivedClaims     int64
	OldestUnarchived   *time.Time // completed_at of the oldest completed claim not yet archived (archive lag)
	UnfinishedClaims   int64      // claims without a result: must stay at zero (a crash never leaves one)
	ActiveLegalHolds   int64
	HotResultBytes     int64
	ArchivedResultSize int64
}

// IdempotencyStats reports the tenant's idempotency storage and archive lag.
func (s *PgStore) IdempotencyStats(ctx context.Context, tenantID string) (*IdempotencyStats, error) {
	var st IdempotencyStats
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT (SELECT count(*) FROM command_idempotency WHERE tenant_id = $1::uuid),
			       (SELECT count(*) FROM command_idempotency_archive WHERE tenant_id = $1::uuid),
			       (SELECT min(c.completed_at) FROM command_idempotency c
			         WHERE c.tenant_id = $1::uuid AND c.result_status IS NOT NULL
			           AND NOT EXISTS (SELECT 1 FROM command_idempotency_archive a
			                            WHERE a.tenant_id = c.tenant_id AND a.principal_id = c.principal_id
			                              AND a.route_template = c.route_template AND a.idempotency_key = c.idempotency_key)),
			       (SELECT count(*) FROM command_idempotency WHERE tenant_id = $1::uuid AND result_status IS NULL),
			       (SELECT count(*) FROM command_idempotency_legal_holds WHERE tenant_id = $1::uuid AND released_at IS NULL),
			       (SELECT COALESCE(sum(octet_length(result_body)), 0) FROM command_idempotency WHERE tenant_id = $1::uuid),
			       (SELECT COALESCE(sum(octet_length(result_body)), 0) FROM command_idempotency_archive WHERE tenant_id = $1::uuid)`,
			tenantID).Scan(&st.HotClaims, &st.ArchivedClaims, &st.OldestUnarchived, &st.UnfinishedClaims, &st.ActiveLegalHolds,
			&st.HotResultBytes, &st.ArchivedResultSize)
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return &st, nil
}

// lookupArchive returns the archived tombstone for the claim's key, or nil.
func lookupArchive(ctx context.Context, tx pgx.Tx, tenantID string, c domain.IdempotencyClaim) (*domain.CommandRecord, error) {
	var rec domain.CommandRecord
	var body *string
	var checks []byte
	err := tx.QueryRow(ctx, `
		SELECT request_hash, result_status, result_body, authz_checks FROM command_idempotency_archive
		WHERE tenant_id = $1::uuid AND principal_id = $2 AND route_template = $3 AND idempotency_key = $4`,
		tenantID, c.PrincipalID, c.RouteTemplate, c.Key).Scan(&rec.RequestHash, &rec.Status, &body, &checks)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rec.Archived = true
	if body == nil {
		rec.BodyExpired = true
	} else {
		rec.Body = []byte(*body)
	}
	if checks != nil {
		if err := json.Unmarshal(checks, &rec.AuthzChecks); err != nil {
			return nil, fmt.Errorf("idempotency: decode the archived authorization checks: %w", err)
		}
	}
	return &rec, nil
}
