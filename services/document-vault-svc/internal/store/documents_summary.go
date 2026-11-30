package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/document-vault-svc/internal/domain"
)

// DocumentsSummary counts one legal entity's documents in a single tenant-scoped
// transaction, so every figure comes from the same snapshot.
func (s *PgStore) DocumentsSummary(ctx context.Context, legalEntityID string) (*domain.DocumentsSummary, error) {
	out := &domain.DocumentsSummary{ByClassification: []domain.CountBy{}, ByStatus: []domain.CountBy{}}
	err := s.withTenant(ctx, func(tx pgx.Tx, tenantID string) error {
		var last *time.Time
		if err := tx.QueryRow(ctx, `
			SELECT count(*), count(*) FILTER (WHERE declared_at IS NOT NULL), max(updated_at)
			FROM documents WHERE tenant_id = $1::uuid AND legal_entity_id = $2::uuid`,
			tenantID, legalEntityID).Scan(&out.Total, &out.Declared, &last); err != nil {
			return fmt.Errorf("document store unavailable: %w", mapPgError(err))
		}
		out.LastUpdatedAt = last

		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM documents d
			WHERE d.tenant_id = $1::uuid AND d.legal_entity_id = $2::uuid
			AND NOT EXISTS (
				SELECT 1 FROM record_classifications rc
				WHERE rc.document_id = d.document_id AND rc.status IN ('CONFIRMED', 'RESTRICTED')
			)`, tenantID, legalEntityID).Scan(&out.Unclassified); err != nil {
			return fmt.Errorf("document store unavailable: %w", mapPgError(err))
		}

		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM document_versions v
			JOIN documents d ON d.document_id = v.document_id
			WHERE d.tenant_id = $1::uuid AND d.legal_entity_id = $2::uuid`,
			tenantID, legalEntityID).Scan(&out.VersionsTotal); err != nil {
			return fmt.Errorf("document store unavailable: %w", mapPgError(err))
		}

		for _, g := range []struct {
			column string
			into   *[]domain.CountBy
		}{{"classification", &out.ByClassification}, {"status", &out.ByStatus}} {
			rows, err := tx.Query(ctx, `
				SELECT `+g.column+`::text, count(*) FROM documents
				WHERE tenant_id = $1::uuid AND legal_entity_id = $2::uuid
				GROUP BY 1 ORDER BY 2 DESC, 1`, tenantID, legalEntityID)
			if err != nil {
				return fmt.Errorf("document store unavailable: %w", mapPgError(err))
			}
			for rows.Next() {
				var c domain.CountBy
				if err := rows.Scan(&c.Key, &c.Count); err != nil {
					rows.Close()
					return fmt.Errorf("document store unavailable: %w", err)
				}
				*g.into = append(*g.into, c)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return fmt.Errorf("document store unavailable: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
