package store_test

// WF-S24 operator repair and WF-S25 emergency approval, 28 Dec 2026. Run as
// the runtime role (NOBYPASSRLS), like completion_rls_test.go: FORCE RLS is on
// operator_actions, emergency_approvals, work_items and outbox_events.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/workflow-svc/internal/domain"
	"zoiko.io/workflow-svc/internal/store"
)

func newOperatorStore(t *testing.T) (*store.PgStore, *pgxpool.Pool, context.Context) {
	t.Helper()
	admin := getTestPool(t)
	t.Cleanup(admin.Close)
	setupTestDB(t, admin)
	return store.New(appRolePool(t, admin), zap.NewNop()), admin, tenantCtx(testTenantID)
}

func startTwoStage(t *testing.T, s *store.PgStore, ctx context.Context) *domain.WorkflowInstance {
	t.Helper()
	inst, _, created, err := s.CreateWorkflow(ctx, twoStageParams())
	if err != nil || !created {
		t.Fatalf("create: %v", err)
	}
	return inst
}

func countRows(t *testing.T, admin *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := admin.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func TestPgStore_OperatorAction_HighRiskWaitsForASecondPerson(t *testing.T) {
	s, admin, ctx := newOperatorStore(t)
	inst := startTwoStage(t, s, ctx)
	id := inst.WorkflowInstanceID

	oa, created, err := s.CreateOperatorAction(ctx, domain.CreateOperatorActionParams{WorkflowInstanceID: &id,
		Kind: domain.OperatorActionForceExpire, Reason: "approver left the company", ActorPrincipalID: "ops-1",
		Meta: meta("op-expire-1", "h1")})
	if err != nil || !created || oa.Status != domain.OperatorActionStatusPending || !oa.RequiresApproval {
		t.Fatalf("create: %+v created=%v err=%v", oa, created, err)
	}
	if got, _ := s.FindWorkflowByID(ctx, id); got.WorkflowStatus != "PENDING" {
		t.Fatalf("a high-risk action ran before approval: %s", got.WorkflowStatus)
	}
	// Same key and body replays; another body is refused.
	if again, created, err := s.CreateOperatorAction(ctx, domain.CreateOperatorActionParams{WorkflowInstanceID: &id,
		Kind: domain.OperatorActionForceExpire, Reason: "approver left the company", ActorPrincipalID: "ops-1",
		Meta: meta("op-expire-1", "h1")}); err != nil || created || again.OperatorActionID != oa.OperatorActionID {
		t.Fatalf("replay: created=%v err=%v", created, err)
	}
	if _, _, err := s.CreateOperatorAction(ctx, domain.CreateOperatorActionParams{WorkflowInstanceID: &id,
		Kind: domain.OperatorActionForceEscalate, Reason: "x", ActorPrincipalID: "ops-1", Meta: meta("op-expire-1", "h2")}); !errors.Is(err, domain.ErrIdempotencyMismatch) {
		t.Fatalf("same key, other body: %v", err)
	}

	if _, _, err := s.ApproveOperatorAction(ctx, domain.ApproveOperatorActionParams{OperatorActionID: oa.OperatorActionID,
		ActorPrincipalID: "ops-1", Meta: meta("", "")}); !errors.Is(err, domain.ErrOperatorActionRequesterCannotApprove) {
		t.Fatalf("requester approving: %v", err)
	}
	// The database holds the four-eyes rule even if the store check were skipped.
	if _, err := admin.Exec(context.Background(), `UPDATE operator_actions SET approved_by = requested_by WHERE operator_action_id = $1`, oa.OperatorActionID); err == nil {
		t.Fatal("the database let the requester approve their own action")
	}

	done, moved, err := s.ApproveOperatorAction(ctx, domain.ApproveOperatorActionParams{OperatorActionID: oa.OperatorActionID,
		ActorPrincipalID: "ops-2", Authority: domain.ActionAuthority{AccessDecisionID: "ad-op"}, Meta: meta("", "")})
	if err != nil || !moved || done.Status != domain.OperatorActionStatusExecuted || done.ApprovedBy == nil || *done.ApprovedBy != "ops-2" {
		t.Fatalf("second person: %+v moved=%v err=%v", done, moved, err)
	}
	got, _ := s.FindWorkflowByID(ctx, id)
	if got.WorkflowStatus != "EXPIRED" {
		t.Fatalf("FORCE_EXPIRE left %s", got.WorkflowStatus)
	}
	// It went through the instance's own transition path: a transition, the
	// events and a ledger record.
	if n := countRows(t, admin, `SELECT count(*) FROM workflow_transitions WHERE workflow_instance_id = $1 AND to_state = 'EXPIRED' AND acted_by = 'ops-2'`, id); n != 1 {
		t.Fatalf("expiry transitions: %d", n)
	}
	if n := countRows(t, admin, `SELECT count(*) FROM outbox_events WHERE aggregate_id = $1 AND event_type = 'workflow.expired'`, id); n != 1 {
		t.Fatalf("workflow.expired events: %d", n)
	}
	if n := countRows(t, admin, `SELECT count(*) FROM outbox_events WHERE aggregate_id = $1 AND destination = 'decision_log'`, id); n != 1 {
		t.Fatalf("ledger records: %d", n)
	}
	if n := countRows(t, admin, `SELECT count(*) FROM outbox_events WHERE aggregate_id = $1 AND event_type = 'operator_action.executed'`, oa.OperatorActionID); n != 1 {
		t.Fatalf("operator_action.executed: %d", n)
	}
	// A second approval by the same person replays; by anyone else it is refused.
	if _, moved, err := s.ApproveOperatorAction(ctx, domain.ApproveOperatorActionParams{OperatorActionID: oa.OperatorActionID, ActorPrincipalID: "ops-2"}); err != nil || moved {
		t.Fatalf("same approver again: moved=%v err=%v", moved, err)
	}
	if _, _, err := s.ApproveOperatorAction(ctx, domain.ApproveOperatorActionParams{OperatorActionID: oa.OperatorActionID, ActorPrincipalID: "ops-3"}); !errors.Is(err, domain.ErrOperatorActionNotPending) {
		t.Fatalf("approving an executed action: %v", err)
	}
}

func TestPgStore_OperatorAction_LowRiskRunsAtOnceAndRefusesAClosedWorkflow(t *testing.T) {
	s, admin, ctx := newOperatorStore(t)
	inst := startTwoStage(t, s, ctx)
	id := inst.WorkflowInstanceID
	if _, err := admin.Exec(context.Background(), `UPDATE workflow_instances SET next_action_at = NULL WHERE workflow_instance_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	oa, created, err := s.CreateOperatorAction(ctx, domain.CreateOperatorActionParams{WorkflowInstanceID: &id,
		Kind: domain.OperatorActionRetryTimer, Reason: "sweeper missed it", ActorPrincipalID: "ops-1", Meta: meta("", "")})
	if err != nil || !created || oa.Status != domain.OperatorActionStatusExecuted || oa.ApprovedBy != nil || oa.ExecutionResult == nil {
		t.Fatalf("low-risk: %+v err=%v", oa, err)
	}
	if n := countRows(t, admin, `SELECT count(*) FROM workflow_instances WHERE workflow_instance_id = $1 AND next_action_at <= NOW()`, id); n != 1 {
		t.Fatal("RETRY_TIMER did not make the next action due")
	}
	if _, _, err := s.CancelWorkflow(ctx, id, "requester-1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateOperatorAction(ctx, domain.CreateOperatorActionParams{WorkflowInstanceID: &id,
		Kind: domain.OperatorActionRecomputeNextAction, Reason: "x", ActorPrincipalID: "ops-1"}); !errors.Is(err, domain.ErrInvalidTransition) {
		t.Fatalf("repairing a cancelled workflow: %v", err)
	}
	// Rejected actions are never executed.
	inst2 := startTwoStage(t, s, ctx)
	id2 := inst2.WorkflowInstanceID
	p, _, err := s.CreateOperatorAction(ctx, domain.CreateOperatorActionParams{WorkflowInstanceID: &id2,
		Kind: domain.OperatorActionForceEscalate, Reason: "x", ActorPrincipalID: "ops-1"})
	if err != nil {
		t.Fatal(err)
	}
	if r, _, err := s.RejectOperatorAction(ctx, domain.RejectOperatorActionParams{OperatorActionID: p.OperatorActionID, ActorPrincipalID: "ops-2", Reason: "not stuck"}); err != nil || r.Status != domain.OperatorActionStatusRejected {
		t.Fatalf("reject: %+v %v", r, err)
	}
	if _, _, err := s.ApproveOperatorAction(ctx, domain.ApproveOperatorActionParams{OperatorActionID: p.OperatorActionID, ActorPrincipalID: "ops-3"}); !errors.Is(err, domain.ErrOperatorActionNotPending) {
		t.Fatalf("approving a rejected action: %v", err)
	}
	// Second page: the keyset cursor is a WHERE condition (000026's was after ORDER BY).
	page, next, err := s.ListOperatorActions(ctx, testTenantID, domain.ListOperatorActionsFilter{Limit: 1})
	if err != nil || len(page) != 1 || next == nil {
		t.Fatalf("page 1: %d %v %v", len(page), next, err)
	}
	page2, _, err := s.ListOperatorActions(ctx, testTenantID, domain.ListOperatorActionsFilter{Limit: 1, Cursor: next})
	if err != nil || len(page2) != 1 || page2[0].OperatorActionID == page[0].OperatorActionID {
		t.Fatalf("page 2: %+v %v", page2, err)
	}
	// Another tenant sees none of it.
	other, _, err := s.ListOperatorActions(tenantCtx("00000000-0000-0000-0000-000000000002"), "00000000-0000-0000-0000-000000000002", domain.ListOperatorActionsFilter{})
	if err != nil || len(other) != 0 {
		t.Fatalf("cross-tenant list: %d %v", len(other), err)
	}
}

func TestPgStore_OperatorAction_RequeuesOnlyAParkedEvent(t *testing.T) {
	s, admin, ctx := newOperatorStore(t)
	inst := startTwoStage(t, s, ctx)
	var parked, fresh string
	if err := admin.QueryRow(context.Background(), `SELECT outbox_event_id::text FROM outbox_events WHERE aggregate_id = $1 ORDER BY created_at LIMIT 1`,
		inst.WorkflowInstanceID).Scan(&parked); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(context.Background(), `UPDATE outbox_events SET publish_attempts = 200, last_error = 'kafka down' WHERE outbox_event_id = $1`, parked); err != nil {
		t.Fatal(err)
	}
	second := startTwoStage(t, s, ctx)
	if err := admin.QueryRow(context.Background(), `SELECT outbox_event_id::text FROM outbox_events WHERE aggregate_id = $1 LIMIT 1`, second.WorkflowInstanceID).Scan(&fresh); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListParkedOutboxEvents(ctx, 50)
	if err != nil || len(list) != 1 || list[0].OutboxEventID != parked || list[0].LastError == nil {
		t.Fatalf("parked list: %+v %v", list, err)
	}
	if _, _, err := s.CreateOperatorAction(ctx, domain.CreateOperatorActionParams{OutboxEventID: &fresh,
		Kind: domain.OperatorActionRequeueParkedEvent, Reason: "x", ActorPrincipalID: "ops-1"}); !errors.Is(err, domain.ErrOutboxEventNotParked) {
		t.Fatalf("re-queueing an event that is not parked: %v", err)
	}
	oa, _, err := s.CreateOperatorAction(ctx, domain.CreateOperatorActionParams{OutboxEventID: &parked,
		Kind: domain.OperatorActionRequeueParkedEvent, Reason: "kafka is back", ActorPrincipalID: "ops-1"})
	if err != nil || oa.Status != domain.OperatorActionStatusExecuted || oa.WorkflowInstanceID == nil || *oa.WorkflowInstanceID != inst.WorkflowInstanceID {
		t.Fatalf("requeue: %+v %v", oa, err)
	}
	if n := countRows(t, admin, `SELECT count(*) FROM outbox_events WHERE outbox_event_id = $1 AND publish_attempts = 0 AND next_attempt_at <= NOW()`, parked); n != 1 {
		t.Fatal("the parked event was not re-queued")
	}
	if list, _ := s.ListParkedOutboxEvents(ctx, 50); len(list) != 0 {
		t.Fatalf("still parked: %d", len(list))
	}
}

// emergencyWorkflow starts a two-stage workflow bound to a definition that
// allows the given emergency conditions.
func emergencyWorkflow(t *testing.T, s *store.PgStore, admin *pgxpool.Pool, ctx context.Context, allowed bool, conditions string) *domain.WorkflowInstance {
	t.Helper()
	inst := startTwoStage(t, s, ctx)
	defID := uuid.NewString()
	bg := context.Background()
	if _, err := admin.Exec(bg, `INSERT INTO workflow_definitions (workflow_definition_id, tenant_id, workflow_type, stages_json, created_by, emergency_allowed, emergency_conditions)
		VALUES ($1, $2, 'PURCHASE_APPROVAL', '[]'::jsonb, 'author-1', $3, $4::emergency_condition[])`, defID, testTenantID, allowed, conditions); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(bg, `UPDATE workflow_instances SET workflow_definition_id = $1, workflow_definition_version = 1 WHERE workflow_instance_id = $2`, defID, inst.WorkflowInstanceID); err != nil {
		t.Fatal(err)
	}
	got, err := s.FindWorkflowByID(ctx, inst.WorkflowInstanceID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func emergencyParams(id, actor string, conditions ...domain.EmergencyCondition) domain.CreateEmergencyApprovalParams {
	return domain.CreateEmergencyApprovalParams{WorkflowInstanceID: id, BreakGlassSessionID: "33333333-3333-4333-8333-333333333333",
		ReasonCode: "SUPPLIER_OUTAGE", Rationale: "plant stops tonight", Conditions: conditions, ActorPrincipalID: actor,
		Authority: domain.ActionAuthority{AccessDecisionID: "ad-bg", Basis: "break_glass:session=33333333-3333-4333-8333-333333333333:incident=INC-7"},
		Meta:      meta(uuid.NewString(), "h")}
}

func TestPgStore_EmergencyApproval_DecidesTheOverdueStageAndFilesAReview(t *testing.T) {
	s, admin, ctx := newOperatorStore(t)
	inst := emergencyWorkflow(t, s, admin, ctx, true, "{TIMING}")
	id := inst.WorkflowInstanceID

	// Nothing to bypass yet: the stage is neither overdue nor escalated.
	if _, _, _, err := s.CreateEmergencyApproval(ctx, emergencyParams(id, "duty-manager", domain.EmergencyConditionTiming)); !errors.Is(err, domain.ErrEmergencyNotAllowed) {
		t.Fatalf("emergency with nothing to bypass: %v", err)
	}
	if _, err := admin.Exec(context.Background(), `UPDATE workflow_stages SET due_at = NOW() - interval '1 hour' WHERE workflow_instance_id = $1 AND stage_order = 1`, id); err != nil {
		t.Fatal(err)
	}
	// The initiator never decides, emergency or not.
	if _, _, _, err := s.CreateEmergencyApproval(ctx, emergencyParams(id, "requester-1", domain.EmergencyConditionTiming)); !errors.Is(err, domain.ErrSelfApprovalNotAllowed) {
		t.Fatalf("initiator: %v", err)
	}
	// A condition the definition does not allow.
	if _, _, _, err := s.CreateEmergencyApproval(ctx, emergencyParams(id, "duty-manager", domain.EmergencyConditionQuorum)); !errors.Is(err, domain.ErrEmergencyNotAllowed) {
		t.Fatalf("QUORUM not allowed: %v", err)
	}

	p := emergencyParams(id, "duty-manager", domain.EmergencyConditionTiming)
	ea, after, created, err := s.CreateEmergencyApproval(ctx, p)
	if err != nil || !created {
		t.Fatalf("emergency approve: %v", err)
	}
	if after.WorkflowStatus != "PENDING" || after.CurrentStage != 2 {
		t.Fatalf("the route continues at stage 2: %s / %d", after.WorkflowStatus, after.CurrentStage)
	}
	if ea.LegalEntityID != inst.LegalEntityID || ea.StageOrder == nil || *ea.StageOrder != 1 || ea.ReviewWorkItemID == nil || len(ea.Conditions) != 1 {
		t.Fatalf("approval record: %+v", ea)
	}
	if n := countRows(t, admin, `SELECT count(*) FROM work_items WHERE work_item_id = $1 AND item_type = 'EMERGENCY_REVIEW' AND mandatory AND state = 'UNASSIGNED'`, *ea.ReviewWorkItemID); n != 1 {
		t.Fatal("no mandatory review work item")
	}
	if n := countRows(t, admin, `SELECT count(*) FROM workflow_transitions WHERE workflow_instance_id = $1 AND acted_by = 'duty-manager' AND authority_basis LIKE 'break_glass:%'`, id); n != 1 {
		t.Fatal("the transition does not carry the break-glass basis")
	}
	if n := countRows(t, admin, `SELECT count(*) FROM outbox_events WHERE aggregate_id = $1 AND event_type = 'workflow.emergency_approved'`, id); n != 1 {
		t.Fatal("no workflow.emergency_approved event")
	}
	// A retry replays.
	if again, _, created, err := s.CreateEmergencyApproval(ctx, p); err != nil || created || again.EmergencyApprovalID != ea.EmergencyApprovalID {
		t.Fatalf("replay: created=%v err=%v", created, err)
	}
	// Nobody decides two stages: the emergency approver cannot take stage 2.
	if _, err := admin.Exec(context.Background(), `UPDATE workflow_stages SET due_at = NOW() - interval '1 hour' WHERE workflow_instance_id = $1 AND stage_order = 2`, id); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.CreateEmergencyApproval(ctx, emergencyParams(id, "duty-manager", domain.EmergencyConditionTiming)); !errors.Is(err, domain.ErrAlreadyDecided) {
		t.Fatalf("second stage by the same person: %v", err)
	}

	// The emergency approver cannot complete the review; someone else can.
	if _, _, err := s.SatisfyWorkItem(ctx, domain.SatisfyWorkItemParams{WorkItemID: *ea.ReviewWorkItemID, ActorPrincipalID: "duty-manager",
		CompletionData: map[string]any{"review_outcome": "UPHELD", "notes": "self"}}); !errors.Is(err, domain.ErrActorCannotCompleteReview) {
		t.Fatalf("approver completing their own review: %v", err)
	}
	if _, _, err := s.SatisfyWorkItem(ctx, domain.SatisfyWorkItemParams{WorkItemID: *ea.ReviewWorkItemID, ActorPrincipalID: "risk-officer",
		CompletionData: map[string]any{"review_outcome": "UPHELD", "notes": "outage confirmed"}}); err != nil {
		t.Fatalf("reviewer completing the review: %v", err)
	}

	list, _, err := s.ListEmergencyApprovals(ctx, testTenantID, domain.ListEmergencyApprovalsFilter{WorkflowInstanceID: &id})
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %d %v", len(list), err)
	}
	if got, err := s.GetEmergencyApproval(ctx, ea.EmergencyApprovalID); err != nil || got.ApprovedBy != "duty-manager" {
		t.Fatalf("get: %+v %v", got, err)
	}
}

func TestPgStore_EmergencyApproval_RefusedWithoutADefinitionThatAllowsIt(t *testing.T) {
	s, admin, ctx := newOperatorStore(t)
	inline := startTwoStage(t, s, ctx)
	if _, _, _, err := s.CreateEmergencyApproval(ctx, emergencyParams(inline.WorkflowInstanceID, "duty-manager", domain.EmergencyConditionTiming)); !errors.Is(err, domain.ErrEmergencyNotAllowed) {
		t.Fatalf("inline workflow: %v", err)
	}
	closed := emergencyWorkflow(t, s, admin, ctx, false, "{TIMING}")
	if _, err := admin.Exec(context.Background(), `UPDATE workflow_stages SET due_at = $1 WHERE workflow_instance_id = $2`, time.Now().Add(-time.Hour), closed.WorkflowInstanceID); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.CreateEmergencyApproval(ctx, emergencyParams(closed.WorkflowInstanceID, "duty-manager", domain.EmergencyConditionTiming)); !errors.Is(err, domain.ErrEmergencyNotAllowed) {
		t.Fatalf("definition without emergency_allowed: %v", err)
	}
	if n := countRows(t, admin, `SELECT count(*) FROM emergency_approvals`); n != 0 {
		t.Fatalf("refusals wrote %d approvals", n)
	}
}

func TestPgStore_DefinitionCarriesItsEmergencySettings(t *testing.T) {
	s, _, ctx := newOperatorStore(t)
	def, err := s.CreateWorkflowDefinition(ctx, domain.CreateWorkflowDefinitionParams{TenantID: testTenantID, WorkflowType: "PURCHASE_APPROVAL",
		Version: 1, StagesJSON: []byte(`[{"approver_principal_id":"approver-1"}]`), CreatedBy: "author-1",
		EmergencyAllowed: true, EmergencyConditions: []string{"TIMING"}})
	if err != nil {
		t.Fatal(err)
	}
	if !def.EmergencyAllowed || len(def.EmergencyConditions) != 1 || def.EmergencyConditions[0] != "TIMING" {
		t.Fatalf("created: %v %v", def.EmergencyAllowed, def.EmergencyConditions)
	}
	id := def.WorkflowDefinitionID
	read, err := s.GetWorkflowDefinition(ctx, domain.GetWorkflowDefinitionParams{TenantID: testTenantID, WorkflowDefinitionID: &id})
	if err != nil || !read.EmergencyAllowed || len(read.EmergencyConditions) != 1 {
		t.Fatalf("read back: %+v %v", read, err)
	}
	plain, err := s.CreateWorkflowDefinition(ctx, domain.CreateWorkflowDefinitionParams{TenantID: testTenantID, WorkflowType: "PURCHASE_APPROVAL",
		Version: 2, StagesJSON: []byte(`[{"approver_principal_id":"approver-1"}]`), CreatedBy: "author-1"})
	if err != nil || plain.EmergencyAllowed || len(plain.EmergencyConditions) != 0 {
		t.Fatalf("default is off: %+v %v", plain, err)
	}
}
