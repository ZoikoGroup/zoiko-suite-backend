package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

)

// Governed redrive of quarantined outbox events (Round 2 directive Q16).
//
// The relay parks a row (status FAILED, failed_at set) after OutboxMaxAttempts consecutive failed publishes. A redrive
// puts such rows back in the relay's queue (status PENDING, attempts 0, last_error and failed_at cleared,
// next_attempt_at now) after an operator has fixed the cause. It never re-runs a business command: outbox_id,
// event_type, event_payload, correlation_id, destination and created_at of the row are untouched and the relay
// publishes the original row. event_outbox has no legal_entity_id column: the entity of a row is the legal_entity_id of
// its envelope (event_payload->>'legal_entity_id'); a row whose envelope names none cannot be authorized.
//
//   - DIRECT: up to DirectLimit rows. One authorized actor; the redrive executes in the request's own transaction.
//   - BULK: more rows than DirectLimit. A request is recorded, frozen to the exact event ids it names, and waits
//     (time-bounded) for a DIFFERENT actor to approve it; the database trigger refuses a same-actor approval.
//
// Every redrive is append-only: outbox_redrive_requests, outbox_redrive_decisions and one outbox_requeues row per
// event put back. Eligibility is re-checked under a row lock at execution time (status = 'FAILED'), so a row the relay has since published, or another redrive has since requeued, is
// skipped and counted, and a second approval of the same request is refused.

var (
	ErrOutboxEventNotFound  = errors.New("outbox event not found")
	ErrOutboxEventNotParked = errors.New("outbox event is not quarantined: it is already published or the relay is still retrying it")
	// ErrOutboxEventNoEntity: authorization is per legal entity, so an event that names none cannot be acted on here.
	ErrOutboxEventNoEntity = errors.New("outbox event names no legal entity, so it cannot be authorized")

	ErrRedriveNotFound        = errors.New("outbox redrive not found")
	ErrRedriveNothingEligible = errors.New("no quarantined, unpublished outbox event matches the scope")
	ErrRedriveTooLarge        = errors.New("the scope names more quarantined events than one redrive may hold: narrow it (event type, ids, age)")
	ErrRedriveInvalid         = errors.New("invalid redrive request")
	ErrRedriveAlreadyDecided  = errors.New("the redrive has already been decided")
	ErrRedriveExpired         = errors.New("the redrive request has expired: request it again")
	ErrRedriveSameActor       = errors.New("maker-checker: the requester of a bulk redrive cannot approve or reject it")
	ErrRedriveNotBulk         = errors.New("only a bulk redrive waits for a second actor")
	ErrRedriveRateLimited     = errors.New("redrive rate limit reached for this actor: try again later")
	// ErrRedriveConsumerInboxNotConfirmed (Q25): a bulk redrive replays events to consumers, so it is refused unless the
	// operator has attested that every consumer deduplicates by event id. This service does NOT verify the attestation.
	ErrRedriveConsumerInboxNotConfirmed = errors.New("bulk redrive refused: consumer-side idempotency inbox is not confirmed " +
		"(set REDRIVE_CONSUMER_INBOX_CONFIRMED=true only after confirming it; this flag is an unverified operator attestation, not a check)")
)

// Hard ceilings (directive ZS-LEG-DEC-083 G4): one direct redrive is at most 25 rows, one bulk redrive at most 500, and
// a bulk approval window is at most 24 hours. Configuration may tighten these, never loosen them.
const (
	MaxDirectLimit = 25
	MaxBulkRows    = 500
	MaxApprovalTTL = 24 * time.Hour
)

const (
	// entityExpr is the legal entity of an event_outbox row (aliased e): the legal_entity_id of its envelope.
	entityExpr = `NULLIF(e.event_payload->>'legal_entity_id', '')`
	outboxStatusFailed = "FAILED"

	RedriveModeDirect = "DIRECT"
	RedriveModeBulk   = "BULK"

	RedriveStatusPending  = "PENDING_APPROVAL"
	RedriveStatusExecuted = "EXECUTED"
	RedriveStatusRejected = "REJECTED"
	RedriveStatusExpired  = "EXPIRED"

	eventRedriveRequested = "outbox.redrive_requested"
	eventRedriveExecuted  = "outbox.redrive_executed"
	eventRedriveRejected  = "outbox.redrive_rejected"
)

