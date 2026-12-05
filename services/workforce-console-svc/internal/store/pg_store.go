package store

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/workforce-console-svc/internal/domain"
	"zoiko.io/workforce-console-svc/internal/events"
	svcmiddleware "zoiko.io/workforce-console-svc/internal/middleware"
)

type PgStore struct {
	pool *pgxpool.Pool
}

func New(pool *pgxpool.Pool) *PgStore { return &PgStore{pool: pool} }

// Meta is what every state-changing command carries from the request envelope.
type Meta struct {
	Actor          string
	CorrelationID  string
	IdempotencyKey string
}

func (s *PgStore) withTx(ctx context.Context, settings map[string]string, fn func(tx pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for k, v := range settings {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", k, v); err != nil {
			return fmt.Errorf("set %s: %w", k, err)
		}
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}

func (s *PgStore) withRLS(ctx context.Context, tenantID string, fn func(tx pgx.Tx) error) error {
	return s.withTx(ctx, map[string]string{"app.tenant_id": tenantID}, fn)
}

func (s *PgStore) withRelay(ctx context.Context, fn func(tx pgx.Tx) error) error {
	return s.withTx(ctx, map[string]string{"app.outbox_relay": "true"}, fn)
}

func tenantOf(ctx context.Context) (string, error) {
	t := svcmiddleware.TenantFromContext(ctx)
	if t == "" {
		return "", domain.ErrIdentityMissing
	}
	return t, nil
}

// overdueExpr is the single definition of "overdue": a dated, non-final action
// whose due date has passed on the calendar in the action's own IANA zone
// (spec AT-15). It is derived and never written to the business state.
const overdueExpr = `(action_state NOT IN ('COMPLETED','CANCELLED') AND due_at IS NOT NULL
	AND (due_at AT TIME ZONE timezone)::date < (now() AT TIME ZONE timezone)::date)`

const dueKeyExpr = `COALESCE(due_at, TIMESTAMPTZ '9999-12-31 00:00:00+00')`

const actionCols = `action_id, tenant_id, legal_entity_id, action_type, source_service, source_ref,
	employee_id, title, owner_role, assigned_to, due_at, timezone, action_state, privacy_class,
	evidence_refs, submitted_by, row_version, created_by, created_at, updated_at, ` + overdueExpr

func scanAction(row pgx.Row, a *domain.Action) error {
	var typ, state, privacy string
	var evidence []string
	err := row.Scan(&a.ActionID, &a.TenantID, &a.LegalEntityID, &typ, &a.SourceService, &a.SourceRef,
		&a.EmployeeID, &a.Title, &a.OwnerRole, &a.AssignedTo, &a.DueAt, &a.Timezone, &state, &privacy,
		&evidence, &a.SubmittedBy, &a.RowVersion, &a.CreatedBy, &a.CreatedAt, &a.UpdatedAt, &a.Overdue)
	if err != nil {
		return err
	}
	a.ActionType = domain.ActionType(typ)
	a.State = domain.State(state)
	a.PrivacyClass = domain.PrivacyClass(privacy)
	if evidence == nil {
		evidence = []string{}
	}
	a.EvidenceRefs = evidence
	return nil
}

const receiptCols = `seq, receipt_id, tenant_id, action_id, kind, from_state, to_state, actor_id, reason,
	evidence_ref, policy_version, resulting_version, idempotency_key, correlation_id, occurred_at`

func scanReceipt(row pgx.Row, r *domain.Receipt) error {
	var kind, to string
	var from *string
	if err := row.Scan(&r.Seq, &r.ReceiptID, &r.TenantID, &r.ActionID, &kind, &from, &to, &r.ActorID, &r.Reason,
		&r.EvidenceRef, &r.PolicyVersion, &r.ResultingVersion, &r.IdempotencyKey, &r.CorrelationID, &r.OccurredAt); err != nil {
		return err
	}
	r.Kind = domain.ReceiptKind(kind)
	r.ToState = domain.State(to)
	if from != nil {
		st := domain.State(*from)
		r.FromState = &st
	}
	return nil
}

func isUniqueViolation(err error, constraint string) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505" && strings.Contains(pg.ConstraintName, constraint)
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// insertReceiptAndEvent writes the immutable receipt and the outbox row. It is
// always called inside the transaction that changed the action.
func insertReceiptAndEvent(ctx context.Context, tx pgx.Tx, a domain.Action, kind domain.ReceiptKind,
	from *domain.State, reason, evidence *string, eventType string, m Meta) (domain.Receipt, error) {
	r := domain.Receipt{
		ReceiptID:        uuid.NewString(),
		TenantID:         a.TenantID,
		ActionID:         a.ActionID,
		Kind:             kind,
		FromState:        from,
		ToState:          a.State,
		ActorID:          m.Actor,
		Reason:           reason,
		EvidenceRef:      evidence,
		PolicyVersion:    domain.PolicyVersion,
		ResultingVersion: a.RowVersion,
		IdempotencyKey:   m.IdempotencyKey,
		CorrelationID:    m.CorrelationID,
	}
	var fromStr *string
	if from != nil {
		f := string(*from)
		fromStr = &f
	}
	err := tx.QueryRow(ctx, `
		INSERT INTO workforce_decision_receipts (receipt_id, tenant_id, action_id, kind, from_state, to_state,
			actor_id, reason, evidence_ref, policy_version, resulting_version, idempotency_key, correlation_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
		RETURNING seq, occurred_at`,
		r.ReceiptID, r.TenantID, r.ActionID, string(kind), fromStr, string(r.ToState), r.ActorID, reason,
		evidence, r.PolicyVersion, r.ResultingVersion, r.IdempotencyKey, r.CorrelationID).Scan(&r.Seq, &r.OccurredAt)
	if err != nil {
		if isUniqueViolation(err, "idx_workforce_receipts_idem") {
			return r, domain.ErrIdempotencyReuse
		}
		return r, err
	}
	body, err := events.Build(eventType, a, r)
	if err != nil {
		return r, fmt.Errorf("build event: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO workforce_console_outbox (tenant_id, object_id, event_type, payload)
		VALUES ($1, $2, $3, $4::jsonb)`, a.TenantID, a.ActionID, eventType, string(body)); err != nil {
		return r, fmt.Errorf("write outbox: %w", err)
	}
	return r, nil
}

// replayOf returns the result of an earlier command that used this
// idempotency key, or nil when the key is new. A key used for a different
// action or a different kind of command is refused (AT-13).
func replayOf(ctx context.Context, tx pgx.Tx, tenantID, key, actionID string, kind domain.ReceiptKind, to *domain.State) (*domain.Result, error) {
	var r domain.Receipt
	err := scanReceipt(tx.QueryRow(ctx, `SELECT `+receiptCols+` FROM workforce_decision_receipts
		WHERE tenant_id = $1 AND idempotency_key = $2`, tenantID, key), &r)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if r.ActionID != actionID || r.Kind != kind || (to != nil && r.ToState != *to) {
		return nil, domain.ErrIdempotencyReuse
	}
	var a domain.Action
	if err := scanAction(tx.QueryRow(ctx, `SELECT `+actionCols+` FROM workforce_actions WHERE tenant_id=$1 AND action_id=$2`, tenantID, actionID), &a); err != nil {
		return nil, err
	}
	return &domain.Result{Action: a, Receipt: r, Replayed: true}, nil
}

// RegisterAction adds an action to the register. Idempotent on
// (tenant, action_type, source_ref): a repeat returns the original unchanged.
func (s *PgStore) RegisterAction(ctx context.Context, a *domain.Action, m Meta) (created bool, err error) {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return false, err
	}
	a.TenantID = tenantID
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO workforce_actions (action_id, tenant_id, legal_entity_id, action_type, source_service,
				source_ref, employee_id, title, owner_role, assigned_to, due_at, timezone, action_state,
				privacy_class, evidence_refs, created_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,'OPEN',$13,'[]'::jsonb,$14)
			ON CONFLICT (tenant_id, action_type, source_ref) DO NOTHING`,
			a.ActionID, tenantID, a.LegalEntityID, string(a.ActionType), a.SourceService, a.SourceRef,
			a.EmployeeID, a.Title, a.OwnerRole, a.AssignedTo, a.DueAt, a.Timezone, string(a.PrivacyClass), m.Actor)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			created = false
			return scanAction(tx.QueryRow(ctx, `SELECT `+actionCols+` FROM workforce_actions
				WHERE tenant_id=$1 AND action_type=$2 AND source_ref=$3`, tenantID, string(a.ActionType), a.SourceRef), a)
		}
		created = true
		if err := scanAction(tx.QueryRow(ctx, `SELECT `+actionCols+` FROM workforce_actions WHERE tenant_id=$1 AND action_id=$2`, tenantID, a.ActionID), a); err != nil {
			return err
		}
		_, err = insertReceiptAndEvent(ctx, tx, *a, domain.ReceiptRegistered, nil, nil, nil, events.TypeRegistered, m)
		return err
	})
	return created, err
}

