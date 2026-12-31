package store_test

// Approval-bound delegation in the database (migration 000014, DA-4): the
// workflow request is evidence without an event, a workflow approval names
// its workflow and an independent decider, and a bound grant takes no other
// approval method.

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/delegated-authority-svc/internal/domain"
	"zoiko.io/delegated-authority-svc/internal/store"
)

const principalApprover = "66666666-6666-6666-6666-666666666666"

func boundProposal(id string, from, to time.Time) *domain.DelegationGrant {
	g := proposal(id, from, to)
	g.WorkflowBound = true
	return g
}

func TestWorkflowApprovalRequestThenActivate(t *testing.T) {
	pool := requireTestDB(t)
	s := store.New(pool)
	ctx := tenantCtx(testTenantA)
	now := time.Now().UTC()
	id := uuid.NewString()

	_, err := s.CreateDelegation(ctx, boundProposal(id, now, now.Add(24*time.Hour)))
	require.NoError(t, err)
	got, err := s.GetDelegation(ctx, id)
	require.NoError(t, err)
	require.True(t, got.WorkflowBound, "workflow_bound is stored and read back")
	require.Nil(t, got.ApprovalWorkflowID)

	wid := uuid.NewString()
	req, err := s.Transition(ctx, id, store.RequestApproval, domain.TransitionInput{ExpectedVersion: 1, ActorPrincipalID: principalThird,
		Reason: "needs a second approver", WorkflowID: wid, WorkflowApproverID: principalApprover})
	require.NoError(t, err)
	require.Equal(t, domain.DelegationStatusProposed, req.Status, "asking for approval changes no authority")
	require.Equal(t, wid, *req.ApprovalWorkflowID)
	require.Equal(t, principalApprover, *req.ApprovalWorkflowApproverID)
	require.EqualValues(t, 2, req.Version)
	require.Empty(t, outboxEvents(t, pool, testTenantA, id), "the approval request publishes nothing")

	act, err := s.Transition(ctx, id, store.Activate, domain.TransitionInput{ExpectedVersion: 2, ActorPrincipalID: principalSelf,
		ApprovalMethod: domain.ApprovalWorkflow, ApprovedByPrincipalID: principalApprover})
	require.NoError(t, err)
	require.Equal(t, domain.DelegationStatusActive, act.Status)
	require.Equal(t, principalApprover, *act.ApprovedByPrincipalID, "the workflow's decider is the recorded approver, not the caller")
	require.Equal(t, domain.ApprovalWorkflow, *act.ApprovalMethod)

	require.Equal(t, []string{"PROPOSED", "APPROVAL_REQUESTED", "ACTIVATED"}, countHistory(t, pool, testTenantA, id))
	require.Equal(t, []string{"authority.delegated"}, outboxEvents(t, pool, testTenantA, id))
}

func TestRequestApprovalOnlyForBoundProposals(t *testing.T) {
	pool := requireTestDB(t)
	s := store.New(pool)
	ctx := tenantCtx(testTenantA)
	now := time.Now().UTC()

	unbound := uuid.NewString()
	_, err := s.CreateDelegation(ctx, proposal(unbound, now, now.Add(24*time.Hour)))
	require.NoError(t, err)
	_, err = s.Transition(ctx, unbound, store.RequestApproval, domain.TransitionInput{ExpectedVersion: 1, ActorPrincipalID: principalThird,
		WorkflowID: uuid.NewString(), WorkflowApproverID: principalApprover})
	require.ErrorIs(t, err, domain.ErrInvalidTransition, "an unbound proposal has no workflow approval")

	lapsed := uuid.NewString()
	_, err = s.CreateDelegation(ctx, boundProposal(lapsed, now.Add(-48*time.Hour), now.Add(-time.Hour)))
	require.NoError(t, err)
	_, err = s.Transition(ctx, lapsed, store.RequestApproval, domain.TransitionInput{ExpectedVersion: 1, ActorPrincipalID: principalThird,
		WorkflowID: uuid.NewString(), WorkflowApproverID: principalApprover})
	require.ErrorIs(t, err, domain.ErrLapsed, "no approval is asked for a window that has ended")
}

// The database refuses, even from a writer that skips the handler, a workflow
// approval without its workflow or decided by a party, and any other approval
// method on a bound grant.
func TestDatabaseEnforcesWorkflowApprovalEvidence(t *testing.T) {
	pool := requireTestDB(t)
	s := store.New(pool)
	ctx := tenantCtx(testTenantA)
	now := time.Now().UTC()
	id := uuid.NewString()
	_, err := s.CreateDelegation(ctx, boundProposal(id, now, now.Add(24*time.Hour)))
	require.NoError(t, err)

	require.Error(t, execTenant(t, pool, testTenantA, `UPDATE delegation_grants SET status = 'ACTIVE',
		approved_by_principal_id = $2, approved_at = now(), approval_method = 'WORKFLOW_APPROVAL'
		WHERE delegation_id = $1`, id, principalApprover), "a workflow approval names its workflow")
	require.Error(t, execTenant(t, pool, testTenantA, `UPDATE delegation_grants SET status = 'ACTIVE', approval_workflow_id = $2,
		approved_by_principal_id = delegator_principal_id, approved_at = now(), approval_method = 'WORKFLOW_APPROVAL'
		WHERE delegation_id = $1`, id, uuid.NewString()), "the delegator is not an independent approver")
	require.Error(t, execTenant(t, pool, testTenantA, `UPDATE delegation_grants SET status = 'ACTIVE', approval_workflow_id = $2,
		approved_by_principal_id = created_by_principal_id, approved_at = now(), approval_method = 'WORKFLOW_APPROVAL'
		WHERE delegation_id = $1`, id, uuid.NewString()), "the maker is not an independent approver")
	require.Error(t, execTenant(t, pool, testTenantA, `UPDATE delegation_grants SET status = 'ACTIVE',
		approved_by_principal_id = delegator_principal_id, approved_at = now(), approval_method = 'DELEGATOR_APPROVAL'
		WHERE delegation_id = $1`, id), "a bound grant is approved only through a workflow")
	require.NoError(t, execTenant(t, pool, testTenantA, `UPDATE delegation_grants SET status = 'ACTIVE', approval_workflow_id = $2,
		approved_by_principal_id = $3, approved_at = now(), approval_method = 'WORKFLOW_APPROVAL'
		WHERE delegation_id = $1`, id, uuid.NewString(), principalApprover), "an independent decider with a workflow is accepted")
	require.Error(t, execTenant(t, pool, testTenantA, `INSERT INTO delegation_history (tenant_id, delegation_id, version, transition, status,
		effective_from, effective_to, actor_principal_id) VALUES ($1, $2, 99, 'APPROVED_BY_EMAIL', 'ACTIVE', now(), now() + interval '1 day', 'x')`,
		testTenantA, id), "the history vocabulary is closed")
}