// RedrivePolicy is the service's configured redrive policy.
type RedrivePolicy struct {
	// DirectLimit: a redrive of at most this many rows needs one authorized actor; more needs maker-checker.
	DirectLimit int
	// ApprovalTTL: how long a bulk request stays approvable.
	ApprovalTTL time.Duration
	// MaxRows bounds one redrive (and so its transaction).
	MaxRows int
	// RateLimit: at most this many redrive requests per actor and tenant in any RateWindow (a refused request is
	// ErrRedriveRateLimited). Zero disables the limit; the HTTP handler always configures one.
	RateLimit  int
	RateWindow time.Duration
	// ConsumerInboxConfirmed (Q25) is the operator's UNVERIFIED attestation that consumers deduplicate redriven events.
	// Without it a BULK redrive is refused (request and approval); dry run and single-event redrive are unaffected.
	ConsumerInboxConfirmed bool
}

// RedrivePreview is the read-only result of a dry run: what a real request with the same scope would freeze and how it
// would be governed. Nothing is recorded, locked or changed.
type RedrivePreview struct {
	DryRun             bool         `json:"dry_run"`
	LegalEntityID      string       `json:"legal_entity_id"`
	Scope              RedriveScope `json:"scope"`
	Mode               string       `json:"mode"`
	RequiresApproval   bool         `json:"requires_approval"`
	WouldRequeueCount  int          `json:"would_requeue_count"`
	EventIDs           []string     `json:"event_ids"`
	IneligibleEventIDs []string     `json:"ineligible_event_ids,omitempty"`
	DirectLimit        int          `json:"direct_limit"`
	MaxRows            int          `json:"max_rows"`
	ApprovalTTLSeconds int64        `json:"approval_ttl_seconds"`
}

// RedriveScope names what a redrive covers. LegalEntityID is required: authorization is per legal entity.
type RedriveScope struct {
	LegalEntityID    string   `json:"legal_entity_id"`
	EventType        string   `json:"event_type,omitempty"`
	EventIDs         []string `json:"event_ids,omitempty"`
	OlderThanSeconds int64    `json:"older_than_seconds,omitempty"`
}

// RedriveRequest is one request for a redrive.
type RedriveRequest struct {
	Scope         RedriveScope
	Reason        string
	EvidenceRef   string
	Actor         string
	CorrelationID string
}

// Redrive is a redrive as the caller sees it.
type Redrive struct {
	RedriveID      string       `json:"redrive_id"`
	LegalEntityID  string       `json:"legal_entity_id"`
	Mode           string       `json:"mode"`
	Status         string       `json:"status"`
	Scope          RedriveScope `json:"scope"`
	EventIDs       []string     `json:"event_ids"`
	RequestedCount int          `json:"requested_count"`
	DirectLimit    int          `json:"direct_limit"`
	Reason         string       `json:"reason"`
	EvidenceRef    *string      `json:"evidence_ref"`
	RequestedBy    string       `json:"requested_by"`
	RequestedAt    time.Time    `json:"requested_at"`
	ExpiresAt      time.Time    `json:"expires_at"`
	DecidedBy      *string      `json:"decided_by"`
	DecidedAt      *time.Time   `json:"decided_at"`
	DecisionNote   *string      `json:"decision_note"`
	RequeuedCount  *int         `json:"requeued_count"`
	SkippedCount   *int         `json:"skipped_count"`
	// IneligibleEventIDs lists the ids of an explicit id list that were not eligible when the request was made
	// (unknown, another entity's or tenant's, published, or not quarantined). Only set on the response to a request.
	IneligibleEventIDs []string `json:"ineligible_event_ids,omitempty"`
	// ConsumerInboxAttested (Q25) is set on an executed BULK redrive: the operator attested, unverified, that consumers
	// deduplicate. It rides in the response and the outbox.redrive_executed event payload; it is not a stored column.
	ConsumerInboxAttested *bool `json:"consumer_inbox_attested,omitempty"`
}

// ParkedOutboxEvent is one quarantined event as an operator sees it. The payload is not included.
type ParkedOutboxEvent struct {
	OutboxEventID    string     `json:"outbox_event_id"`
	EventType        string     `json:"event_type"`
	Destination      string     `json:"destination"`
	LegalEntityID    string     `json:"legal_entity_id"`
	Attempts         int        `json:"attempts"`
	LastError        *string    `json:"last_error"`
	CreatedAt        time.Time  `json:"created_at"`
	FailedAt         *time.Time `json:"failed_at"`
	AgeSeconds       int64      `json:"age_seconds"`
	Requeues         int        `json:"requeues"`
}

