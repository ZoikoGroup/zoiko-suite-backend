package store

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/document-vault-svc/internal/domain"
)

// queueRows reads every retention state of the tenant with the ids of the legal holds
// currently applied to its record. Scoped by RLS (withTenant) and an explicit tenant
// predicate on both tables.
const queueSelect = `
	SELECT rs.retention_state_id::text, rs.record_id::text, rs.retention_rule_version_id::text, rs.state,
	       rs.trigger_date, rs.due_at, rs.approved_for_disposition_by_principal_id, rs.approved_for_disposition_at,
	       rs.disposition_approval_ref, rs.created_at,
	       COALESCE(h.hold_ids, ARRAY[]::text[])
	FROM record_retention_states rs
	LEFT JOIN (
		SELECT record_id, array_agg(DISTINCT hold_id::text ORDER BY hold_id::text) AS hold_ids
		FROM legal_hold_targets
		WHERE tenant_id::text = $1 AND applied_at IS NOT NULL AND released_at IS NULL
		GROUP BY record_id
	) h ON h.record_id = rs.record_id
	WHERE rs.tenant_id::text = $1`

func scanQueueEntry(row pgx.Row) (*domain.DispositionQueueEntry, error) {
	e := &domain.DispositionQueueEntry{ExecutionState: domain.ExecutionNotAvailable}
	var holds []string
	if err := row.Scan(&e.RetentionStateID, &e.RecordID, &e.RetentionRuleVersionID, &e.RetentionState,
		&e.TriggerDate, &e.DueAt, &e.ApprovedBy, &e.ApprovedAt, &e.DispositionApprovalRef, &e.CreatedAt, &holds); err != nil {
		return nil, err
	}
	e.Blockers = []domain.DispositionBlocker{}
	for _, id := range holds {
		e.Blockers = append(e.Blockers, domain.DispositionBlocker{Type: "LEGAL_HOLD", HoldID: id})
	}
	e.QueueState = domain.ComputeQueueState(e.RetentionState, len(holds) > 0)
	return e, nil
}

// ListDispositionQueue returns one page of the tenant's disposition queue, newest first.
// The queue state is derived after the read, so the queue_state filter is applied to the
// derived value on the rows read; pages are filled up to the limit.
func (s *PgStore) ListDispositionQueue(ctx context.Context, f domain.DispositionQueueFilter) (*domain.DispositionQueuePage, error) {
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	page := &domain.DispositionQueuePage{Data: []domain.DispositionQueueEntry{}}
	err := s.withTenant(ctx, func(tx pgx.Tx, tenantID string) error {
		var after, afterID any
		if f.AfterCreatedAt != nil {
			after, afterID = *f.AfterCreatedAt, f.AfterStateID
		}
		rows, err := tx.Query(ctx, queueSelect+`
			AND ($2::timestamptz IS NULL OR (rs.created_at, rs.retention_state_id) < ($2, $3::uuid))
			ORDER BY rs.created_at DESC, rs.retention_state_id DESC`, tenantID, after, afterID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			e, err := scanQueueEntry(rows)
			if err != nil {
				return err
			}
			if f.QueueState != "" && e.QueueState != f.QueueState {
				continue
			}
			page.Data = append(page.Data, *e)
			if len(page.Data) > limit {
				break
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("document store unavailable: %w", err)
	}
	if len(page.Data) > limit {
		page.Data = page.Data[:limit]
		last := page.Data[limit-1]
		page.NextCursor = EncodeQueueCursor(last.CreatedAt, last.RetentionStateID)
	}
	return page, nil
}

// SummariseDispositionQueue counts the tenant's retention states by queue state.
func (s *PgStore) SummariseDispositionQueue(ctx context.Context, now time.Time) (*domain.DispositionQueueSummary, error) {
	sum := &domain.DispositionQueueSummary{AsOf: now, ByQueueState: map[string]int{}, ExecutionState: domain.ExecutionNotAvailable,
		ExecutionNote: "disposition execution is not built in this service (OD-S03/OD-S05); no execution, partial or verified-complete count exists"}
	err := s.withTenant(ctx, func(tx pgx.Tx, tenantID string) error {
		rows, err := tx.Query(ctx, queueSelect, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			e, err := scanQueueEntry(rows)
			if err != nil {
				return err
			}
			sum.ByQueueState[e.QueueState]++
			sum.Total++
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("document store unavailable: %w", err)
	}
	return sum, nil
}

// EncodeQueueCursor / DecodeQueueCursor make the keyset cursor opaque.
func EncodeQueueCursor(at time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(at.UTC().Format(time.RFC3339Nano) + "|" + id))
}

func DecodeQueueCursor(c string) (time.Time, string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, "", err
	}
	ts, id, ok := strings.Cut(string(raw), "|")
	if !ok {
		return time.Time{}, "", errors.New("malformed cursor")
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return time.Time{}, "", err
	}
	if _, err := uuid.Parse(id); err != nil {
		return time.Time{}, "", err
	}
	return t, id, nil
}
