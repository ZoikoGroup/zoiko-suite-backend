package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// RunAuditEntry is one recorded event about a run, read from the transactional
// outbox. The outbox row is written in the same transaction as the change it
// describes, so an entry exists if and only if the change committed.
type RunAuditEntry struct {
	Sequence      int64      `json:"sequence"`
	ObjectID      string     `json:"object_id"`
	EventType     string     `json:"event_type"`
	EmittedAt     *time.Time `json:"emitted_at,omitempty"`
	RecordedAt    time.Time  `json:"recorded_at"`
	ActorID       string     `json:"actor_id,omitempty"`
	CorrelationID string     `json:"correlation_id,omitempty"`
	// Published is whether the event has reached the event bus; recording does not depend on it.
	Published bool `json:"published"`
}

// ListRunAuditTrail returns the recorded events whose object is one of objectIDs,
// oldest first. Tenant isolation is the outbox row-level-security policy.
func (s *PgStore) ListRunAuditTrail(ctx context.Context, objectIDs []string, limit int) ([]RunAuditEntry, error) {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return nil, err
	}
	if len(objectIDs) == 0 {
		return []RunAuditEntry{}, nil
	}
	if limit < 1 || limit > 1000 {
		limit = 1000
	}
	out := []RunAuditEntry{}
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, `
			SELECT outbox_id, object_id, event_type,
			       NULLIF(payload->>'emitted_at','')::timestamptz,
			       created_at,
			       COALESCE(payload->>'actor_id',''),
			       COALESCE(payload->>'correlation_id',''),
			       published_at IS NOT NULL
			FROM wfp_outbox
			WHERE tenant_id = $1 AND object_id = ANY($2)
			ORDER BY outbox_id
			LIMIT $3`, tenantID, objectIDs, limit)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var a RunAuditEntry
			if e := rows.Scan(&a.Sequence, &a.ObjectID, &a.EventType, &a.EmittedAt, &a.RecordedAt,
				&a.ActorID, &a.CorrelationID, &a.Published); e != nil {
				return e
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, err
}