// OutboxRequeue is the append-only record of one event put back.
type OutboxRequeue struct {
	RequeueID      string     `json:"requeue_id"`
	RedriveID      *string    `json:"redrive_id"`
	OutboxEventID  string     `json:"outbox_event_id"`
	LegalEntityID  string     `json:"legal_entity_id"`
	EventType      string     `json:"event_type"`
	AttemptsBefore int        `json:"attempts_before"`
	LastError      *string    `json:"last_error"`
	FailedAt       *time.Time `json:"failed_at"`
	Destination    string     `json:"destination"`
	Reason         string     `json:"reason"`
	EvidenceRef    *string    `json:"evidence_ref"`
	RequestedBy    string     `json:"requested_by"`
	ApprovedBy     *string    `json:"approved_by"`
	RequestedAt    time.Time  `json:"requested_at"`
}

// OutboxRedriveStore is what the redrive routes need (PgStore).
type OutboxRedriveStore interface {
	ListParkedOutboxEvents(ctx context.Context, legalEntityID, eventType string, limit, offset int) ([]ParkedOutboxEvent, error)
	OutboxEventEntity(ctx context.Context, outboxEventID string) (string, error)
	RequeueOutboxEvent(ctx context.Context, outboxEventID, reason, evidenceRef, actor, correlationID string, p RedrivePolicy) (*OutboxRequeue, error)
	RequestRedrive(ctx context.Context, req RedriveRequest, p RedrivePolicy) (*Redrive, error)
	PreviewRedrive(ctx context.Context, req RedriveRequest, p RedrivePolicy) (*RedrivePreview, error)
	GetRedrive(ctx context.Context, redriveID string) (*Redrive, error)
	ListRedrives(ctx context.Context, legalEntityID, status string, limit, offset int) ([]Redrive, error)
	DecideRedrive(ctx context.Context, redriveID string, approve bool, decider, note, correlationID string, p RedrivePolicy) (*Redrive, error)
}

var _ OutboxRedriveStore = (*PgStore)(nil)

func (s *PgStore) redriveTx(ctx context.Context) (pgx.Tx, string, error) {
	tenant, err := tenantOf(ctx)
	if err != nil {
		return nil, "", err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, "", err
	}
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenant); err != nil {
		_ = tx.Rollback(ctx)
		return nil, "", err
	}
	return tx, tenant, nil
}

