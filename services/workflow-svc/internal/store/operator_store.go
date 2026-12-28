// Operator repair (WF-S24) and emergency approval (WF-S25), 28 Dec 2026.
//
// 000026 added both tables and store code that no route reached. That code
// could not have worked: the emergency approval read a nil pointer before its
// insert and wrote a column the table did not have; operator actions put their
// cursor after ORDER BY, approved actions in any state (twice, or after a
// rejection), and executed FORCE_ESCALATE / FORCE_EXPIRE as bare UPDATEs with
// no transition, event, notice or ledger record. It is replaced here:
//
//   - Every command runs in one transaction under the caller's tenant (FORCE
//     RLS) and is idempotent on its Idempotency-Key (same body replays,
//     another body is ErrIdempotencyMismatch).
//   - Low-risk kinds execute when asked; high-risk kinds wait for a second
//     person, and the requester can never approve (store check + DB CHECK).
//   - Execution goes through the instance's own transition path
//     (transitionInstanceStatusTx), so a forced escalation or expiry leaves
//     the same transition, events, notices and ledger record as any other.
//   - An emergency approval decides the current stage through advanceTx (the
//     path every approval takes) and files a mandatory review work item in
//     the same transaction.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"zoiko.io/workflow-svc/internal/domain"
	"zoiko.io/workflow-svc/internal/outbox"
)

const operatorActionColumns = `
	operator_action_id, tenant_id, workflow_instance_id::text, outbox_event_id::text, kind::text, status::text,
	reason, scope, COALESCE(evidence_refs, '{}'::text[]), requested_by, requested_at,
	approved_by, approved_at, rejected_by, rejected_at, rejection_reason,
	executed_at, execution_result, created_at, updated_at, row_version`

func scanOperatorAction(row pgx.Row) (*domain.OperatorAction, error) {
	oa := &domain.OperatorAction{}
	var kind, status string
	if err := row.Scan(
		&oa.OperatorActionID, &oa.TenantID, &oa.WorkflowInstanceID, &oa.OutboxEventID, &kind, &status,
		&oa.Reason, &oa.Scope, &oa.EvidenceRefs, &oa.RequestedBy, &oa.RequestedAt,
		&oa.ApprovedBy, &oa.ApprovedAt, &oa.RejectedBy, &oa.RejectedAt, &oa.RejectionReason,
		&oa.ExecutedAt, &oa.ExecutionResult, &oa.CreatedAt, &oa.UpdatedAt, &oa.RowVersion,
	); err != nil {
		return nil, err
	}
	oa.Kind = domain.OperatorActionKind(kind)
	oa.Status = domain.OperatorActionStatus(status)
	oa.RequiresApproval = oa.Kind.HighRisk()
	if oa.EvidenceRefs == nil {
		oa.EvidenceRefs = []string{}
	}
	return oa, nil
}