func (s *PgStore) GetAction(ctx context.Context, id string) (*domain.Action, error) {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return nil, err
	}
	var a domain.Action
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return scanAction(tx.QueryRow(ctx, `SELECT `+actionCols+` FROM workforce_actions WHERE tenant_id=$1 AND action_id=$2`, tenantID, id), &a)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// ListFilter selects a page of the register. EntityID is required: the list is
// always scoped to one authorised entity.
type ListFilter struct {
	EntityID  string
	Type      string
	State     string
	DueWindow string // "", "overdue", "due_soon", "no_due"
	Owner     string
	Cursor    string
	Limit     int
}

func encodeCursor(due time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(due.UTC().Format(time.RFC3339Nano) + "|" + id))
}

func decodeCursor(c string) (time.Time, string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, "", errors.New("invalid cursor")
	}
	parts := strings.SplitN(string(raw), "|", 2)
	if len(parts) != 2 {
		return time.Time{}, "", errors.New("invalid cursor")
	}
	t, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, "", errors.New("invalid cursor")
	}
	if _, err := uuid.Parse(parts[1]); err != nil {
		return time.Time{}, "", errors.New("invalid cursor")
	}
	return t, parts[1], nil
}

var ErrInvalidCursor = errors.New("invalid cursor")

// ListActions returns one keyset page (ordered by due date, undated last, then
// id), the next cursor, and the count of ALL rows matching the filter.
func (s *PgStore) ListActions(ctx context.Context, f ListFilter) ([]domain.Action, string, int, error) {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return nil, "", 0, err
	}
	where := []string{"tenant_id = $1", "legal_entity_id = $2"}
	args := []any{tenantID, f.EntityID}
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, strings.Replace(cond, "?", fmt.Sprintf("$%d", len(args)), 1))
	}
	if f.Type != "" {
		add("action_type = ?", f.Type)
	}
	if f.State != "" {
		add("action_state = ?", f.State)
	}
	if f.Owner != "" {
		add("owner_role = ?", f.Owner)
	}
	switch f.DueWindow {
	case "overdue":
		where = append(where, overdueExpr)
	case "due_soon":
		where = append(where, `(action_state NOT IN ('COMPLETED','CANCELLED') AND due_at IS NOT NULL AND NOT `+overdueExpr+
			` AND (due_at AT TIME ZONE timezone)::date <= ((now() AT TIME ZONE timezone)::date + 7))`)
	case "no_due":
		where = append(where, "due_at IS NULL")
	}
	countWhere := strings.Join(where, " AND ")
	countArgs := append([]any(nil), args...)

	if f.Cursor != "" {
		due, id, err := decodeCursor(f.Cursor)
		if err != nil {
			return nil, "", 0, ErrInvalidCursor
		}
		args = append(args, due, id)
		where = append(where, fmt.Sprintf("(%s, action_id) > ($%d, $%d::uuid)", dueKeyExpr, len(args)-1, len(args)))
	}
	limit := f.Limit
	if limit < 1 || limit > 100 {
		limit = 25
	}
	args = append(args, limit+1)

	var out []domain.Action
	var total int
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM workforce_actions WHERE `+countWhere, countArgs...).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+actionCols+`, `+dueKeyExpr+` FROM workforce_actions WHERE `+strings.Join(where, " AND ")+
			fmt.Sprintf(` ORDER BY %s, action_id LIMIT $%d`, dueKeyExpr, len(args)), args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a domain.Action
			var typ, state, privacy string
			var evidence []string
			var key time.Time
			if err := rows.Scan(&a.ActionID, &a.TenantID, &a.LegalEntityID, &typ, &a.SourceService, &a.SourceRef,
				&a.EmployeeID, &a.Title, &a.OwnerRole, &a.AssignedTo, &a.DueAt, &a.Timezone, &state, &privacy,
				&evidence, &a.SubmittedBy, &a.RowVersion, &a.CreatedBy, &a.CreatedAt, &a.UpdatedAt, &a.Overdue, &key); err != nil {
				return err
			}
			a.ActionType, a.State, a.PrivacyClass = domain.ActionType(typ), domain.State(state), domain.PrivacyClass(privacy)
			if evidence == nil {
				evidence = []string{}
			}
			a.EvidenceRefs = evidence
			out = append(out, a)
			_ = key
		}
		return rows.Err()
	})
	if err != nil {
		return nil, "", 0, err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[len(out)-1]
		key := time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
		if last.DueAt != nil {
			key = *last.DueAt
		}
		next = encodeCursor(key, last.ActionID)
	}
	return out, next, total, nil
}

// SummaryRow is one (entity, type, state) group.
type SummaryRow struct {
	LegalEntityID string `json:"legal_entity_id"`
	ActionType    string `json:"action_type"`
	State         string `json:"action_state"`
	Count         int    `json:"count"`
	Overdue       int    `json:"overdue"`
}

func (s *PgStore) Summary(ctx context.Context, entityIDs []string) ([]SummaryRow, error) {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return nil, err
	}
	var out []SummaryRow
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT legal_entity_id, action_type, action_state, count(*),
			       count(*) FILTER (WHERE `+overdueExpr+`)
			FROM workforce_actions
			WHERE tenant_id = $1 AND legal_entity_id = ANY($2)
			GROUP BY legal_entity_id, action_type, action_state
			ORDER BY legal_entity_id, action_type, action_state`, tenantID, entityIDs)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r SummaryRow
			if err := rows.Scan(&r.LegalEntityID, &r.ActionType, &r.State, &r.Count, &r.Overdue); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// Assign names who owns an action. Versioned and receipted like a transition;