// ListParkedOutboxEvents returns the caller's tenant's quarantined events of one legal entity, oldest first.
func (s *PgStore) ListParkedOutboxEvents(ctx context.Context, legalEntityID, eventType string, limit, offset int) ([]ParkedOutboxEvent, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	tx, tenant, err := s.redriveTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
		SELECT e.outbox_id::text, e.event_type, e.destination, `+entityExpr+`,
		       e.attempts, e.last_error, e.created_at, e.failed_at,
		       (SELECT count(*) FROM outbox_requeues q WHERE q.outbox_id = e.outbox_id AND q.tenant_id = e.tenant_id)
		FROM event_outbox e
		WHERE e.tenant_id = $1 AND `+entityExpr+` = $2 AND e.status = 'FAILED'
		  AND ($3 = '' OR e.event_type = $3)
		ORDER BY e.created_at ASC, e.outbox_id ASC
		LIMIT $4 OFFSET $5`, tenant, legalEntityID, eventType, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := time.Now()
	out := []ParkedOutboxEvent{}
	for rows.Next() {
		var p ParkedOutboxEvent
		if err := rows.Scan(&p.OutboxEventID, &p.EventType, &p.Destination, &p.LegalEntityID,
			&p.Attempts, &p.LastError, &p.CreatedAt, &p.FailedAt, &p.Requeues); err != nil {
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
	tx, tenant, err := s.redriveTx(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var entity *string
	err = tx.QueryRow(ctx, `SELECT `+entityExpr+` FROM event_outbox e WHERE e.outbox_id = $1 AND e.tenant_id = $2`, id, tenant).Scan(&entity)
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

// RequeueOutboxEvent redrives one quarantined event: a DIRECT redrive of exactly that event, by one authorized actor.
func (s *PgStore) RequeueOutboxEvent(ctx context.Context, outboxEventID, reason, evidenceRef, actor, correlationID string, p RedrivePolicy) (*OutboxRequeue, error) {
	id, err := uuid.Parse(outboxEventID)
	if err != nil {
		return nil, ErrOutboxEventNotFound
	}
	if strings.TrimSpace(reason) == "" || actor == "" {
		return nil, fmt.Errorf("%w: reason and actor are required", ErrRedriveInvalid)
	}
	tx, tenant, err := s.redriveTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		entity *string
		status string
	)
	err = tx.QueryRow(ctx, `SELECT `+entityExpr+`, e.status FROM event_outbox e
		WHERE e.outbox_id = $1 AND e.tenant_id = $2 FOR UPDATE`, id, tenant).Scan(&entity, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrOutboxEventNotFound
	}
	if err != nil {
		return nil, err
	}
	if status != outboxStatusFailed {
		return nil, ErrOutboxEventNotParked
	}
	if entity == nil || *entity == "" {
		return nil, ErrOutboxEventNoEntity
	}
	rd, err := s.requestRedriveTx(ctx, tx, tenant, RedriveRequest{
		Scope:  RedriveScope{LegalEntityID: *entity, EventIDs: []string{id.String()}},
		Reason: reason, EvidenceRef: evidenceRef, Actor: actor, CorrelationID: correlationID,
	}, p)
	if err != nil {
		if errors.Is(err, ErrRedriveNothingEligible) {
			return nil, ErrOutboxEventNotParked
		}
		return nil, err
	}
	x, err := scanRequeue(tx.QueryRow(ctx, requeueSelect+` WHERE redrive_id = $1::uuid AND outbox_id = $2 AND tenant_id = $3`, rd.RedriveID, id, tenant))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return x, nil
}

const requeueSelect = `SELECT requeue_id::text, redrive_id::text, outbox_id::text, legal_entity_id, event_type, attempts_before,
	last_error, failed_at, destination, reason, evidence_ref, requested_by, approved_by, requested_at FROM outbox_requeues`

func scanRequeue(row pgx.Row) (*OutboxRequeue, error) {
	var x OutboxRequeue
	if err := row.Scan(&x.RequeueID, &x.RedriveID, &x.OutboxEventID, &x.LegalEntityID, &x.EventType, &x.AttemptsBefore,
		&x.LastError, &x.FailedAt, &x.Destination, &x.Reason, &x.EvidenceRef, &x.RequestedBy, &x.ApprovedBy, &x.RequestedAt); err != nil {
		return nil, err
	}
	return &x, nil
}

// RequestRedrive records a redrive request for the quarantined events its scope names. At most p.DirectLimit rows: it
// executes at once (one actor). More: it is recorded as BULK and waits for a second actor to approve it.
func (s *PgStore) RequestRedrive(ctx context.Context, req RedriveRequest, p RedrivePolicy) (*Redrive, error) {
	tx, tenant, err := s.redriveTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rd, err := s.requestRedriveTx(ctx, tx, tenant, req, p)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return rd, nil
}

// PreviewRedrive is the DRY RUN of RequestRedrive: it selects exactly the rows a real request would freeze and reports
// them with the mode that would apply, in a transaction that is always rolled back. It records nothing, locks nothing
// and takes no rate-limit slot.
func (s *PgStore) PreviewRedrive(ctx context.Context, req RedriveRequest, p RedrivePolicy) (*RedrivePreview, error) {
	tx, tenant, err := s.redriveTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if strings.TrimSpace(req.Reason) == "" {
		req.Reason = "dry run"
	}
	if req.Actor == "" {
		req.Actor = "dry-run"
	}
	sel, err := selectRedriveScope(ctx, tx, tenant, req, p)
	if err != nil {
		return nil, err
	}
	mode := RedriveModeDirect
	if len(sel.ids) > p.DirectLimit {
		mode = RedriveModeBulk
	}
	return &RedrivePreview{
		DryRun: true, LegalEntityID: sel.scope.LegalEntityID, Scope: sel.scope, Mode: mode, RequiresApproval: mode == RedriveModeBulk,
		WouldRequeueCount: len(sel.ids), EventIDs: sel.ids, IneligibleEventIDs: sel.ineligible,
		DirectLimit: p.DirectLimit, MaxRows: p.MaxRows, ApprovalTTLSeconds: int64(p.ApprovalTTL.Seconds()),
	}, nil
}

type redriveSelection struct {
	scope      RedriveScope
	ids        []string
	ineligible []string
}

// checkRedrivePolicy refuses a policy that is unset or looser than the directive's ceilings.
func checkRedrivePolicy(p RedrivePolicy) error {
	if p.DirectLimit < 1 || p.DirectLimit > MaxDirectLimit || p.ApprovalTTL <= 0 || p.ApprovalTTL > MaxApprovalTTL ||
		p.MaxRows < p.DirectLimit || p.MaxRows > MaxBulkRows || p.RateLimit < 0 || (p.RateLimit > 0 && p.RateWindow <= 0) {
		return fmt.Errorf("%w: redrive policy is not configured", ErrRedriveInvalid)
	}
	return nil
}

func (s *PgStore) requestRedriveTx(ctx context.Context, tx pgx.Tx, tenant string, req RedriveRequest, p RedrivePolicy) (*Redrive, error) {
	sel, err := selectRedriveScope(ctx, tx, tenant, req, p)
	if err != nil {
		return nil, err
	}
	req.Reason, req.Scope = strings.TrimSpace(req.Reason), sel.scope
	ids, ineligible := sel.ids, sel.ineligible
	if p.RateLimit > 0 {
		// Serialise one actor's requests so two concurrent ones cannot both slip under the limit.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "redrive-rate|"+tenant+"|"+req.Actor); err != nil {
			return nil, err
		}
		var recent int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM outbox_redrive_requests
			WHERE tenant_id = $1 AND requested_by = $2 AND requested_at > clock_timestamp() - make_interval(secs => $3)`,
			tenant, req.Actor, p.RateWindow.Seconds()).Scan(&recent); err != nil {
			return nil, err
		}
		if recent >= p.RateLimit {
			return nil, ErrRedriveRateLimited
		}
	}

	mode := RedriveModeDirect
	if len(ids) > p.DirectLimit {
		mode = RedriveModeBulk
		if !p.ConsumerInboxConfirmed {
			return nil, ErrRedriveConsumerInboxNotConfirmed
		}
	}
	return s.insertRedrive(ctx, tx, tenant, req, p, mode, ids, ineligible)
}

