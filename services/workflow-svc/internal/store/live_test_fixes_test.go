package store_test

// Store regressions for the faults the 28 Dec 2026 live test found:
// definition suspend/retire/supersede moved only is_active, publishing a
// second copy of a live version was a 503, completing a work item overwrote
// its completion schema, and bulk completion ignored bulk safety.

import (
	"context"
	"errors"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/workflow-svc/internal/domain"
	"zoiko.io/workflow-svc/internal/store"
)

func publishedDefinitionForTest(t *testing.T, s *store.PgStore, ctx context.Context, workflowType string, version int) *domain.WorkflowDefinition {
	t.Helper()
	def, err := s.CreateWorkflowDefinition(ctx, domain.CreateWorkflowDefinitionParams{TenantID: testTenantID, WorkflowType: workflowType,
		Version: version, StagesJSON: []byte(`[{"stage_type":"SINGLE","approver_principal_id":"approver-1"}]`), CreatedBy: "author-1"})
	if err != nil {
		t.Fatalf("create definition: %v", err)
	}
	id := def.WorkflowDefinitionID
	steps := []func() (*domain.WorkflowDefinition, error){
		func() (*domain.WorkflowDefinition, error) {
			return s.ValidateDefinition(ctx, domain.ValidateDefinitionParams{WorkflowDefinitionID: id, ActorPrincipalID: "author-1", CorrelationID: id + "-v"})
		},
		func() (*domain.WorkflowDefinition, error) {
			return s.SubmitDefinitionApproval(ctx, domain.SubmitDefinitionApprovalParams{WorkflowDefinitionID: id, ActorPrincipalID: "author-1", CorrelationID: id + "-s"})
		},
		func() (*domain.WorkflowDefinition, error) {
			return s.ApproveDefinition(ctx, domain.ApproveDefinitionParams{WorkflowDefinitionID: id, ActorPrincipalID: "checker-1", CorrelationID: id + "-a", ReasonCode: "ROUTE_REVIEWED"})
		},
		func() (*domain.WorkflowDefinition, error) {
			return s.PublishDefinition(ctx, domain.PublishDefinitionParams{WorkflowDefinitionID: id, ActorPrincipalID: "checker-1", CorrelationID: id + "-p"})
		},
	}
	for i, step := range steps {
		if def, err = step(); err != nil {
			t.Fatalf("lifecycle step %d: %v", i, err)
		}
	}
	return def
}

func statusOf(d *domain.WorkflowDefinition) string {
	if d == nil || d.Status == nil {
		return ""
	}
	return *d.Status
}

