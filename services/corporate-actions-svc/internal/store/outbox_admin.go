package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/corporate-actions-svc/internal/middleware"
)

// Quarantined ("parked") outbox events. The relay retries a recoverable failure for as long as it takes (migration
// 000016), so an event is quarantined only when it can never be delivered as it is, or, for the rows the old
// ten-attempt cap stranded, with the reason LEGACY_ATTEMPT_CAP_STRANDED. It stays in outbox_events until an operator,
// having fixed the cause, requeues it. Every requeue is kept append-only in outbox_requeues (migration 000012).

var (
	ErrOutboxEventNotFound  = errors.New("outbox event not found")
	ErrOutboxEventNotParked = errors.New("outbox event is not quarantined: it is already published or the relay is still retrying it")
	// ErrOutboxEventNoEntity: authorization is per legal entity, so an event that names none cannot be acted on here.
	ErrOutboxEventNoEntity = errors.New("outbox event names no legal entity, so it cannot be authorized")
)

// ParkedOutboxEvent is one parked event as an operator sees it. The payload is not included.
type ParkedOutboxEvent struct {
	OutboxEventID string    `json:"outbox_event_id"`
	AggregateType string    `json:"aggregate_type"`
	AggregateID   string    `json:"aggregate_id"`
	EventType     string    `json:"event_type"`
	LegalEntityID string    `json:"legal_entity_id"`
	Attempts      int       `json:"publish_attempts"`
	LastError     *string   `json:"last_error"`
	// ErrorClass is TRANSIENT or PERMANENT; QuarantineReason says why the relay stopped (LEGACY_ATTEMPT_CAP_STRANDED
	// for a row the old cap stranded).
	ErrorClass       *string   `json:"last_error_class"`
	QuarantineReason string    `json:"quarantine_reason"`
	CreatedAt        time.Time `json:"created_at"`
	// ParkedAt is when the event was quarantined (never an invented time).
	ParkedAt *time.Time `json:"parked_at"`
	// AgeSeconds is the age of the event itself (now - created_at).
	AgeSeconds int64 `json:"age_seconds"`
	// Requeues is how many times an operator has already put this event back.
	Requeues int `json:"requeues"`
}

// OutboxRequeue is the append-only record of one requeue.
type OutboxRequeue struct {
	RequeueID      string     `json:"requeue_id"`
	OutboxEventID  string     `json:"outbox_event_id"`
	LegalEntityID  string     `json:"legal_entity_id"`
	EventType      string     `json:"event_type"`
	AttemptsBefore int        `json:"attempts_before"`
	LastError      *string    `json:"last_error"`
	ParkedAt       *time.Time `json:"parked_at"`
	Reason         string     `json:"reason"`
	EvidenceRef    *string    `json:"evidence_ref"`
	RequestedBy    string     `json:"requested_by"`
	RequestedAt    time.Time  `json:"requested_at"`
}

// OutboxAdminStore lists and requeues parked events (PgStore).
type OutboxAdminStore interface {
	ListParkedOutboxEvents(ctx context.Context, legalEntityID string, limit, offset int) ([]ParkedOutboxEvent, error)
	OutboxEventEntity(ctx context.Context, outboxEventID string) (string, error)
	RequeueOutboxEvent(ctx context.Context, outboxEventID, reason, evidenceRef, actor string) (*OutboxRequeue, error)
}