// selectRedriveScope validates a request and freezes the rows it names (read only): eligible now, in the order the
// relay would have sent them.
func selectRedriveScope(ctx context.Context, tx pgx.Tx, tenant string, req RedriveRequest, p RedrivePolicy) (*redriveSelection, error) {
	if err := checkRedrivePolicy(p); err != nil {
		return nil, err
	}
	req.Reason = strings.TrimSpace(req.Reason)
	req.Scope.LegalEntityID = strings.TrimSpace(req.Scope.LegalEntityID)
	req.Scope.EventType = strings.TrimSpace(req.Scope.EventType)
	if req.Reason == "" || req.Actor == "" || req.Scope.LegalEntityID == "" {
		return nil, fmt.Errorf("%w: legal_entity_id, reason and actor are required", ErrRedriveInvalid)
	}
	if req.Scope.OlderThanSeconds < 0 {
		return nil, fmt.Errorf("%w: older_than_seconds cannot be negative", ErrRedriveInvalid)
	}
	var wanted []uuid.UUID
	seen := map[uuid.UUID]bool{}
	for _, raw := range req.Scope.EventIDs {
		id, err := uuid.Parse(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("%w: %q is not an event id", ErrRedriveInvalid, raw)
		}
		if !seen[id] {
			seen[id] = true
			wanted = append(wanted, id)
		}
	}
	if len(wanted) > p.MaxRows {
		return nil, ErrRedriveTooLarge
	}
	req.Scope.EventIDs = req.Scope.EventIDs[:0]
	for _, id := range wanted {
		req.Scope.EventIDs = append(req.Scope.EventIDs, id.String())
	}

	// Freeze the rows the request names: eligible now, in the order the relay would have sent them.
	var ids []string
	rows, err := tx.Query(ctx, `
		SELECT e.outbox_id::text FROM event_outbox e
		 WHERE e.tenant_id = $1 AND `+entityExpr+` = $2 AND e.status = 'FAILED'
		   AND ($3 = '' OR e.event_type = $3)
		   AND ($4::uuid[] IS NULL OR e.outbox_id = ANY($4))
		   AND ($5::bigint = 0 OR e.created_at <= clock_timestamp() - make_interval(secs => $5))
		 ORDER BY e.created_at, e.outbox_id
		 LIMIT $6`,
		tenant, req.Scope.LegalEntityID, req.Scope.EventType, nilIfEmptyUUIDs(wanted), req.Scope.OlderThanSeconds, p.MaxRows+1)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) > p.MaxRows {
		return nil, ErrRedriveTooLarge
	}
	if len(ids) == 0 {
		return nil, ErrRedriveNothingEligible
	}
	var ineligible []string
	if len(wanted) > 0 {
		found := map[string]bool{}
		for _, id := range ids {
			found[id] = true
		}
		for _, id := range wanted {
			if !found[id.String()] {
				ineligible = append(ineligible, id.String())
			}
		}
	}

	return &redriveSelection{scope: req.Scope, ids: ids, ineligible: ineligible}, nil
}