// operatorEvent writes an operator_action.* event. An action on an instance
// carries the instance's legal entity; one on an outbox event is tenant-wide.
func operatorEvent(ctx context.Context, tx pgx.Tx, oa *domain.OperatorAction, eventType, actor, legalEntityID string, meta domain.CommandMeta, extra map[string]any) error {
	payload := map[string]any{
		"operator_action_id": oa.OperatorActionID,
		"kind":               oa.Kind,
		"status":             oa.Status,
		"reason":             oa.Reason,
		"requested_by":       oa.RequestedBy,
	}
	if oa.WorkflowInstanceID != nil {
		payload["workflow_instance_id"] = *oa.WorkflowInstanceID
	}
	if oa.OutboxEventID != nil {
		payload["outbox_event_id"] = *oa.OutboxEventID
	}
	for k, v := range extra {
		payload[k] = v
	}
	var corr *string
	if meta.CorrelationID != "" {
		c := meta.CorrelationID
		corr = &c
	}
	if err := outbox.Insert(ctx, tx, outbox.Event{AggregateType: "operator_action", AggregateID: oa.OperatorActionID,
		EventType: eventType, TenantID: oa.TenantID, LegalEntityID: legalEntityID, ActorID: &actor,
		CorrelationID: corr, Payload: payload}); err != nil {
		return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return nil
}

// CreateOperatorAction records an operator's request. A low-risk kind runs at
// once (EXECUTED); a high-risk kind stays PENDING for a second person. The
// boolean is true when the call recorded a new action (false: a replay).
func (s *PgStore) CreateOperatorAction(ctx context.Context, p domain.CreateOperatorActionParams) (*domain.OperatorAction, bool, error) {
	if !p.Kind.Valid() {
		return nil, false, domain.ErrInvalidField
	}
	tx, err := s.beginTenantTx(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID := tenantOf(ctx)

	if p.Meta.IdempotencyKey != "" {
		prior, scanErr := scanOperatorAction(tx.QueryRow(ctx, `SELECT `+operatorActionColumns+`
			FROM operator_actions WHERE tenant_id = $1 AND requested_by = $2 AND idempotency_key = $3`,
			tenantID, p.ActorPrincipalID, p.Meta.IdempotencyKey))
		switch {
		case scanErr == nil:
			var hash *string
			if err := tx.QueryRow(ctx, `SELECT request_hash FROM operator_actions WHERE operator_action_id = $1`, prior.OperatorActionID).Scan(&hash); err != nil {
				return nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
			}
			if hash != nil && p.Meta.RequestHash != "" && *hash != p.Meta.RequestHash {
				return nil, false, domain.ErrIdempotencyMismatch
			}
			return prior, false, nil
		case !errors.Is(scanErr, pgx.ErrNoRows):
			return nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, scanErr)
		}
	}

	// The target must exist in this tenant, and be in a state the kind can repair.
	legalEntityID := ""
	if p.Kind.TargetsOutboxEvent() {
		if p.OutboxEventID == nil {
			return nil, false, domain.ErrInvalidField
		}
		var aggType, aggID string
		var attempts int
		var published *time.Time
		var le *string
		err := tx.QueryRow(ctx, `SELECT aggregate_type, aggregate_id, publish_attempts, published_at, legal_entity_id::text
			FROM outbox_events WHERE outbox_event_id = $1`, *p.OutboxEventID).Scan(&aggType, &aggID, &attempts, &published, &le)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, false, domain.ErrOutboxEventNotParked
			}
			if errors.Is(mapPgError(err), domain.ErrInvalidIdentifier) {
				return nil, false, domain.ErrInvalidIdentifier
			}
			return nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
		}
		if published != nil || attempts < outbox.MaxPublishAttempts {
			return nil, false, domain.ErrOutboxEventNotParked
		}
		if aggType == "workflow_instance" && p.WorkflowInstanceID == nil {
			id := aggID
			p.WorkflowInstanceID = &id
		}
		if le != nil {
			legalEntityID = *le
		}
	} else {
		if p.WorkflowInstanceID == nil {
			return nil, false, domain.ErrInvalidField
		}
		p.OutboxEventID = nil
		inst, err := lockInstance(ctx, tx, *p.WorkflowInstanceID)
		if err != nil {
			return nil, false, err
		}
		if inst.WorkflowStatus != domain.WorkflowStatusPending && inst.WorkflowStatus != domain.WorkflowStatusEscalated {
			return nil, false, domain.ErrInvalidTransition
		}
		legalEntityID = inst.LegalEntityID
	}

	var idemKey, reqHash *string
	if p.Meta.IdempotencyKey != "" {
		k, h := p.Meta.IdempotencyKey, p.Meta.RequestHash
		idemKey, reqHash = &k, &h
	}
	evidence := p.EvidenceRefs
	if evidence == nil {
		evidence = []string{}
	}
	oa, err := scanOperatorAction(tx.QueryRow(ctx, `
		INSERT INTO operator_actions (operator_action_id, tenant_id, workflow_instance_id, outbox_event_id, kind, status,
			reason, scope, evidence_refs, requested_by, requested_at, idempotency_key, request_hash)
		VALUES (gen_random_uuid(), $1, $2::uuid, $3::uuid, $4::operator_action_kind, 'PENDING', $5, $6, $7, $8, NOW(), $9, $10)
		RETURNING `+operatorActionColumns,
		tenantID, p.WorkflowInstanceID, p.OutboxEventID, string(p.Kind), p.Reason, p.Scope, evidence, p.ActorPrincipalID, idemKey, reqHash))
	if err != nil {
		if errors.Is(mapPgError(err), domain.ErrInvalidIdentifier) {
			return nil, false, domain.ErrInvalidIdentifier
		}
		s.log.Error("pg CreateOperatorAction: insert failed", zap.Error(err))
		return nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if err := operatorEvent(ctx, tx, oa, "operator_action.created", p.ActorPrincipalID, legalEntityID, p.Meta, nil); err != nil {
		return nil, false, err
	}

	if !p.Kind.HighRisk() {
		oa, err = s.executeOperatorActionTx(ctx, tx, oa, p.ActorPrincipalID, nil, p.Authority, p.Meta, legalEntityID)
		if err != nil {
			return nil, false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return oa, true, nil
}

// GetOperatorAction reads one action under the caller's tenant.
func (s *PgStore) GetOperatorAction(ctx context.Context, operatorActionID string) (*domain.OperatorAction, error) {
	var oa *domain.OperatorAction
	err := s.withTenantTx(ctx, func(tx pgx.Tx, tenantID string) error {
		var scanErr error
		oa, scanErr = scanOperatorAction(tx.QueryRow(ctx,
			`SELECT `+operatorActionColumns+` FROM operator_actions WHERE operator_action_id = $1 AND tenant_id = $2`, operatorActionID, tenantID))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrOperatorActionNotFound
		}
		if errors.Is(mapPgError(err), domain.ErrInvalidIdentifier) {
			return nil, domain.ErrOperatorActionNotFound
		}
		if errors.Is(err, domain.ErrTenantMissing) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return oa, nil
}

// ListOperatorActions lists the tenant's actions, newest first, by keyset.
func (s *PgStore) ListOperatorActions(ctx context.Context, tenantID string, filter domain.ListOperatorActionsFilter) ([]*domain.OperatorAction, *domain.PaginationCursor, error) {
	query := `SELECT ` + operatorActionColumns + ` FROM operator_actions WHERE tenant_id = $1`
	args := []any{tenantID}
	add := func(clause string, v any) {
		args = append(args, v)
		query += fmt.Sprintf(" AND "+clause, len(args))
	}
	if filter.WorkflowInstanceID != nil {
		add("workflow_instance_id = $%d::uuid", *filter.WorkflowInstanceID)
	}
	if filter.Status != "" {
		add("status::text = $%d", string(filter.Status))
	}
	if filter.Kind != "" {
		add("kind::text = $%d", string(filter.Kind))
	}
	// The cursor is a WHERE condition; 000026's code appended it after
	// ORDER BY, so the second page was a syntax error.
	if filter.Cursor != nil {
		at, err := time.Parse(time.RFC3339Nano, filter.Cursor.StartedAt)
		if err != nil {
			return nil, nil, domain.ErrInvalidField
		}
		args = append(args, at, filter.Cursor.InstanceID)
		query += fmt.Sprintf(" AND (requested_at, operator_action_id) < ($%d, $%d::uuid)", len(args)-1, len(args))
	}
	limit := filter.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	args = append(args, limit+1)
	query += fmt.Sprintf(" ORDER BY requested_at DESC, operator_action_id DESC LIMIT $%d", len(args))

	var out []*domain.OperatorAction
	err := s.withTenantTx(ctx, func(tx pgx.Tx, _ string) error {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			oa, err := scanOperatorAction(rows)
			if err != nil {
				return err
			}
			out = append(out, oa)
		}
		return rows.Err()
	})
	if err != nil {
		if errors.Is(mapPgError(err), domain.ErrInvalidIdentifier) {
			return nil, nil, domain.ErrInvalidIdentifier
		}
		if errors.Is(err, domain.ErrTenantMissing) {
			return nil, nil, err
		}
		s.log.Error("pg ListOperatorActions failed", zap.Error(err))
		return nil, nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	var next *domain.PaginationCursor
	if len(out) > limit {
		last := out[limit-1]
		out = out[:limit]
		next = &domain.PaginationCursor{StartedAt: last.RequestedAt.UTC().Format(time.RFC3339Nano), InstanceID: last.OperatorActionID}
	}
	return out, next, nil
}

// lockOperatorAction re-reads an action FOR UPDATE under the tenant.
func lockOperatorAction(ctx context.Context, tx pgx.Tx, tenantID, id string) (*domain.OperatorAction, error) {
	oa, err := scanOperatorAction(tx.QueryRow(ctx,
		`SELECT `+operatorActionColumns+` FROM operator_actions WHERE operator_action_id = $1 AND tenant_id = $2 FOR UPDATE`, id, tenantID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(mapPgError(err), domain.ErrInvalidIdentifier) {
			return nil, domain.ErrOperatorActionNotFound
		}
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return oa, nil
}

func operatorLegalEntity(ctx context.Context, tx pgx.Tx, oa *domain.OperatorAction) (string, error) {
	var le *string
	var err error
	switch {
	case oa.WorkflowInstanceID != nil:
		err = tx.QueryRow(ctx, `SELECT legal_entity_id::text FROM workflow_instances WHERE workflow_instance_id = $1`, *oa.WorkflowInstanceID).Scan(&le)
	case oa.OutboxEventID != nil:
		err = tx.QueryRow(ctx, `SELECT legal_entity_id::text FROM outbox_events WHERE outbox_event_id = $1`, *oa.OutboxEventID).Scan(&le)
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if le == nil {
		return "", nil
	}
	return *le, nil
}

// ApproveOperatorAction is the second person's approval of a high-risk action:
// it executes the action in the same transaction. The requester is refused.
// Approving an action this person already approved replays it.
func (s *PgStore) ApproveOperatorAction(ctx context.Context, p domain.ApproveOperatorActionParams) (*domain.OperatorAction, bool, error) {
	tx, err := s.beginTenantTx(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	oa, err := lockOperatorAction(ctx, tx, tenantOf(ctx), p.OperatorActionID)
	if err != nil {
		return nil, false, err
	}
	if oa.RequestedBy == p.ActorPrincipalID {
		return nil, false, domain.ErrOperatorActionRequesterCannotApprove
	}
	if oa.Status != domain.OperatorActionStatusPending {
		if oa.Status == domain.OperatorActionStatusExecuted && oa.ApprovedBy != nil && *oa.ApprovedBy == p.ActorPrincipalID {
			return oa, false, nil
		}
		return nil, false, domain.ErrOperatorActionNotPending
	}
	legalEntityID, err := operatorLegalEntity(ctx, tx, oa)
	if err != nil {
		return nil, false, err
	}
	approver := p.ActorPrincipalID
	oa, err = s.executeOperatorActionTx(ctx, tx, oa, p.ActorPrincipalID, &approver, p.Authority, p.Meta, legalEntityID)
	if err != nil {
		return nil, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return oa, true, nil
}

// RejectOperatorAction turns a pending action down (or, by its requester,
// withdraws it). Nothing is executed.
func (s *PgStore) RejectOperatorAction(ctx context.Context, p domain.RejectOperatorActionParams) (*domain.OperatorAction, bool, error) {
	tx, err := s.beginTenantTx(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	oa, err := lockOperatorAction(ctx, tx, tenantOf(ctx), p.OperatorActionID)
	if err != nil {
		return nil, false, err
	}
	if oa.Status != domain.OperatorActionStatusPending {
		if oa.Status == domain.OperatorActionStatusRejected && oa.RejectedBy != nil && *oa.RejectedBy == p.ActorPrincipalID {
			return oa, false, nil
		}
		return nil, false, domain.ErrOperatorActionNotPending
	}
	oa, err = scanOperatorAction(tx.QueryRow(ctx, `
		UPDATE operator_actions
		SET status = 'REJECTED', rejected_by = $1, rejected_at = NOW(), rejection_reason = $2, row_version = row_version + 1
		WHERE operator_action_id = $3 AND row_version = $4
		RETURNING `+operatorActionColumns, p.ActorPrincipalID, p.Reason, oa.OperatorActionID, oa.RowVersion))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, domain.ErrConcurrencyConflict
		}
		return nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	legalEntityID, err := operatorLegalEntity(ctx, tx, oa)
	if err != nil {
		return nil, false, err
	}
	if err := operatorEvent(ctx, tx, oa, "operator_action.rejected", p.ActorPrincipalID, legalEntityID, p.Meta,
		map[string]any{"rejected_by": p.ActorPrincipalID, "rejection_reason": p.Reason}); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return oa, true, nil
}

// executeOperatorActionTx runs the repair and marks the action EXECUTED.
// approver is nil for a low-risk kind (no approval needed).
func (s *PgStore) executeOperatorActionTx(ctx context.Context, tx pgx.Tx, oa *domain.OperatorAction, actor string, approver *string,
	authority domain.ActionAuthority, meta domain.CommandMeta, legalEntityID string) (*domain.OperatorAction, error) {
	// The transition, notices and ledger record are the instance's; the
	// operator row carries the Idempotency-Key, so the transition records none.
	tmeta := meta
	tmeta.IdempotencyKey, tmeta.RequestHash = "", ""
	reasonText := fmt.Sprintf("operator action %s (%s): %s", oa.OperatorActionID, oa.Kind, oa.Reason)

	var result string
	var inst *domain.WorkflowInstance
	if oa.WorkflowInstanceID != nil {
		var err error
		if inst, err = lockInstance(ctx, tx, *oa.WorkflowInstanceID); err != nil {
			return nil, err
		}
	}
	open := inst != nil && (inst.WorkflowStatus == domain.WorkflowStatusPending || inst.WorkflowStatus == domain.WorkflowStatusEscalated)
	ledger := func(action string, evaluation map[string]any) error {
		if inst == nil {
			return nil
		}
		evaluation["operator_action_id"] = oa.OperatorActionID
		evaluation["kind"] = string(oa.Kind)
		evaluation["reason"] = oa.Reason
		evaluation["requested_by"] = oa.RequestedBy
		if approver != nil {
			evaluation["approved_by"] = *approver
		}
		return writeLedgerTx(ctx, tx, inst, actor, action, "EXECUTED", nil, authority, tmeta, evaluation)
	}

	switch oa.Kind {
	case domain.OperatorActionRetryTimer:
		if !open {
			return nil, domain.ErrInvalidTransition
		}
		// The sweeper picks an instance up when next_action_at is due: due now.
		if _, err := tx.Exec(ctx, `UPDATE workflow_instances SET next_action_at = NOW(), row_version = row_version + 1, updated_at = NOW()
			WHERE workflow_instance_id = $1`, inst.WorkflowInstanceID); err != nil {
			return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
		}
		result = "timer re-armed: the next sweep re-evaluates this workflow"
		if err := ledger("WORKFLOW_OPERATOR_RETRY_TIMER", map[string]any{}); err != nil {
			return nil, err
		}
	case domain.OperatorActionRecomputeNextAction:
		if !open {
			return nil, domain.ErrInvalidTransition
		}
		var next *time.Time
		if err := tx.QueryRow(ctx, `
			UPDATE workflow_instances wi
			SET next_action_at = (SELECT ws.due_at FROM workflow_stages ws
			                      WHERE ws.workflow_instance_id = wi.workflow_instance_id AND ws.stage_order = wi.current_stage),
			    row_version = row_version + 1, updated_at = NOW()
			WHERE wi.workflow_instance_id = $1
			RETURNING next_action_at`, inst.WorkflowInstanceID).Scan(&next); err != nil {
			return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
		}
		if next != nil {
			result = "next action recomputed from the current stage deadline: " + next.UTC().Format(time.RFC3339)
		} else {
			result = "the current stage has no deadline: no next action is scheduled"
		}
		if err := ledger("WORKFLOW_OPERATOR_RECOMPUTE_NEXT_ACTION", map[string]any{"next_action_at": next}); err != nil {
			return nil, err
		}
	case domain.OperatorActionForceEscalate, domain.OperatorActionForceExpire:
		if inst == nil {
			return nil, domain.ErrInvalidField
		}
		to := domain.WorkflowStatusEscalated
		if oa.Kind == domain.OperatorActionForceExpire {
			to = domain.WorkflowStatusExpired
		}
		if inst.WorkflowStatus == to {
			result = "already " + to
			break
		}
		if !open || (to == domain.WorkflowStatusEscalated && inst.WorkflowStatus != domain.WorkflowStatusPending) {
			return nil, domain.ErrInvalidTransition
		}
		stage := inst.CurrentStage
		if to == domain.WorkflowStatusExpired {
			stage = 0
		}
		if _, err := s.transitionInstanceStatusTx(ctx, tx, inst, to, actor, stage, domain.LifecycleCommand{
			Rationale: &reasonText, ReasonCode: "OPERATOR_" + string(oa.Kind), Authority: authority, Meta: tmeta,
		}); err != nil {
			return nil, err
		}
		result = "workflow " + inst.WorkflowStatus + " -> " + to
	case domain.OperatorActionRequeueParkedEvent:
		if oa.OutboxEventID == nil {
			return nil, domain.ErrInvalidField
		}
		tag, err := tx.Exec(ctx, `UPDATE outbox_events SET publish_attempts = 0, next_attempt_at = NOW()
			WHERE outbox_event_id = $1 AND published_at IS NULL AND publish_attempts >= $2`, *oa.OutboxEventID, outbox.MaxPublishAttempts)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
		}
		if tag.RowsAffected() == 0 {
			return nil, domain.ErrOutboxEventNotParked
		}
		result = "outbox event re-queued: the relay delivers it on its next poll"
		if err := ledger("WORKFLOW_OPERATOR_REQUEUE_PARKED_EVENT", map[string]any{"outbox_event_id": *oa.OutboxEventID}); err != nil {
			return nil, err
		}
	case domain.OperatorActionReleaseClaim:
		if inst == nil {
			return nil, domain.ErrInvalidField
		}
		rows, err := tx.Query(ctx, `
			WITH claimed AS (
				SELECT work_item_id, assignee_principal_id FROM work_items
				WHERE workflow_instance_id = $1 AND state = 'CLAIMED' FOR UPDATE
			)
			UPDATE work_items w SET state = 'UNASSIGNED', assignee_principal_id = NULL, updated_at = NOW(), row_version = w.row_version + 1
			FROM claimed WHERE w.work_item_id = claimed.work_item_id
			RETURNING w.work_item_id::text, claimed.assignee_principal_id`,
			inst.WorkflowInstanceID)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
		}
		type released struct{ id, prev string }
		var items []released
		for rows.Next() {
			var r released
			var prev *string
			if err := rows.Scan(&r.id, &prev); err != nil {
				rows.Close()
				return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
			}
			if prev != nil {
				r.prev = *prev
			}
			items = append(items, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
		}
		if len(items) == 0 {
			return nil, domain.ErrInvalidTransition
		}
		ids := make([]string, 0, len(items))
		for _, it := range items {
			ids = append(ids, it.id)
			var prev *string
			if it.prev != "" {
				p := it.prev
				prev = &p
			}
			if _, err := tx.Exec(ctx, `INSERT INTO work_item_assignments (work_item_assignment_id, tenant_id, work_item_id, previous_assignee_id, new_assignee_id, actor_principal_id, assigned_at)
				VALUES (gen_random_uuid(), $1, $2, $3, NULL, $4, NOW())`, oa.TenantID, it.id, prev, actor); err != nil {
				return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
			}
		}
		result = fmt.Sprintf("%d claimed work item(s) released to their queue", len(items))
		if err := ledger("WORKFLOW_OPERATOR_RELEASE_CLAIM", map[string]any{"work_item_ids": ids}); err != nil {
			return nil, err
		}
	default:
		return nil, domain.ErrInvalidField
	}

	updated, err := scanOperatorAction(tx.QueryRow(ctx, `
		UPDATE operator_actions
		SET status = 'EXECUTED', approved_by = $1, approved_at = CASE WHEN $1::text IS NULL THEN NULL ELSE NOW() END,
		    executed_at = NOW(), execution_result = $2, row_version = row_version + 1
		WHERE operator_action_id = $3 AND row_version = $4
		RETURNING `+operatorActionColumns, approver, result, oa.OperatorActionID, oa.RowVersion))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrConcurrencyConflict
		}
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	extra := map[string]any{"execution_result": result, "executed_by": actor}
	if approver != nil {
		extra["approved_by"] = *approver
	}
	if err := operatorEvent(ctx, tx, updated, "operator_action.executed", actor, legalEntityID, meta, extra); err != nil {
		return nil, err
	}
	return updated, nil
}

// ListParkedOutboxEvents lists the tenant's outbox rows whose delivery gave up.
func (s *PgStore) ListParkedOutboxEvents(ctx context.Context, limit int) ([]*domain.ParkedOutboxEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var out []*domain.ParkedOutboxEvent
	err := s.withTenantTx(ctx, func(tx pgx.Tx, tenantID string) error {
		rows, err := tx.Query(ctx, `
			SELECT outbox_event_id::text, destination, aggregate_type, aggregate_id, event_type, legal_entity_id::text,
			       publish_attempts, last_error, created_at
			FROM outbox_events
			WHERE tenant_id = $1 AND published_at IS NULL AND publish_attempts >= $2
			ORDER BY created_at DESC LIMIT $3`, tenantID, outbox.MaxPublishAttempts, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			e := &domain.ParkedOutboxEvent{}
			if err := rows.Scan(&e.OutboxEventID, &e.Destination, &e.AggregateType, &e.AggregateID, &e.EventType, &e.LegalEntityID,
				&e.PublishAttempts, &e.LastError, &e.CreatedAt); err != nil {
				return err
			}
			out = append(out, e)
		}
		return rows.Err()
	})
	if err != nil {
		if errors.Is(err, domain.ErrTenantMissing) {
			return nil, err
		}
		s.log.Error("pg ListParkedOutboxEvents failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}

// =============================================================================
// Emergency approval
// =============================================================================

const emergencyApprovalColumns = `
	emergency_approval_id, tenant_id, legal_entity_id, workflow_instance_id, stage_order, review_cycle,
	break_glass_session_id, window_start, window_end, reason_code, incident_ref, scope, max_impact,
	conditions::text[], approved_by, approved_at, review_work_item_id::text, created_at, updated_at, row_version`

func scanEmergencyApproval(row pgx.Row) (*domain.EmergencyApproval, error) {
	ea := &domain.EmergencyApproval{}
	var conditions []string
	if err := row.Scan(&ea.EmergencyApprovalID, &ea.TenantID, &ea.LegalEntityID, &ea.WorkflowInstanceID, &ea.StageOrder, &ea.ReviewCycle,
		&ea.BreakGlassSessionID, &ea.WindowStart, &ea.WindowEnd, &ea.ReasonCode, &ea.IncidentRef, &ea.Scope, &ea.MaxImpact,
		&conditions, &ea.ApprovedBy, &ea.ApprovedAt, &ea.ReviewWorkItemID, &ea.CreatedAt, &ea.UpdatedAt, &ea.RowVersion); err != nil {
		return nil, err
	}
	ea.Conditions = make([]domain.EmergencyCondition, len(conditions))
	for i, c := range conditions {
		ea.Conditions[i] = domain.EmergencyCondition(c)
	}
	return ea, nil
}

// emergencyReviewSchema is the completion form of the post-action review.
var emergencyReviewSchema = map[string]any{
	"type":     "object",
	"required": []string{"review_outcome", "notes"},
	"properties": map[string]any{
		"review_outcome": map[string]any{"type": "string", "enum": []string{"UPHELD", "REMEDIATION_REQUIRED"}},
		"notes":          map[string]any{"type": "string"},
	},
}

// CreateEmergencyApproval decides the current stage of an open workflow under
// a break-glass session the handler has verified with authorization-svc.
// It returns the approval and the instance after the decision; the boolean is
// false for a replay.
func (s *PgStore) CreateEmergencyApproval(ctx context.Context, p domain.CreateEmergencyApprovalParams) (*domain.EmergencyApproval, *domain.WorkflowInstance, bool, error) {
	tx, err := s.beginTenantTx(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	cur, err := lockInstance(ctx, tx, p.WorkflowInstanceID)
	if err != nil {
		return nil, nil, false, err
	}
	if replay, err := replayedCommand(ctx, tx, cur.WorkflowInstanceID, p.Meta); err != nil || replay {
		if err != nil {
			return nil, nil, false, err
		}
		ea, err := scanEmergencyApproval(tx.QueryRow(ctx, `SELECT `+emergencyApprovalColumns+` FROM emergency_approvals
			WHERE workflow_instance_id = $1 AND approved_by = $2 ORDER BY approved_at DESC LIMIT 1`, cur.WorkflowInstanceID, p.ActorPrincipalID))
		if err != nil {
			return nil, nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
		}
		return ea, cur, false, nil
	}
	if cur.WorkflowStatus != domain.WorkflowStatusPending && cur.WorkflowStatus != domain.WorkflowStatusEscalated {
		return nil, nil, false, domain.ErrInvalidTransition
	}
	if cur.InitiatedBy == p.ActorPrincipalID {
		return nil, nil, false, domain.ErrSelfApprovalNotAllowed
	}
	// Only a definition can allow an emergency (maker-checker published), and
	// only for the conditions it names. An inline workflow has no such rule.
	if cur.WorkflowDefinitionID == "" {
		return nil, nil, false, domain.ErrEmergencyNotAllowed
	}
	var allowed bool
	var allowedConditions []string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(emergency_allowed, false), COALESCE(emergency_conditions::text[], '{}')
		FROM workflow_definitions WHERE workflow_definition_id = $1`, cur.WorkflowDefinitionID).Scan(&allowed, &allowedConditions); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, false, domain.ErrEmergencyNotAllowed
		}
		return nil, nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if !allowed || len(p.Conditions) == 0 {
		return nil, nil, false, domain.ErrEmergencyNotAllowed
	}
	requested := map[domain.EmergencyCondition]bool{}
	for _, c := range p.Conditions {
		ok := false
		for _, a := range allowedConditions {
			if a == string(c) {
				ok = true
			}
		}
		if !ok {
			return nil, nil, false, domain.ErrEmergencyNotAllowed
		}
		requested[c] = true
	}

	st, err := scanStage(tx.QueryRow(ctx, `SELECT `+stageColumns+` FROM workflow_stages WHERE workflow_instance_id = $1 AND stage_order = $2 FOR UPDATE`,
		cur.WorkflowInstanceID, cur.CurrentStage))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, false, domain.ErrNoCurrentStage
		}
		return nil, nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if st.StageStatus != "PENDING" {
		return nil, nil, false, domain.ErrInvalidTransition
	}
	// What the emergency bypasses must be true of this stage: a QUORUM stage
	// is decided for its pool only under QUORUM; deciding in place of the
	// stage's own approver needs TIMING (the stage is overdue or escalated).
	// With nothing to bypass the stage is decided the normal way.
	now := time.Now().UTC()
	timingApplies := cur.WorkflowStatus == domain.WorkflowStatusEscalated || (st.DueAt != nil && st.DueAt.Before(now))
	quorumApplies := st.StageType == domain.StageTypeQuorum
	if quorumApplies && !requested[domain.EmergencyConditionQuorum] {
		return nil, nil, false, domain.ErrEmergencyNotAllowed
	}
	if !quorumApplies && !(timingApplies && requested[domain.EmergencyConditionTiming]) {
		return nil, nil, false, domain.ErrEmergencyNotAllowed
	}
	var alreadyDecided bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_stages WHERE workflow_instance_id = $1 AND stage_order <> $2 AND acted_by = $3 AND stage_status IN ('APPROVED','REJECTED'))`,
		cur.WorkflowInstanceID, st.StageOrder, p.ActorPrincipalID).Scan(&alreadyDecided); err != nil {
		return nil, nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if alreadyDecided {
		return nil, nil, false, domain.ErrAlreadyDecided
	}

	rationale := fmt.Sprintf("emergency approval under break-glass session %s (%s): %s", p.BreakGlassSessionID, p.ReasonCode, p.Rationale)
	updatedStage, err := scanStage(tx.QueryRow(ctx, `
		UPDATE workflow_stages
		SET stage_status = 'APPROVED', acted_at = NOW(), rationale = $1, acted_by = $2, row_version = row_version + 1, updated_at = NOW()
		WHERE workflow_stage_id = $3 AND row_version = $4
		RETURNING `+stageColumns, rationale, p.ActorPrincipalID, st.WorkflowStageID, st.RowVersion))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, false, domain.ErrConcurrencyConflict
		}
		return nil, nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	conditions := make([]string, 0, len(requested))
	for _, c := range p.Conditions {
		conditions = append(conditions, string(c))
	}
	updated, err := s.advanceTx(ctx, tx, decisionOutcome{
		before: cur, stage: updatedStage, decision: "APPROVED", actor: p.ActorPrincipalID,
		rationale: &rationale, authority: p.Authority, meta: p.Meta, actedAs: "emergency_break_glass",
		synthetic: rationale,
		quorum:    map[string]any{"emergency_conditions": conditions, "break_glass_session_id": p.BreakGlassSessionID},
	})
	if err != nil {
		return nil, nil, false, err
	}

	// The post-action review: mandatory, open to the queue, never completable
	// by the person who made the emergency approval (SatisfyWorkItem).
	schema, _ := json.Marshal(emergencyReviewSchema)
	var reviewID string
	reviewDue := now.Add(72 * time.Hour)
	if err := tx.QueryRow(ctx, `
		INSERT INTO work_items (work_item_id, tenant_id, legal_entity_id, workflow_instance_id, item_type, queue, state, mandatory,
			completion_schema, due_at, created_at, updated_at, row_version)
		VALUES (gen_random_uuid(), $1, $2, $3, $4, 'EMERGENCY_REVIEW', 'UNASSIGNED', true, $5, $6, NOW(), NOW(), 1)
		RETURNING work_item_id::text`, cur.TenantID, cur.LegalEntityID, cur.WorkflowInstanceID, domain.EmergencyReviewItemType, schema, reviewDue).Scan(&reviewID); err != nil {
		return nil, nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	corr := corrOf(cur, p.Meta)
	if err := outbox.Insert(ctx, tx, outbox.Event{AggregateType: "work_item", AggregateID: reviewID, EventType: "work_item.created",
		TenantID: cur.TenantID, LegalEntityID: cur.LegalEntityID, ActorID: &p.ActorPrincipalID, CorrelationID: corr,
		Payload: map[string]any{"work_item_id": reviewID, "item_type": domain.EmergencyReviewItemType, "mandatory": true,
			"workflow_instance_id": cur.WorkflowInstanceID}}); err != nil {
		return nil, nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}

	stageOrder, cycle := st.StageOrder, cur.ReviewCycle
	ea, err := scanEmergencyApproval(tx.QueryRow(ctx, `
		INSERT INTO emergency_approvals (emergency_approval_id, tenant_id, legal_entity_id, workflow_instance_id, stage_order, review_cycle,
			break_glass_session_id, window_start, window_end, reason_code, incident_ref, scope, max_impact, conditions,
			approved_by, approved_at, review_work_item_id)
		VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6, $7, $7, $8, $9, $10, $11, $12::text[]::emergency_condition[], $13, $7, $14)
		RETURNING `+emergencyApprovalColumns,
		cur.TenantID, cur.LegalEntityID, cur.WorkflowInstanceID, stageOrder, cycle, p.BreakGlassSessionID, now,
		p.ReasonCode, p.IncidentRef, p.Scope, p.MaxImpact, conditions, p.ActorPrincipalID, reviewID))
	if err != nil {
		s.log.Error("pg CreateEmergencyApproval: insert failed", zap.Error(err))
		return nil, nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if err := outbox.Insert(ctx, tx, outbox.Event{AggregateType: "workflow_instance", AggregateID: cur.WorkflowInstanceID,
		EventType: "workflow.emergency_approved", TenantID: cur.TenantID, LegalEntityID: cur.LegalEntityID,
		ActorID: &p.ActorPrincipalID, CorrelationID: corr, Headers: eventHeaders(updated, nil, p.Authority, p.Meta),
		Payload: map[string]any{"emergency_approval_id": ea.EmergencyApprovalID, "workflow_instance_id": cur.WorkflowInstanceID,
			"stage_order": stageOrder, "review_cycle": cycle, "break_glass_session_id": p.BreakGlassSessionID,
			"reason_code": p.ReasonCode, "incident_ref": p.IncidentRef, "conditions": conditions,
			"approved_by": p.ActorPrincipalID, "review_work_item_id": reviewID, "resulting_status": updated.WorkflowStatus}}); err != nil {
		return nil, nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return ea, updated, true, nil
}

// GetEmergencyApproval reads one emergency approval under the caller's tenant.
func (s *PgStore) GetEmergencyApproval(ctx context.Context, id string) (*domain.EmergencyApproval, error) {
	var ea *domain.EmergencyApproval
	err := s.withTenantTx(ctx, func(tx pgx.Tx, tenantID string) error {
		var scanErr error
		ea, scanErr = scanEmergencyApproval(tx.QueryRow(ctx,
			`SELECT `+emergencyApprovalColumns+` FROM emergency_approvals WHERE emergency_approval_id = $1 AND tenant_id = $2`, id, tenantID))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(mapPgError(err), domain.ErrInvalidIdentifier) {
			return nil, domain.ErrEmergencyApprovalNotFound
		}
		if errors.Is(err, domain.ErrTenantMissing) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return ea, nil
}

// ListEmergencyApprovals lists the tenant's emergency approvals, newest first.
func (s *PgStore) ListEmergencyApprovals(ctx context.Context, tenantID string, filter domain.ListEmergencyApprovalsFilter) ([]*domain.EmergencyApproval, *domain.PaginationCursor, error) {
	query := `SELECT ` + emergencyApprovalColumns + ` FROM emergency_approvals WHERE tenant_id = $1`
	args := []any{tenantID}
	if filter.WorkflowInstanceID != nil {
		args = append(args, *filter.WorkflowInstanceID)
		query += fmt.Sprintf(" AND workflow_instance_id = $%d::uuid", len(args))
	}
	if filter.BreakGlassSessionID != nil {
		args = append(args, *filter.BreakGlassSessionID)
		query += fmt.Sprintf(" AND break_glass_session_id = $%d::uuid", len(args))
	}
	if filter.Cursor != nil {
		at, err := time.Parse(time.RFC3339Nano, filter.Cursor.StartedAt)
		if err != nil {
			return nil, nil, domain.ErrInvalidField
		}
		args = append(args, at, filter.Cursor.InstanceID)
		query += fmt.Sprintf(" AND (approved_at, emergency_approval_id) < ($%d, $%d::uuid)", len(args)-1, len(args))
	}
	limit := filter.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	args = append(args, limit+1)
	query += fmt.Sprintf(" ORDER BY approved_at DESC, emergency_approval_id DESC LIMIT $%d", len(args))

	var out []*domain.EmergencyApproval
	err := s.withTenantTx(ctx, func(tx pgx.Tx, _ string) error {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			ea, err := scanEmergencyApproval(rows)
			if err != nil {
				return err
			}
			out = append(out, ea)
		}
		return rows.Err()
	})
	if err != nil {
		if errors.Is(mapPgError(err), domain.ErrInvalidIdentifier) {
			return nil, nil, domain.ErrInvalidIdentifier
		}
		if errors.Is(err, domain.ErrTenantMissing) {
			return nil, nil, err
		}
		s.log.Error("pg ListEmergencyApprovals failed", zap.Error(err))
		return nil, nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	var next *domain.PaginationCursor
	if len(out) > limit {
		last := out[limit-1]
		out = out[:limit]
		next = &domain.PaginationCursor{StartedAt: last.ApprovedAt.UTC().Format(time.RFC3339Nano), InstanceID: last.EmergencyApprovalID}
	}
	return out, next, nil
}

// emergencyApproverOf names who made the emergency approval a review work
// item belongs to ("" when the item is not an emergency review).
func emergencyApproverOf(ctx context.Context, tx pgx.Tx, workItemID string) (string, error) {
	var who string
	err := tx.QueryRow(ctx, `SELECT approved_by FROM emergency_approvals WHERE review_work_item_id = $1`, workItemID).Scan(&who)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return who, nil
}
