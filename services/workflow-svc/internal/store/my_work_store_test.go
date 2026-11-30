package store_test

import (
	"context"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/workflow-svc/internal/domain"
	"zoiko.io/workflow-svc/internal/store"
)

// ZS-MW-TA-001 (My Work → Tasks & Approvals): ListMyWork returns only the
// caller's own work and HasActedOn names a past decider. Every assertion runs
// as the NOSUPERUSER NOBYPASSRLS role, so the tenant isolation is the RLS
// policy's, not only the query's predicate.

func myWork(t *testing.T, s *store.PgStore, tenant, principal, view string) []*domain.MyWorkItem {
	t.Helper()
	items, err := s.ListMyWork(tenantCtx(tenant), domain.ListMyWorkParams{TenantID: tenant, PrincipalID: principal, View: view, Limit: 50})
	if err != nil {
		t.Fatalf("ListMyWork(%s, %s): %v", principal, view, err)
	}
	return items
}

func ids(items []*domain.MyWorkItem) map[string]*domain.MyWorkItem {
	out := map[string]*domain.MyWorkItem{}
	for _, it := range items {
		out[it.WorkflowInstanceID] = it
	}
	return out
}

func TestPgStore_ListMyWork_FollowsTheRoute(t *testing.T) {
	admin := getTestPool(t)
	defer admin.Close()
	setupTestDB(t, admin)
	s := store.New(appRolePool(t, admin), zap.NewNop())
	ctx := tenantCtx(testTenantID)

	inst, _, _, err := s.CreateWorkflow(ctx, twoStageParams())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := inst.WorkflowInstanceID

	// Stage 1 waits on approver-1 only.
	if got := ids(myWork(t, s, testTenantID, "approver-1", domain.MyWorkDecide)); got[id] == nil {
		t.Fatalf("approver-1 should see the workflow waiting on them")
	} else if len(got[id].Stages) != 2 || got[id].LastTransition == nil {
		t.Fatalf("expected both stages and the creation transition attached, got %d stages, last=%v", len(got[id].Stages), got[id].LastTransition)
	}
	for _, p := range []string{"approver-2", "requester-1", "stranger-1"} {
		if got := ids(myWork(t, s, testTenantID, p, domain.MyWorkDecide)); got[id] != nil {
			t.Fatalf("%s must not see stage 1 as theirs to decide", p)
		}
	}
	if got := ids(myWork(t, s, testTenantID, "requester-1", domain.MyWorkRequested)); got[id] == nil {
		t.Fatalf("the initiator should see their request")
	}
	if got := ids(myWork(t, s, testTenantID, "approver-1", domain.MyWorkRequested)); got[id] != nil {
		t.Fatalf("an approver did not request it")
	}
	if acted, err := s.HasActedOn(ctx, id, "approver-1"); err != nil || acted {
		t.Fatalf("approver-1 has not acted yet: acted=%v err=%v", acted, err)
	}

	// approver-1 approves stage 1: it moves to approver-2 and into approver-1's history.
	if _, _, _, err := s.SubmitAction(ctx, domain.SubmitActionParams{WorkflowInstanceID: id, ActorPrincipalID: "approver-1",
		Action: "APPROVE", Meta: meta("", "")}); err != nil {
		t.Fatalf("approve stage 1: %v", err)
	}
	if got := ids(myWork(t, s, testTenantID, "approver-1", domain.MyWorkDecide)); got[id] != nil {
		t.Fatalf("stage 1 is decided; it no longer waits on approver-1")
	}
	if got := ids(myWork(t, s, testTenantID, "approver-2", domain.MyWorkDecide)); got[id] == nil {
		t.Fatalf("stage 2 now waits on approver-2")
	}
	decided := ids(myWork(t, s, testTenantID, "approver-1", domain.MyWorkDecided))
	if decided[id] == nil || decided[id].MyLastAction == nil {
		t.Fatalf("approver-1's history should hold the workflow with their decision")
	}
	if a := decided[id].MyLastAction; a.ActedBy != "approver-1" || a.StageOrder == nil || *a.StageOrder != 1 {
		t.Fatalf("my_last_action should be approver-1's stage-1 decision, got %+v", a)
	}
	if got := ids(myWork(t, s, testTenantID, "requester-1", domain.MyWorkDecided)); got[id] != nil {
		t.Fatalf("the initiator's own workflow is never in their decision history")
	}
	if acted, err := s.HasActedOn(ctx, id, "approver-1"); err != nil || !acted {
		t.Fatalf("approver-1 decided stage 1: acted=%v err=%v", acted, err)
	}
	if acted, err := s.HasActedOn(ctx, id, "approver-2"); err != nil || acted {
		t.Fatalf("approver-2 has not acted: acted=%v err=%v", acted, err)
	}
}