func TestPgStore_DefinitionLifecycleMovesTheStatus(t *testing.T) {
	pool := getTestPool(t)
	defer pool.Close()
	setupTestDB(t, pool)
	s := store.New(pool, zap.NewNop())
	ctx := tenantCtx(testTenantID)

	v1 := publishedDefinitionForTest(t, s, ctx, "VENDOR_ONBOARDING", 1)
	if statusOf(v1) != "PUBLISHED" || !v1.IsActive {
		t.Fatalf("published: status %q active %v", statusOf(v1), v1.IsActive)
	}
	params := domain.SuspendDefinitionParams{WorkflowDefinitionID: v1.WorkflowDefinitionID, ActorPrincipalID: "author-1", CorrelationID: "sus-1"}
	got, err := s.SuspendDefinition(ctx, params)
	if err != nil || statusOf(got) != "SUSPENDED" || got.IsActive {
		t.Fatalf("suspend: status %q active %v err %v", statusOf(got), got != nil && got.IsActive, err)
	}
	if got, err = s.ResumeDefinition(ctx, params); err != nil || statusOf(got) != "PUBLISHED" || !got.IsActive {
		t.Fatalf("resume: status %q err %v", statusOf(got), err)
	}

	// A second draft of version 1 cannot also be published: a conflict, not an outage.
	dup, err := s.CreateWorkflowDefinition(ctx, domain.CreateWorkflowDefinitionParams{TenantID: testTenantID, WorkflowType: "VENDOR_ONBOARDING",
		Version: 1, StagesJSON: []byte(`[{"stage_type":"SINGLE","approver_principal_id":"approver-2"}]`), CreatedBy: "author-1"})
	if err != nil {
		t.Fatalf("duplicate draft: %v", err)
	}
	id := dup.WorkflowDefinitionID
	_, _ = s.ValidateDefinition(ctx, domain.ValidateDefinitionParams{WorkflowDefinitionID: id, ActorPrincipalID: "author-1", CorrelationID: "dup-v"})
	_, _ = s.SubmitDefinitionApproval(ctx, domain.SubmitDefinitionApprovalParams{WorkflowDefinitionID: id, ActorPrincipalID: "author-1", CorrelationID: "dup-s"})
	_, _ = s.ApproveDefinition(ctx, domain.ApproveDefinitionParams{WorkflowDefinitionID: id, ActorPrincipalID: "checker-1", CorrelationID: "dup-a", ReasonCode: "OK"})
	if _, err := s.PublishDefinition(ctx, domain.PublishDefinitionParams{WorkflowDefinitionID: id, ActorPrincipalID: "checker-1", CorrelationID: "dup-p"}); !errors.Is(err, domain.ErrInvalidTransition) {
		t.Fatalf("publishing a second v1: want ErrInvalidTransition, got %v", err)
	}

	// Supersede needs a PUBLISHED replacement of the same type.
	draft2, _ := s.CreateWorkflowDefinition(ctx, domain.CreateWorkflowDefinitionParams{TenantID: testTenantID, WorkflowType: "VENDOR_ONBOARDING",
		Version: 2, StagesJSON: []byte(`[{"stage_type":"SINGLE","approver_principal_id":"approver-1"}]`), CreatedBy: "author-1"})
	if _, err := s.SupersedeDefinition(ctx, domain.SupersedeDefinitionParams{WorkflowDefinitionID: v1.WorkflowDefinitionID, NewDefinitionID: draft2.WorkflowDefinitionID, ActorPrincipalID: "author-1", CorrelationID: "sup-draft"}); !errors.Is(err, domain.ErrInvalidTransition) {
		t.Fatalf("supersede by a draft: want ErrInvalidTransition, got %v", err)
	}
	v2 := publishedDefinitionForTest(t, s, ctx, "VENDOR_ONBOARDING", 3)
	sup := domain.SupersedeDefinitionParams{WorkflowDefinitionID: v1.WorkflowDefinitionID, NewDefinitionID: v2.WorkflowDefinitionID, ActorPrincipalID: "author-1", CorrelationID: "sup-1"}
	got, err = s.SupersedeDefinition(ctx, sup)
	if err != nil || statusOf(got) != "SUPERSEDED" || got.IsActive || got.SupersededBy == nil || *got.SupersededBy != v2.WorkflowDefinitionID {
		t.Fatalf("supersede: status %q err %v", statusOf(got), err)
	}
	if again, err := s.SupersedeDefinition(ctx, sup); err != nil || again.RowVersion != got.RowVersion {
		t.Fatalf("supersede replay must be a no-op: %v", err)
	}
	other := publishedDefinitionForTest(t, s, ctx, "PAYMENT_RELEASE", 1)
	if _, err := s.SupersedeDefinition(ctx, domain.SupersedeDefinitionParams{WorkflowDefinitionID: v2.WorkflowDefinitionID, NewDefinitionID: other.WorkflowDefinitionID, ActorPrincipalID: "author-1", CorrelationID: "sup-type"}); !errors.Is(err, domain.ErrInvalidTransition) {
		t.Fatalf("supersede by another workflow type: want ErrInvalidTransition, got %v", err)
	}

	got, err = s.RetireDefinition(ctx, domain.RetireDefinitionParams{WorkflowDefinitionID: v2.WorkflowDefinitionID, ActorPrincipalID: "author-1", CorrelationID: "ret-1"})
	if err != nil || statusOf(got) != "RETIRED" || got.IsActive {
		t.Fatalf("retire: status %q err %v", statusOf(got), err)
	}
	if _, err := s.ResumeDefinition(ctx, domain.SuspendDefinitionParams{WorkflowDefinitionID: v2.WorkflowDefinitionID, ActorPrincipalID: "author-1", CorrelationID: "res-ret"}); !errors.Is(err, domain.ErrInvalidTransition) {
		t.Fatalf("resume a retired definition: want ErrInvalidTransition, got %v", err)
	}
}

func TestPgStore_WorkItemCompletionKeepsItsSchemaAndChecksIt(t *testing.T) {
	pool := getTestPool(t)
	defer pool.Close()
	setupTestDB(t, pool)
	s := store.New(pool, zap.NewNop())
	ctx := tenantCtx(testTenantID)
	schema := map[string]any{"required": []any{"outcome"}}
	item, err := s.CreateWorkItem(ctx, domain.CreateWorkItemParams{TenantID: testTenantID, LegalEntityID: "00000000-0000-0000-0000-0000000000e1",
		ItemType: "REVIEW_DOCUMENT", CompletionSchema: schema, BulkSafe: true, ActorPrincipalID: "manager-1", CorrelationID: "wi-1"})
	if err != nil || !item.BulkSafe {
		t.Fatalf("create: bulk_safe %v err %v", item != nil && item.BulkSafe, err)
	}
	if _, _, err := s.ClaimWorkItem(ctx, item.WorkItemID, 1, "worker-1", "worker-1", "wi-claim"); err != nil {
		t.Fatalf("claim at version 1: %v", err)
	}
	if _, _, err := s.ReleaseWorkItem(ctx, item.WorkItemID, 1, "worker-1", "wi-stale"); !errors.Is(err, domain.ErrConcurrencyConflict) {
		t.Fatalf("release at a stale version: want ErrConcurrencyConflict, got %v", err)
	}
	if _, _, err := s.SatisfyWorkItem(ctx, domain.SatisfyWorkItemParams{WorkItemID: item.WorkItemID, ActorPrincipalID: "someone-else", CompletionData: map[string]any{"outcome": "ok"}, CorrelationID: "wi-other"}); !errors.Is(err, domain.ErrNotWorkItemAssignee) {
		t.Fatalf("completing another person's claim: want ErrNotWorkItemAssignee, got %v", err)
	}
	if _, _, err := s.SatisfyWorkItem(ctx, domain.SatisfyWorkItemParams{WorkItemID: item.WorkItemID, ActorPrincipalID: "worker-1", CompletionData: map[string]any{"note": "x"}, CorrelationID: "wi-missing"}); !errors.Is(err, domain.ErrWorkItemCompletionIncomplete) {
		t.Fatalf("completion missing a required field: want ErrWorkItemCompletionIncomplete, got %v", err)
	}
	done, _, err := s.SatisfyWorkItem(ctx, domain.SatisfyWorkItemParams{WorkItemID: item.WorkItemID, ActorPrincipalID: "worker-1", CompletionData: map[string]any{"outcome": "ok"}, CorrelationID: "wi-done"})
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if done.State != "COMPLETED" || done.CompletionData["outcome"] != "ok" || done.CompletedBy == nil || *done.CompletedBy != "worker-1" {
		t.Fatalf("completed item: %+v", done)
	}
	if req, _ := done.CompletionSchema["required"].([]any); len(req) != 1 || req[0] != "outcome" {
		t.Fatalf("completion_schema was overwritten: %v", done.CompletionSchema)
	}
}