// it does not change the business state.
func (s *PgStore) Assign(ctx context.Context, id string, req domain.AssignRequest, m Meta) (*domain.Result, error) {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return nil, err
	}
	var res *domain.Result
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		if replay, err := replayOf(ctx, tx, tenantID, m.IdempotencyKey, id, domain.ReceiptAssigned, nil); err != nil || replay != nil {
			res = replay
			return err
		}
		var a domain.Action
		if err := scanAction(tx.QueryRow(ctx, `SELECT `+actionCols+` FROM workforce_actions
			WHERE tenant_id=$1 AND action_id=$2 FOR UPDATE`, tenantID, id), &a); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrNotFound
			}
			return err
		}
		if a.State.Terminal() {
			return domain.ErrTerminal
		}
		if a.RowVersion != req.ExpectedVersion {
			return domain.ErrVersionConflict
		}
		if err := scanAction(tx.QueryRow(ctx, `UPDATE workforce_actions SET assigned_to=$3, row_version=row_version+1, updated_at=now()
			WHERE tenant_id=$1 AND action_id=$2 RETURNING `+actionCols, tenantID, id, req.AssignedTo), &a); err != nil {
			return err
		}
		var reason *string
		if r := strings.TrimSpace(req.Reason); r != "" {
			reason = &r
		}
		from := a.State
		rc, err := insertReceiptAndEvent(ctx, tx, a, domain.ReceiptAssigned, &from, reason, nil, events.TypeAssigned, m)
		if err != nil {
			return err
		}
		res = &domain.Result{Action: a, Receipt: rc}
		return nil
	})
	return res, err
}