func TestPgStore_ListMyWork_NeverCrossesTenants(t *testing.T) {
	admin := getTestPool(t)
	defer admin.Close()
	setupTestDB(t, admin)
	s := store.New(appRolePool(t, admin), zap.NewNop())
	const tenantB = "00000000-0000-0000-0000-0000000000b1"

	inst, _, _, err := s.CreateWorkflow(tenantCtx(testTenantID), twoStageParams())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, _, _, err := s.SubmitAction(tenantCtx(testTenantID), domain.SubmitActionParams{WorkflowInstanceID: inst.WorkflowInstanceID,
		ActorPrincipalID: "approver-1", Action: "APPROVE", Meta: meta("", "")}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	for _, view := range []string{domain.MyWorkDecide, domain.MyWorkRequested, domain.MyWorkDecided} {
		for _, p := range []string{"approver-1", "approver-2", "requester-1"} {
			if got := myWork(t, s, tenantB, p, view); len(got) != 0 {
				t.Fatalf("ISOLATION FAILURE: %s saw %d tenant-A rows in tenant B's %s view", p, len(got), view)
			}
		}
	}
	if acted, err := s.HasActedOn(tenantCtx(tenantB), inst.WorkflowInstanceID, "approver-1"); err != nil || acted {
		t.Fatalf("ISOLATION FAILURE: HasActedOn answered true from another tenant (err=%v)", err)
	}
	if acted, err := s.HasActedOn(context.Background(), inst.WorkflowInstanceID, "approver-1"); err != nil || acted {
		t.Fatalf("ISOLATION FAILURE: HasActedOn answered true with no tenant (err=%v)", err)
	}
	if _, err := s.ListMyWork(context.Background(), domain.ListMyWorkParams{PrincipalID: "approver-1", View: domain.MyWorkDecide}); err == nil {
		t.Fatalf("a list with no tenant must be refused")
	}
}

func TestPgStore_ListMyWork_QuorumVoterLeavesTheQueue(t *testing.T) {
	admin := getTestPool(t)
	defer admin.Close()
	setupTestDB(t, admin)
	s := store.New(appRolePool(t, admin), zap.NewNop())
	ctx := tenantCtx(testTenantID)

	inst, _, _, err := s.CreateWorkflow(ctx, quorumOnlyParams(3, 2))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := inst.WorkflowInstanceID
	got := ids(myWork(t, s, testTenantID, "voter-1", domain.MyWorkDecide))
	if got[id] == nil {
		t.Fatalf("voter-1 is in the pool and should see the stage")
	}
	if pool := got[id].Stages[0].QuorumApprovers; len(pool) != 3 {
		t.Fatalf("expected the 3-person pool attached, got %v", pool)
	}
	if _, _, _, err := s.SubmitQuorumVote(ctx, domain.SubmitQuorumVoteParams{WorkflowInstanceID: id, ActorPrincipalID: "voter-1", Action: "APPROVE"}); err != nil {
		t.Fatalf("vote: %v", err)
	}
	if got := ids(myWork(t, s, testTenantID, "voter-1", domain.MyWorkDecide)); got[id] != nil {
		t.Fatalf("voter-1 voted; the stage no longer waits on them")
	}
	if got := ids(myWork(t, s, testTenantID, "voter-2", domain.MyWorkDecide)); got[id] == nil {
		t.Fatalf("voter-2 has not voted and should still see it")
	}
	if got := ids(myWork(t, s, testTenantID, "voter-1", domain.MyWorkDecided)); got[id] == nil {
		t.Fatalf("voter-1's vote belongs in their decision history")
	}
	if acted, err := s.HasActedOn(ctx, id, "voter-1"); err != nil || !acted {
		t.Fatalf("voter-1 voted: acted=%v err=%v", acted, err)
	}
}

func TestPgStore_ListMyWork_EscalationOwnerTakesOver(t *testing.T) {
	admin := getTestPool(t)
	defer admin.Close()
	setupTestDB(t, admin)
	s := store.New(appRolePool(t, admin), zap.NewNop())
	ctx := tenantCtx(testTenantID)

	inst, _, _, err := s.CreateWorkflow(ctx, twoStageParams())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := inst.WorkflowInstanceID
	if _, _, err := s.EscalateToWorkflow(ctx, domain.EscalateToWorkflowParams{WorkflowInstanceID: id,
		ActorPrincipalID: "admin-1", EscalationTarget: "head-of-finance", ReasonCode: "SLA_BREACH", Meta: meta("", "")}); err != nil {
		t.Fatalf("escalate-to: %v", err)
	}
	if got := ids(myWork(t, s, testTenantID, "head-of-finance", domain.MyWorkDecide)); got[id] == nil {
		t.Fatalf("the escalation owner decides it now")
	}
	if got := ids(myWork(t, s, testTenantID, "approver-1", domain.MyWorkDecide)); got[id] != nil {
		t.Fatalf("with a named owner, the stage no longer waits on approver-1")
	}
	if got := ids(myWork(t, s, testTenantID, "admin-1", domain.MyWorkDecided)); got[id] == nil {
		t.Fatalf("the escalation is admin-1's decision on someone else's workflow")
	}
}

// ZS-MW-TA-001 §4.3: the approver a PENDING stage waits on sends it back. The
// route restarts at stage 1 in a new review cycle, earlier stage decisions
// are cleared for re-decision, and the log records PENDING → PENDING with no
// stage — what the console reads as "Changes requested".
func TestPgStore_RequestChanges_ApproverSendsPendingBack(t *testing.T) {
	admin := getTestPool(t)
	defer admin.Close()
	setupTestDB(t, admin)
	s := store.New(appRolePool(t, admin), zap.NewNop())
	ctx := tenantCtx(testTenantID)

	inst, _, _, err := s.CreateWorkflow(ctx, twoStageParams())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := inst.WorkflowInstanceID
	if _, _, _, err := s.SubmitAction(ctx, domain.SubmitActionParams{WorkflowInstanceID: id, ActorPrincipalID: "approver-1",
		Action: "APPROVE", Meta: meta("", "")}); err != nil {
		t.Fatalf("approve stage 1: %v", err)
	}
	if err := s.RequestChanges(ctx, id, "approver-2", "Attach the signed quote", nil); err != nil {
		t.Fatalf("approver-2 sends it back: %v", err)
	}
	got, err := s.FindWorkflowByID(ctx, id)
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	if got.WorkflowStatus != domain.WorkflowStatusPending || got.CurrentStage != 1 || got.ReviewCycle != 2 {
		t.Fatalf("expected PENDING at stage 1 in review cycle 2, got %s stage %d cycle %d", got.WorkflowStatus, got.CurrentStage, got.ReviewCycle)
	}
	stages, err := s.FindStagesByWorkflowID(ctx, id)
	if err != nil {
		t.Fatalf("stages: %v", err)
	}
	for _, st := range stages {
		if st.StageStatus != "PENDING" || st.ActedBy != nil {
			t.Fatalf("stage %d should be open for re-decision, got %s acted_by=%v", st.StageOrder, st.StageStatus, st.ActedBy)
		}
	}
	items := ids(myWork(t, s, testTenantID, "requester-1", domain.MyWorkRequested))
	lt := items[id].LastTransition
	if lt == nil || lt.FromState != "PENDING" || lt.ToState != "PENDING" || lt.StageOrder != nil || lt.ActedBy != "approver-2" {
		t.Fatalf("expected the last transition PENDING → PENDING by approver-2 with no stage, got %+v", lt)
	}
	if got := ids(myWork(t, s, testTenantID, "approver-1", domain.MyWorkDecide)); got[id] == nil {
		t.Fatalf("stage 1 waits on approver-1 again in the new review cycle")
	}
	if got := ids(myWork(t, s, testTenantID, "approver-2", domain.MyWorkDecided)); got[id] == nil {
		t.Fatalf("the request for changes belongs in approver-2's decision history")
	}
}

// Quorum votes are kept per review cycle: after the workflow is sent back,
// the stage waits on a voter of the earlier cycle again.
func TestPgStore_ListMyWork_QuorumVoterReturnsAfterReopen(t *testing.T) {
	admin := getTestPool(t)
	defer admin.Close()
	setupTestDB(t, admin)
	s := store.New(appRolePool(t, admin), zap.NewNop())
	ctx := tenantCtx(testTenantID)

	inst, _, _, err := s.CreateWorkflow(ctx, quorumOnlyParams(3, 2))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := inst.WorkflowInstanceID
	if _, _, _, err := s.SubmitQuorumVote(ctx, domain.SubmitQuorumVoteParams{WorkflowInstanceID: id, ActorPrincipalID: "voter-1", Action: "APPROVE"}); err != nil {
		t.Fatalf("vote: %v", err)
	}
	if got := ids(myWork(t, s, testTenantID, "voter-1", domain.MyWorkDecide)); got[id] != nil {
		t.Fatalf("voter-1 voted in cycle 1")
	}
	if err := s.RequestChanges(ctx, id, "voter-2", "Split the budget lines", nil); err != nil {
		t.Fatalf("voter-2 sends it back: %v", err)
	}
	if got := ids(myWork(t, s, testTenantID, "voter-1", domain.MyWorkDecide)); got[id] == nil {
		t.Fatalf("in review cycle 2 the stage waits on voter-1 again")
	}
	if _, _, _, err := s.SubmitQuorumVote(ctx, domain.SubmitQuorumVoteParams{WorkflowInstanceID: id, ActorPrincipalID: "voter-1", Action: "APPROVE"}); err != nil {
		t.Fatalf("voter-1 votes again in cycle 2: %v", err)
	}
	if got := ids(myWork(t, s, testTenantID, "voter-1", domain.MyWorkDecide)); got[id] != nil {
		t.Fatalf("voter-1 voted in cycle 2")
	}
}
