package store

// My Work (ZS-MW-TA-001, Tasks & Approvals): one caller's own workflows.
//
// The tenant-wide lists (GET /v1/workflows, /pending) need WORKFLOW_READ at
// platform scope, so an ordinary approver could not list the decisions that
// wait on them. These reads choose rows by the caller's part in them — the
// approver the current stage waits on, the initiator, a past decider — so they
// need no tenant-wide grant and can never return someone else's work. Every
// read runs under the caller's tenant (withRLS, FORCE RLS on all four tables)
// and also names the tenant explicitly, so a call with no tenant matches
// nothing.

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"zoiko.io/workflow-svc/internal/domain"
)

// myWorkInstanceColumns is instanceColumns qualified with the alias i, so the
// EXISTS sub-queries below can name stage and transition columns freely.
var myWorkInstanceColumns = qualify("i", instanceColumns)

// qualify prefixes each column of a comma-separated list with alias.
func qualify(alias, columns string) string {
	parts := strings.Split(columns, ",")
	for n, p := range parts {
		parts[n] = alias + "." + strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}

// The transitions a decider makes on someone else's workflow: a stage
// decision or quorum vote (PENDING → PENDING / APPROVED / REJECTED), a
// request for changes (PENDING → PENDING), an escalation (→ ESCALATED), and a
// decision taken while escalated. Creating, cancelling, invalidating and
// expiring are not decisions.
const deciderTransition = `t.from_state IN ('PENDING','ESCALATED') AND t.to_state IN ('PENDING','APPROVED','REJECTED','ESCALATED')`

const transitionColumns = `t.workflow_transition_id, t.workflow_instance_id, t.from_state, t.to_state, t.acted_by, t.rationale, t.correlation_id,
	t.causation_id, t.acted_at, t.stage_order, t.review_cycle, t.access_decision_id, t.authority_basis, t.delegation_id,
	t.workflow_definition_version, t.decision_id::text`

func scanTransition(row pgx.Row) (*domain.WorkflowTransition, error) {
	t := &domain.WorkflowTransition{}
	err := row.Scan(&t.WorkflowTransitionID, &t.WorkflowInstanceID, &t.FromState, &t.ToState, &t.ActedBy, &t.Rationale,
		&t.CorrelationID, &t.CausationID, &t.ActedAt, &t.StageOrder, &t.ReviewCycle, &t.AccessDecisionID, &t.AuthorityBasis,
		&t.DelegationID, &t.WorkflowDefinitionVersion, &t.DecisionID)
	return t, err
}

// ListMyWork returns the caller's workflows for one view, newest first:
//
//   - decide: open workflows the caller did not start whose current stage
//     waits on them — the escalation owner of an escalated workflow that has
//     one, otherwise the stage's named approver or a member of its quorum
//     pool who has not voted in this review cycle (votes are kept per cycle,
//     so a reopened workflow waits on its voters again). The same rule the
//     console's waitsOn uses.
//     Stages routed to a role are left out: whether the caller holds the role
//     is authorization-svc's call at decision time.
//   - requested: workflows the caller started.
//   - decided: workflows the caller did not start and made a decision on.
func (s *PgStore) ListMyWork(ctx context.Context, params domain.ListMyWorkParams) ([]*domain.MyWorkItem, error) {
	limit := params.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 200 {
		limit = 200
	}
	if params.TenantID == "" || params.PrincipalID == "" {
		return nil, domain.ErrTenantMissing
	}

	var where string
	switch params.View {
	case domain.MyWorkDecide:
		where = `i.workflow_status IN ('PENDING','ESCALATED')
		  AND i.initiated_by <> $2
		  AND (
		    (i.workflow_status = 'ESCALATED' AND COALESCE(i.escalation_target, '') <> '' AND i.escalation_target = $2)
		    OR (
		      NOT (i.workflow_status = 'ESCALATED' AND COALESCE(i.escalation_target, '') <> '')
		      AND EXISTS (
		        SELECT 1 FROM workflow_stages st
		         WHERE st.workflow_instance_id = i.workflow_instance_id
		           AND st.stage_order = i.current_stage
		           AND st.stage_status = 'PENDING'
		           AND (
		             st.approver_principal_id = $2
		             OR (
		               EXISTS (SELECT 1 FROM workflow_stage_quorum_approvers q
		                        WHERE q.workflow_stage_id = st.workflow_stage_id AND q.approver_principal_id = $2)
		               AND NOT EXISTS (SELECT 1 FROM workflow_stage_quorum_decisions d
		                                WHERE d.workflow_stage_id = st.workflow_stage_id AND d.approver_principal_id = $2
		                                  AND d.review_cycle = i.review_cycle)
		             )
		           )
		      )
		    )
		  )`
	case domain.MyWorkRequested:
		where = `i.initiated_by = $2`
	case domain.MyWorkDecided:
		where = `i.initiated_by <> $2
		  AND EXISTS (SELECT 1 FROM workflow_transitions t
		               WHERE t.workflow_instance_id = i.workflow_instance_id AND t.acted_by = $2 AND ` + deciderTransition + `)`
	default:
		return nil, fmt.Errorf("%w: view %q", domain.ErrInvalidIdentifier, params.View)
	}

	query := `SELECT ` + myWorkInstanceColumns + `
		FROM workflow_instances i
		WHERE i.tenant_id = $1 AND ` + where + `
		ORDER BY i.started_at DESC, i.workflow_instance_id DESC
		LIMIT $3;`

	var items []*domain.MyWorkItem
	err := s.withRLS(ctx, params.TenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, params.TenantID, params.PrincipalID, limit)
		if err != nil {
			return err
		}
		byID := map[string]*domain.MyWorkItem{}
		ids := []string{}
		for rows.Next() {
			inst, scanErr := scanInstance(rows)
			if scanErr != nil {
				rows.Close()
				return scanErr
			}
			item := &domain.MyWorkItem{WorkflowInstance: inst, Stages: []*domain.WorkflowStage{}}
			items = append(items, item)
			byID[inst.WorkflowInstanceID] = item
			ids = append(ids, inst.WorkflowInstanceID)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		if err := s.attachMyWorkStages(ctx, tx, ids, byID); err != nil {
			return err
		}
		if err := attachTransitions(ctx, tx, ids, "", func(t *domain.WorkflowTransition) {
			byID[t.WorkflowInstanceID].LastTransition = t
		}); err != nil {
			return err
		}
		if params.View == domain.MyWorkDecided {
			return attachTransitions(ctx, tx, ids, params.PrincipalID, func(t *domain.WorkflowTransition) {
				byID[t.WorkflowInstanceID].MyLastAction = t
			})
		}
		return nil
	})
	if err != nil {
		s.log.Error("pg ListMyWork failed", zap.String("view", params.View), zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if items == nil {
		items = []*domain.MyWorkItem{}
	}
	return items, nil
}

// attachMyWorkStages loads every stage of the listed workflows, with each
// quorum stage's pool, in two queries.
func (s *PgStore) attachMyWorkStages(ctx context.Context, tx pgx.Tx, ids []string, byID map[string]*domain.MyWorkItem) error {
	rows, err := tx.Query(ctx, `SELECT `+stageColumns+` FROM workflow_stages
		WHERE workflow_instance_id = ANY($1::uuid[]) ORDER BY workflow_instance_id, stage_order;`, ids)
	if err != nil {
		return err
	}
	stageByID := map[string]*domain.WorkflowStage{}
	stageIDs := []string{}
	for rows.Next() {
		st, scanErr := scanStage(rows)
		if scanErr != nil {
			rows.Close()
			return scanErr
		}
		if item := byID[st.WorkflowInstanceID]; item != nil {
			item.Stages = append(item.Stages, st)
		}
		if st.StageType == domain.StageTypeQuorum {
			stageByID[st.WorkflowStageID] = st
			stageIDs = append(stageIDs, st.WorkflowStageID)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(stageIDs) == 0 {
		return nil
	}
	pool, err := tx.Query(ctx, `SELECT workflow_stage_id, approver_principal_id FROM workflow_stage_quorum_approvers
		WHERE workflow_stage_id = ANY($1::uuid[]) ORDER BY workflow_stage_id, approver_principal_id;`, stageIDs)
	if err != nil {
		return err
	}
	defer pool.Close()
	for pool.Next() {
		var stageID, approver string
		if err := pool.Scan(&stageID, &approver); err != nil {
			return err
		}
		if st := stageByID[stageID]; st != nil {
			st.QuorumApprovers = append(st.QuorumApprovers, approver)
		}
	}
	return pool.Err()
}

// attachTransitions hands set the latest transition of each listed workflow,
// or, with actor, the latest decision that actor made on it.
func attachTransitions(ctx context.Context, tx pgx.Tx, ids []string, actor string, set func(*domain.WorkflowTransition)) error {
	query := `SELECT DISTINCT ON (t.workflow_instance_id) ` + transitionColumns + `
		FROM workflow_transitions t
		WHERE t.workflow_instance_id = ANY($1::uuid[])`
	args := []any{ids}
	if actor != "" {
		query += ` AND t.acted_by = $2 AND ` + deciderTransition
		args = append(args, actor)
	}
	query += ` ORDER BY t.workflow_instance_id, t.acted_at DESC, t.workflow_transition_id DESC;`
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		t, err := scanTransition(rows)
		if err != nil {
			return err
		}
		set(t)
	}
	return rows.Err()
}

// HasActedOn reports whether principalID recorded any transition on the
// workflow, or cast a quorum vote on it: a past decider may read what they
// decided (Decision history) without a WORKFLOW_READ grant. Scoped like
// IsCurrentStageApprover: the tenant GUC and an explicit tenant predicate, so
// another tenant's workflow, or no tenant, answers false.
func (s *PgStore) HasActedOn(ctx context.Context, workflowInstanceID, principalID string) (bool, error) {
	const query = `
		SELECT EXISTS (
			SELECT 1 FROM workflow_instances i
			 WHERE i.workflow_instance_id = $1
			   AND i.tenant_id = NULLIF($3, '')::uuid
			   AND (
			     EXISTS (SELECT 1 FROM workflow_transitions t
			              WHERE t.workflow_instance_id = i.workflow_instance_id AND t.acted_by = $2)
			     OR EXISTS (SELECT 1 FROM workflow_stages st
			                  JOIN workflow_stage_quorum_decisions d ON d.workflow_stage_id = st.workflow_stage_id
			                 WHERE st.workflow_instance_id = i.workflow_instance_id AND d.approver_principal_id = $2)
			   )
		);`
	tenantID := tenantOf(ctx)
	if principalID == "" {
		return false, nil
	}
	var acted bool
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, workflowInstanceID, principalID, tenantID).Scan(&acted)
	})
	if err != nil {
		s.log.Error("pg HasActedOn failed", zap.Error(err))
		return false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return acted, nil
}