// Transition applies a guarded state change atomically with its receipt and
// outbox event. The row is locked, the version checked, the guards evaluated on
// the locked row, and only then is anything written.
func (s *PgStore) Transition(ctx context.Context, id string, req domain.TransitionRequest, m Meta) (*domain.Result, error) {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return nil, err
	}
	var res *domain.Result
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		next := req.NextState
		if replay, err := replayOf(ctx, tx, tenantID, m.IdempotencyKey, id, domain.ReceiptTransition, &next); err != nil || replay != nil {
			res = replay
			return err
		}
		var a domain.Action
		if err := scanAction(tx.QueryRow(ctx, `SELECT `+actionCols+` FROM workforce_actions
			WHERE tenant_id=$1 AND action_id=$2 FOR UPDATE`, tenantID, id), &a); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrNotFound
			}
			return err
		}
		if a.RowVersion != req.ExpectedVersion {
			return domain.ErrVersionConflict
		}
		evidence, err := domain.Guard(a, m.Actor, req)
		if err != nil {
			return err
		}
		from := a.State
		submittedBy := a.SubmittedBy
		switch {
		case req.NextState == domain.StateWaitingReview:
			actor := m.Actor
			submittedBy = &actor
		case from == domain.StateWaitingReview && req.NextState == domain.StateInProgress:
			submittedBy = nil // changes requested: the next submission is judged afresh
		}
		if err := scanAction(tx.QueryRow(ctx, `
			UPDATE workforce_actions SET action_state=$3, evidence_refs=$4::jsonb, submitted_by=$5,
				row_version=row_version+1, updated_at=now()
			WHERE tenant_id=$1 AND action_id=$2 RETURNING `+actionCols,
			tenantID, id, string(req.NextState), mustJSON(evidence), submittedBy), &a); err != nil {
			return err
		}
		var reason, evRef *string
		if r := strings.TrimSpace(req.Reason); r != "" {
			reason = &r
		}
		if e := strings.TrimSpace(req.EvidenceRef); e != "" {
			evRef = &e
		}
		rc, err := insertReceiptAndEvent(ctx, tx, a, domain.ReceiptTransition, &from, reason, evRef, events.TypeTransitioned, m)
		if err != nil {
			return err
		}
		res = &domain.Result{Action: a, Receipt: rc}
		return nil
	})
	return res, err
}