// insertRedrive records the request with the rows frozen by selectRedriveScope and, for a DIRECT redrive, executes it.
func (s *PgStore) insertRedrive(ctx context.Context, tx pgx.Tx, tenant string, req RedriveRequest, p RedrivePolicy, mode string, ids, ineligible []string) (*Redrive, error) {
	scopeJSON, err := json.Marshal(req.Scope)
	if err != nil {
		return nil, err
	}
	var ev *string
	if e := strings.TrimSpace(req.EvidenceRef); e != "" {
		ev = &e
	}
	var redriveID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO outbox_redrive_requests
		  (tenant_id, legal_entity_id, mode, scope, event_ids, requested_count, direct_limit, reason, evidence_ref, requested_by, expires_at)
		VALUES ($1,$2,$3,$4,$5::text[]::uuid[],$6,$7,$8,$9,$10, clock_timestamp() + make_interval(secs => $11))
		RETURNING redrive_id::text`,
		tenant, req.Scope.LegalEntityID, mode, scopeJSON, ids, len(ids), p.DirectLimit, req.Reason, ev, req.Actor, p.ApprovalTTL.Seconds()).
		Scan(&redriveID); err != nil {
		return nil, err
	}
	rd, err := getRedriveTx(ctx, tx, tenant, redriveID, false)
	if err != nil {
		return nil, err
	}
	if mode == RedriveModeDirect {
		if err := s.executeRedrive(ctx, tx, tenant, rd, req.Actor, "", req.CorrelationID); err != nil {
			return nil, err
		}
	} else if err := emitRedrive(ctx, tx, tenant, eventRedriveRequested, rd, req.Actor, req.CorrelationID); err != nil {
		return nil, err
	}
	if rd, err = getRedriveTx(ctx, tx, tenant, redriveID, false); err != nil {
		return nil, err
	}
	rd.IneligibleEventIDs = ineligible
	return rd, nil
}

func nilIfEmptyUUIDs(ids []uuid.UUID) []uuid.UUID {
	if len(ids) == 0 {
		return nil
	}
	return ids
}

const redriveSelect = `
	SELECT r.redrive_id::text, r.legal_entity_id, r.mode,
	       CASE WHEN d.redrive_id IS NOT NULL THEN d.outcome
	            WHEN clock_timestamp() > r.expires_at THEN 'EXPIRED' ELSE 'PENDING_APPROVAL' END AS status,
	       r.scope, r.event_ids::text[], r.requested_count, r.direct_limit, r.reason, r.evidence_ref, r.requested_by,
	       r.requested_at, r.expires_at, d.decided_by, d.decided_at, d.decision_note, d.requeued_count, d.skipped_count
	  FROM outbox_redrive_requests r
	  LEFT JOIN outbox_redrive_decisions d ON d.redrive_id = r.redrive_id`

func scanRedrive(row pgx.Row) (*Redrive, error) {
	var (
		r     Redrive
		scope []byte
	)
	if err := row.Scan(&r.RedriveID, &r.LegalEntityID, &r.Mode, &r.Status, &scope, &r.EventIDs, &r.RequestedCount, &r.DirectLimit,
		&r.Reason, &r.EvidenceRef, &r.RequestedBy, &r.RequestedAt, &r.ExpiresAt, &r.DecidedBy, &r.DecidedAt, &r.DecisionNote,
		&r.RequeuedCount, &r.SkippedCount); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(scope, &r.Scope); err != nil {
		return nil, err
	}
	return &r, nil
}

func getRedriveTx(ctx context.Context, tx pgx.Tx, tenant, redriveID string, lock bool) (*Redrive, error) {
	id, err := uuid.Parse(redriveID)
	if err != nil {
		return nil, ErrRedriveNotFound
	}
	// Lock the request row on its own first: a FOR UPDATE inside the join would not re-read the decision row after
	// waiting for a concurrent decider, so a second approval would go on to execute. The next statement sees it.
	if lock {
		var one int
		err := tx.QueryRow(ctx, `SELECT 1 FROM outbox_redrive_requests WHERE redrive_id = $1 AND tenant_id = $2 FOR UPDATE`, id, tenant).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRedriveNotFound
		}
		if err != nil {
			return nil, err
		}
	}
	r, err := scanRedrive(tx.QueryRow(ctx, redriveSelect+` WHERE r.redrive_id = $1 AND r.tenant_id = $2`, id, tenant))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrRedriveNotFound
	}
	return r, err
}

// GetRedrive returns one redrive of the caller's tenant.
func (s *PgStore) GetRedrive(ctx context.Context, redriveID string) (*Redrive, error) {
	tx, tenant, err := s.redriveTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return getRedriveTx(ctx, tx, tenant, redriveID, false)
}

// ListRedrives returns the redrives of one legal entity, newest first; status filters when set.
func (s *PgStore) ListRedrives(ctx context.Context, legalEntityID, status string, limit, offset int) ([]Redrive, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	tx, tenant, err := s.redriveTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT * FROM (`+redriveSelect+` WHERE r.tenant_id = $1 AND r.legal_entity_id = $2) x
		WHERE $3 = '' OR x.status = $3 ORDER BY x.requested_at DESC, x.redrive_id LIMIT $4 OFFSET $5`,
		tenant, legalEntityID, status, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Redrive{}
	for rows.Next() {
		r, err := scanRedrive(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// DecideRedrive approves (and executes) or rejects a BULK redrive request. The decider must differ from the
// requester and the request must not have expired; a request is decided once.
func (s *PgStore) DecideRedrive(ctx context.Context, redriveID string, approve bool, decider, note, correlationID string, p RedrivePolicy) (*Redrive, error) {
	note = strings.TrimSpace(note)
	if decider == "" || (!approve && note == "") {
		return nil, fmt.Errorf("%w: a decider is required, and a rejection needs a note", ErrRedriveInvalid)
	}
	tx, tenant, err := s.redriveTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rd, err := getRedriveTx(ctx, tx, tenant, redriveID, true)
	if err != nil {
		return nil, err
	}
	switch {
	case rd.Mode != RedriveModeBulk:
		return nil, ErrRedriveNotBulk
	case rd.Status == RedriveStatusExecuted || rd.Status == RedriveStatusRejected:
		return nil, ErrRedriveAlreadyDecided
	case decider == rd.RequestedBy:
		return nil, ErrRedriveSameActor
	case rd.Status == RedriveStatusExpired:
		return nil, ErrRedriveExpired
	}
	if approve {
		if !p.ConsumerInboxConfirmed {
			return nil, ErrRedriveConsumerInboxNotConfirmed
		}
		attested := true
		rd.ConsumerInboxAttested = &attested
		if err := s.executeRedrive(ctx, tx, tenant, rd, decider, note, correlationID); err != nil {
			return nil, err
		}
	} else {
		var n *string
		if note != "" {
			n = &note
		}
		if _, err := tx.Exec(ctx, `INSERT INTO outbox_redrive_decisions (redrive_id, tenant_id, outcome, decided_by, decision_note, requeued_count, skipped_count)
			VALUES ($1::uuid,$2,'REJECTED',$3,$4,0,0)`, rd.RedriveID, tenant, decider, n); err != nil {
			return nil, err
		}
		rd.Status = RedriveStatusRejected
		if err := emitRedrive(ctx, tx, tenant, eventRedriveRejected, rd, decider, correlationID); err != nil {
			return nil, err
		}
	}
	out, err := getRedriveTx(ctx, tx, tenant, redriveID, false)
	if err != nil {
		return nil, err
	}
	if approve {
		out.ConsumerInboxAttested = rd.ConsumerInboxAttested
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// executeRedrive puts the frozen rows of rd back in the relay's queue, under row locks and with the expected state
// re-checked (unpublished and quarantined), records one outbox_requeues row per event put back, records the decision
// and emits the audit event, all in tx. decider is the requester itself for a DIRECT redrive.
func (s *PgStore) executeRedrive(ctx context.Context, tx pgx.Tx, tenant string, rd *Redrive, decider, note, correlationID string) error {
	ids := make([]uuid.UUID, 0, len(rd.EventIDs))
	for _, raw := range rd.EventIDs {
		id, err := uuid.Parse(raw)
		if err != nil {
			return err
		}
		ids = append(ids, id)
	}
	// Lock the rows that are still in the expected state, in id order (two redrives cannot deadlock). A row the
	// relay published, or another redrive requeued, since the request was made no longer matches and is skipped.
	rows, err := tx.Query(ctx, `
		SELECT e.outbox_id, e.event_type, e.destination, e.attempts, e.last_error, e.failed_at
		  FROM event_outbox e
		 WHERE e.tenant_id = $1 AND `+entityExpr+` = $2 AND e.outbox_id = ANY($3)
		   AND e.status = 'FAILED'
		 ORDER BY e.outbox_id
		   FOR UPDATE`, tenant, rd.LegalEntityID, ids)
	if err != nil {
		return err
	}
	type locked struct {
		id        uuid.UUID
		eventType   string
		destination string
		attempts    int
		lastError   *string
		failedAt    *time.Time
	}
	var held []locked
	for rows.Next() {
		var l locked
		if err := rows.Scan(&l.id, &l.eventType, &l.destination, &l.attempts, &l.lastError, &l.failedAt); err != nil {
			rows.Close()
			return err
		}
		held = append(held, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var approvedBy *string
	if rd.Mode == RedriveModeBulk {
		approvedBy = &decider
	}
	var requeuedIDs []uuid.UUID
	for _, l := range held {
		if _, err := tx.Exec(ctx, `INSERT INTO outbox_requeues
			(tenant_id, outbox_id, legal_entity_id, event_type, destination, attempts_before, last_error, failed_at, reason, evidence_ref,
			 requested_by, redrive_id, approved_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12::uuid,$13)`,
			tenant, l.id, rd.LegalEntityID, l.eventType, l.destination, l.attempts, l.lastError, l.failedAt, rd.Reason, rd.EvidenceRef,
			rd.RequestedBy, rd.RedriveID, approvedBy); err != nil {
			return err
		}
		requeuedIDs = append(requeuedIDs, l.id)
	}
	if len(requeuedIDs) > 0 {
		tag, err := tx.Exec(ctx, `UPDATE event_outbox
			   SET status = 'PENDING', attempts = 0, last_error = NULL, failed_at = NULL, next_attempt_at = clock_timestamp()
			 WHERE tenant_id = $1 AND outbox_id = ANY($2) AND status = 'FAILED'`,
			tenant, requeuedIDs)
		if err != nil {
			return err
		}
		if int(tag.RowsAffected()) != len(requeuedIDs) {
			return fmt.Errorf("outbox redrive %s: %d rows locked but %d requeued", rd.RedriveID, len(requeuedIDs), tag.RowsAffected())
		}
	}
	requeued, skipped := len(requeuedIDs), len(ids)-len(requeuedIDs)
	if rd.Mode == RedriveModeDirect && requeued == 0 {
		return ErrRedriveNothingEligible
	}
	var n *string
	if note != "" {
		n = &note
	}
	if _, err := tx.Exec(ctx, `INSERT INTO outbox_redrive_decisions (redrive_id, tenant_id, outcome, decided_by, decision_note, requeued_count, skipped_count)
		VALUES ($1::uuid,$2,'EXECUTED',$3,$4,$5,$6)`, rd.RedriveID, tenant, decider, n, requeued, skipped); err != nil {
		return err
	}
	rd.Status = RedriveStatusExecuted
	rd.RequeuedCount, rd.SkippedCount = &requeued, &skipped
	rd.DecidedBy = &decider
	return emitRedrive(ctx, tx, tenant, eventRedriveExecuted, rd, decider, correlationID)
}

// emitRedrive writes the audit event of a redrive into the outbox, in the transaction of the redrive itself.
func emitRedrive(ctx context.Context, tx pgx.Tx, tenant, eventType string, rd *Redrive, actor, correlationID string) error {
	raw, err := json.Marshal(rd)
	if err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	if correlationID == "" {
		correlationID = "redrive-" + rd.RedriveID
	}
	return insertOutboxEventTx(ctx, tx, tenant, eventType, correlationID, rd.LegalEntityID, "", actor, body)
}