// ListParkedOutboxEvents returns the caller's tenant's parked events of one legal entity, oldest first.
func (s *PgStore) ListParkedOutboxEvents(ctx context.Context, legalEntityID string, limit, offset int) ([]ParkedOutboxEvent, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
		SELECT e.outbox_event_id::text, e.aggregate_type, e.aggregate_id, e.event_type, e.legal_entity_id,
		       e.publish_attempts, e.last_error, e.last_error_class, e.quarantine_reason, e.created_at, e.quarantined_at,
		       (SELECT count(*) FROM outbox_requeues q WHERE q.outbox_event_id = e.outbox_event_id AND q.tenant_id = e.tenant_id)
		FROM outbox_events e
		WHERE e.tenant_id = $1 AND e.legal_entity_id = $2 AND e.published_at IS NULL AND e.quarantined_at IS NOT NULL
		ORDER BY e.created_at ASC, e.outbox_event_id ASC
		LIMIT $3 OFFSET $4`, middleware.GetTenantID(ctx), legalEntityID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := time.Now()
	out := []ParkedOutboxEvent{}
	for rows.Next() {
		var p ParkedOutboxEvent
		if err := rows.Scan(&p.OutboxEventID, &p.AggregateType, &p.AggregateID, &p.EventType, &p.LegalEntityID,
			&p.Attempts, &p.LastError, &p.ErrorClass, &p.QuarantineReason, &p.CreatedAt, &p.ParkedAt, &p.Requeues); err != nil {
			return nil, err
		}
		p.AgeSeconds = int64(now.Sub(p.CreatedAt).Seconds())
		out = append(out, p)
	}
	return out, rows.Err()
}

// OutboxEventEntity returns the legal entity an outbox event belongs to, so the caller can be authorized against it
// before the event is touched. ErrOutboxEventNotFound for an unknown id or another tenant's event.
func (s *PgStore) OutboxEventEntity(ctx context.Context, outboxEventID string) (string, error) {
	id, err := uuid.Parse(outboxEventID)
	if err != nil {
		return "", ErrOutboxEventNotFound
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var entity *string
	err = tx.QueryRow(ctx, `SELECT legal_entity_id FROM outbox_events WHERE outbox_event_id = $1 AND tenant_id = $2`,
		id, middleware.GetTenantID(ctx)).Scan(&entity)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrOutboxEventNotFound
	}
	if err != nil {
		return "", err
	}
	if entity == nil || *entity == "" {
		return "", ErrOutboxEventNoEntity
	}
	return *entity, nil
}

// RequeueOutboxEvent puts a quarantined event back in the relay's queue: its attempt count, last error and
// quarantine are cleared and it becomes due now, and the requeue is recorded with who asked, why and on what
// evidence, in the same transaction. The event id, aggregate, type and payload are untouched and the business
// command is never re-run. Only a quarantined event can be requeued; the row is locked, so two operators cannot
// requeue it twice.
func (s *PgStore) RequeueOutboxEvent(ctx context.Context, outboxEventID, reason, evidenceRef, actor string) (*OutboxRequeue, error) {
	id, err := uuid.Parse(outboxEventID)
	if err != nil {
		return nil, ErrOutboxEventNotFound
	}
	if strings.TrimSpace(reason) == "" || actor == "" {
		return nil, errors.New("reason and actor are required")
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenant := middleware.GetTenantID(ctx)

	var (
		entity    *string
		eventType string
		attempts  int
		lastError *string
		parkedAt  *time.Time
		published *time.Time
	)
	err = tx.QueryRow(ctx, `SELECT legal_entity_id, event_type, publish_attempts, last_error, quarantined_at, published_at
		FROM outbox_events WHERE outbox_event_id = $1 AND tenant_id = $2 FOR UPDATE`, id, tenant).
		Scan(&entity, &eventType, &attempts, &lastError, &parkedAt, &published)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrOutboxEventNotFound
	}
	if err != nil {
		return nil, err
	}
	if published != nil || parkedAt == nil {
		return nil, ErrOutboxEventNotParked
	}
	if entity == nil || *entity == "" {
		return nil, ErrOutboxEventNoEntity
	}
	var ev *string
	if e := strings.TrimSpace(evidenceRef); e != "" {
		ev = &e
	}
	var x OutboxRequeue
	err = tx.QueryRow(ctx, `INSERT INTO outbox_requeues
		(tenant_id, outbox_event_id, legal_entity_id, event_type, attempts_before, last_error, parked_at, reason, evidence_ref, requested_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		RETURNING requeue_id::text, outbox_event_id::text, legal_entity_id, event_type, attempts_before, last_error,
		          parked_at, reason, evidence_ref, requested_by, requested_at`,
		tenant, id, *entity, eventType, attempts, lastError, parkedAt, strings.TrimSpace(reason), ev, actor).
		Scan(&x.RequeueID, &x.OutboxEventID, &x.LegalEntityID, &x.EventType, &x.AttemptsBefore, &x.LastError,
			&x.ParkedAt, &x.Reason, &x.EvidenceRef, &x.RequestedBy, &x.RequestedAt)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE outbox_events SET publish_attempts = 0, last_error = NULL, last_error_class = NULL, parked_at = NULL,
		       quarantined_at = NULL, quarantine_reason = NULL, next_attempt_at = clock_timestamp(),
		       lease_owner = NULL, lease_until = NULL
		WHERE outbox_event_id = $1 AND tenant_id = $2`, id, tenant); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &x, nil
}