func TestPgStore_BulkCompletionOnlyClosesBulkSafeItems(t *testing.T) {
	pool := getTestPool(t)
	defer pool.Close()
	setupTestDB(t, pool)
	s := store.New(pool, zap.NewNop())
	ctx := tenantCtx(testTenantID)
	mk := func(bulkSafe bool, corr string) string {
		it, err := s.CreateWorkItem(ctx, domain.CreateWorkItemParams{TenantID: testTenantID, LegalEntityID: "00000000-0000-0000-0000-0000000000e1",
			ItemType: "ACKNOWLEDGE", BulkSafe: bulkSafe, ActorPrincipalID: "manager-1", CorrelationID: corr})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		return it.WorkItemID
	}
	safe, unsafe := mk(true, "b-1"), mk(false, "b-2")
	_, results, err := s.BulkCompleteWorkItems(ctx, domain.BulkCompleteWorkItemsParams{TenantID: testTenantID, WorkItemIDs: []string{safe, unsafe}, ActorPrincipalID: "manager-1", CorrelationID: "bulk-1"})
	if err != nil || len(results) != 2 {
		t.Fatalf("bulk: %v %v", results, err)
	}
	if !results[0].Success || results[1].Success {
		t.Fatalf("bulk results: safe=%v unsafe=%v (%s)", results[0].Success, results[1].Success, results[1].Error)
	}
}

// R-001 NP-10: a case with an open mandatory child task cannot close.
func TestPgStore_CaseClosureWaitsForMandatoryWork(t *testing.T) {
	pool := getTestPool(t)
	defer pool.Close()
	setupTestDB(t, pool)
	s := store.New(pool, zap.NewNop())
	ctx := tenantCtx(testTenantID)
	c, _, err := s.CreateCase(ctx, domain.CreateCaseParams{TenantID: testTenantID, LegalEntityID: "00000000-0000-0000-0000-0000000000e1",
		CaseFamily: "FINANCIAL", CaseType: "INVESTIGATION", Title: "closure gate", Description: "d", Severity: "MEDIUM",
		Confidentiality: "INTERNAL", CreatedByPrincipalID: "manager-1", CorrelationID: "case-gate"})
	if err != nil {
		t.Fatalf("open case: %v", err)
	}
	item, err := s.CreateWorkItem(ctx, domain.CreateWorkItemParams{TenantID: testTenantID, LegalEntityID: "00000000-0000-0000-0000-0000000000e1",
		CaseID: &c.CaseID, ItemType: "EVIDENCE_REVIEW", Mandatory: true, ActorPrincipalID: "manager-1", CorrelationID: "case-gate-wi"})
	if err != nil {
		t.Fatalf("work item: %v", err)
	}
	reason := "duplicate"
	if _, _, err := s.TransitionCase(ctx, domain.TransitionCaseParams{CaseID: c.CaseID, NewState: domain.CaseStateClosed, ActorPrincipalID: "manager-1", CorrelationID: "close-1", Reason: &reason}); !errors.Is(err, domain.ErrCaseClosureBlocked) {
		t.Fatalf("close with open mandatory work: want ErrCaseClosureBlocked, got %v", err)
	}
	if _, _, err := s.CancelWorkItem(ctx, item.WorkItemID, 0, "manager-1", "case-gate-cancel"); err != nil {
		t.Fatalf("cancel work item: %v", err)
	}
	if got, _, err := s.TransitionCase(ctx, domain.TransitionCaseParams{CaseID: c.CaseID, NewState: domain.CaseStateClosed, ActorPrincipalID: "manager-1", CorrelationID: "close-2", Reason: &reason}); err != nil || got.CaseState != domain.CaseStateClosed {
		t.Fatalf("close once the work is cancelled: %v", err)
	}
}