// ListReceipts returns the append-only trail for an action after a sequence
// number.
func (s *PgStore) ListReceipts(ctx context.Context, actionID string, afterSeq int64, limit int) ([]domain.Receipt, int64, error) {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return nil, 0, err
	}
	if limit < 1 || limit > 200 {
		limit = 50
	}
	var out []domain.Receipt
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+receiptCols+` FROM workforce_decision_receipts
			WHERE tenant_id=$1 AND action_id=$2 AND seq > $3 ORDER BY seq LIMIT $4`, tenantID, actionID, afterSeq, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r domain.Receipt
			if err := scanReceipt(rows, &r); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, 0, err
	}
	var next int64
	if len(out) > limit {
		out = out[:limit]
		next = out[len(out)-1].Seq
	}
	return out, next, nil
}

// OutboxRecord is one unpublished event.
type OutboxRecord struct {
	OutboxID  int64
	EventType string
	Key       string
	Body      []byte
}

// ClaimOutbox locks a batch of unpublished events, hands it to fn, and marks it
// published only if fn succeeds. On failure the attempt is recorded and the
// rows stay for the next drain.
func (s *PgStore) ClaimOutbox(ctx context.Context, limit int, fn func([]OutboxRecord) error) error {
	return s.withRelay(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT outbox_id, event_type, object_id::text, payload::text
			FROM workforce_console_outbox
			WHERE published_at IS NULL
			ORDER BY created_at, outbox_id
			LIMIT $1
			FOR UPDATE SKIP LOCKED`, limit)
		if err != nil {
			return fmt.Errorf("claim outbox: %w", err)
		}
		var claimed []OutboxRecord
		for rows.Next() {
			var r OutboxRecord
			var body string
			if err := rows.Scan(&r.OutboxID, &r.EventType, &r.Key, &body); err != nil {
				rows.Close()
				return fmt.Errorf("scan outbox row: %w", err)
			}
			r.Body = []byte(body)
			claimed = append(claimed, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("read outbox rows: %w", err)
		}
		if len(claimed) == 0 {
			return nil
		}
		ids := make([]int64, 0, len(claimed))
		for _, r := range claimed {
			ids = append(ids, r.OutboxID)
		}
		if err := fn(claimed); err != nil {
			if _, uerr := tx.Exec(ctx, `UPDATE workforce_console_outbox SET attempts = attempts + 1, last_error = $2
				WHERE outbox_id = ANY($1)`, ids, err.Error()); uerr != nil {
				return fmt.Errorf("record publish failure: %w (original: %v)", uerr, err)
			}
			if cerr := tx.Commit(ctx); cerr != nil {
				return fmt.Errorf("commit publish failure: %w (original: %v)", cerr, err)
			}
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE workforce_console_outbox SET published_at = now() WHERE outbox_id = ANY($1)`, ids); err != nil {
			return fmt.Errorf("mark published: %w", err)
		}
		return nil
	})
}
