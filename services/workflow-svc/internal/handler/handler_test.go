package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/workflow-svc/internal/domain"
	svcenvelope "zoiko.io/workflow-svc/internal/envelope"
	"zoiko.io/workflow-svc/internal/handler"
	svcmiddleware "zoiko.io/workflow-svc/internal/middleware"
)

// Test UUID constants - valid UUID v4 format
const (
	testWorkflowID  = "550e8400-e29b-41d4-a716-446655440000"
	testWorkflowID2 = "550e8400-e29b-41d4-a716-446655440001"
	testCancelledID = "550e8400-e29b-41d4-a716-446655440002"
	testApprovedID  = "550e8400-e29b-41d4-a716-446655440003"
	testLegacyID    = "550e8400-e29b-41d4-a716-446655440004"
)

// ── stub store ────────────────────────────────────────────────────────────────

type stubStore struct {
	// commandReplay is what FindCommandReplay answers (nil: no replay).
	commandReplay    *domain.CommandReplay
	commandReplayErr error

	// createdParams / submitParams record what the handler passed the store.
	createdParams domain.CreateWorkflowParams
	submitParams  domain.SubmitActionParams

	instance         *domain.WorkflowInstance
	stages           []*domain.WorkflowStage
	createErr        error
	createCreated    bool
	createCreatedSet bool

	findInstance *domain.WorkflowInstance
	findErr      error

	currentStage    *domain.WorkflowStage
	currentStageErr error

	submitInstance     *domain.WorkflowInstance
	submitStage        *domain.WorkflowStage
	submitTransitioned bool
	submitErr          error

	escalateInstance     *domain.WorkflowInstance
	escalateTransitioned bool
	escalateErr          error

	cancelInstance     *domain.WorkflowInstance
	cancelTransitioned bool
	cancelErr          error

	invalidateInstance     *domain.WorkflowInstance
	invalidateTransitioned bool
	invalidateErr          error

	currentStageApprover    bool
	currentStageApproverErr error

	// hasActed: HasActedOn answers it (a past decider); myWork is what
	// ListMyWork returns, myWorkParams what the handler asked it for.
	hasActed     bool
	hasActedErr  error
	myWork       []*domain.MyWorkItem
	myWorkErr    error
	myWorkParams domain.ListMyWorkParams

	verifyReleaseResult *domain.ReleaseVerificationResult
	verifyReleaseErr    error

	auditEngagement        *domain.AuditEngagement
	auditCreateCreated     bool
	auditCreateErr         error
	auditGetErr            error
	auditSubmitChanged     bool
	auditSubmitErr         error
	auditTransitionChanged bool
	auditTransitionErr     error

	auditPlan          *domain.AuditPlan
	auditPlanCreated   bool
	auditPlanCreateErr error
	auditPlanGetErr    error

	materialityRecord *domain.MaterialityRecord
	materialityErr    error

	riskAssessment  *domain.RiskAssessment
	riskCreated     bool
	riskCreateErr   error
	riskGetErr      error
	risks           []*domain.RiskAssessment
	listRisksErr    error
	linkAssertErr   error
	designRespErr   error
	assessChanged   bool
	assessErr       error
	markSigErr      error
	approvePlanErr  error
	approveChanged  bool
	fieldworkPlanOK bool
	fieldworkRiskOK bool
	fieldworkErr    error

	workpaper           *domain.Workpaper
	workpaperCreated    bool
	workpaperCreateErr  error
	workpaperGetErr     error
	workpapers          []*domain.Workpaper
	listWorkpapersErr   error
	recordProcedureErr  error
	recordResultErr     error
	recordConclusionErr error
	addCrossRefErr      error
	linkEvidenceErr     error
	markPreparedChanged bool
	markPreparedErr     error
	lockChanged         bool
	lockErr             error
	addendum            *domain.WorkpaperAddendum
	addendumErr         error
	workpapersLockedOK  bool
	workpapersLockedErr error

	reviewScope        *domain.ReviewScope
	reviewScopeCreated bool
	openReviewErr      error
	reviewScopeGetErr  error
	reviewAssignment   *domain.ReviewAssignment
	assignReviewerErr  error
	reviewNote         *domain.ReviewNote
	raiseNoteErr       error
	respondNoteErr     error
	resolveNoteErr     error
	signOff            *domain.SignOff
	signOffErr         error
	withdrawSignOffErr error
	qualityReview      *domain.QualityReviewRecord
	qualityCreated     bool
	startQualityErr    error
	completeQualityErr error
	reportSignOffsOK   bool
	reportNotesOK      bool
	reportGatesErr     error

	completionGates    []domain.CompletionGate
	completionGatesErr error

	form             *domain.FormDefinition
	formCreated      bool
	formCreateErr    error
	formGetErr       error
	publishFormErr   error
	retireFormErr    error
	submission       *domain.FormSubmission
	saveDraftErr     error
	submitFormErr    error
	validateSubErr   error
	getSubmissionErr error

	supersedeSubmissionErr  error
	formRoute               *domain.FormSubmissionRoute
	routeToDomainErr        error
	submissionVersion       *domain.FormSubmissionVersionInfo
	getSubmissionVersionErr error
	validationResult        *domain.ValidationResult
	getValidationResultErr  error
	pendingSubmissions      []*domain.FormSubmission
	listPendingErr          error

	workflowDefinition      *domain.WorkflowDefinition
	workflowDefinitions     []*domain.WorkflowDefinition
	definitionErr           error
	escalateToInstance      *domain.WorkflowInstance
	escalateToTransitioned  bool
	escalateToErr           error
	requestChangesErr       error
	pendingInstances        []*domain.WorkflowInstance
	listPendingApprovalsErr error
	approvalTransitions     []*domain.WorkflowTransition
	approvalEvidenceErr     error

	// WFC-04: Cases
	caseCreated       *domain.Case
	caseFindErr       error
	caseList          []*domain.Case
	lastCaseFilter    domain.ListCasesFilter
	listCasesCalls    int
	caseTransitioned  *domain.Case
	caseTransitionErr error

	// For API-4 cursor paging tests
	pendingApprovals       []*domain.WorkflowInstance
	pendingNextCursor      *domain.PaginationCursor
	pendingSubmissionsList []*domain.FormSubmission
	pendingSubNextCursor   *domain.PaginationCursor

	// WFC-02: Work Items (WF-S23)
	workItem    *domain.WorkItem
	workItemErr error
	// claimExpected / caseTransition record what a command passed the store.
	claimExpected  int
	caseTransition domain.TransitionCaseParams
	lastEscalate   domain.EscalateWorkItemParams

	// WF-S24: Operator Repair
	operatorAction       *domain.OperatorAction
	operatorActionErr    error
	operatorCreateParams *domain.CreateOperatorActionParams
	operatorApproveErr   error
	parkedEvents         []*domain.ParkedOutboxEvent

	// WF-S25: Emergency Approval
	emergencyApproval     *domain.EmergencyApproval
	emergencyApprovalErr  error
	emergencyInstance     *domain.WorkflowInstance
	emergencyCreateParams *domain.CreateEmergencyApprovalParams
}

func (s *stubStore) CreateForm(_ context.Context, _ domain.CreateFormParams) (*domain.FormDefinition, bool, error) {
	return s.form, s.formCreated, s.formCreateErr
}
func (s *stubStore) GetForm(_ context.Context, _, _ string) (*domain.FormDefinition, error) {
	return s.form, s.formGetErr
}
func (s *stubStore) PublishForm(_ context.Context, _ domain.PublishFormParams) (*domain.FormDefinition, error) {
	return s.form, s.publishFormErr
}
func (s *stubStore) RetireForm(_ context.Context, _ domain.RetireFormParams) (*domain.FormDefinition, error) {
	return s.form, s.retireFormErr
}
func (s *stubStore) SaveDraft(_ context.Context, _ domain.SaveDraftParams) (*domain.FormSubmission, error) {
	return s.submission, s.saveDraftErr
}
func (s *stubStore) SubmitForm(_ context.Context, _ domain.SubmitFormParams) (*domain.FormSubmission, error) {
	return s.submission, s.submitFormErr
}
func (s *stubStore) ValidateSubmission(_ context.Context, _ domain.ValidateSubmissionParams) (*domain.FormSubmission, error) {
	return s.submission, s.validateSubErr
}
func (s *stubStore) GetSubmission(_ context.Context, _, _ string) (*domain.FormSubmission, error) {
	return s.submission, s.getSubmissionErr
}
func (s *stubStore) SupersedeSubmission(_ context.Context, _ domain.SupersedeSubmissionParams) (*domain.FormSubmission, error) {
	return s.submission, s.supersedeSubmissionErr
}
func (s *stubStore) RouteToDomain(_ context.Context, _ domain.RouteToDomainParams) (*domain.FormSubmissionRoute, error) {
	return s.formRoute, s.routeToDomainErr
}
func (s *stubStore) GetSubmissionVersion(_ context.Context, _, _ string) (*domain.FormSubmissionVersionInfo, error) {
	return s.submissionVersion, s.getSubmissionVersionErr
}
func (s *stubStore) GetValidationResult(_ context.Context, _, _ string) (*domain.ValidationResult, error) {
	return s.validationResult, s.getValidationResultErr
}
func (s *stubStore) ListPendingSubmissions(_ context.Context, _, _ string, p domain.ListPendingSubmissionsParams) ([]*domain.FormSubmission, *domain.PaginationCursor, error) {
	limit := p.Limit
	if limit <= 0 {
		limit = 2
	}
	start := 0
	if p.Cursor != nil {
		for i, sub := range s.pendingSubmissionsList {
			if sub.SubmissionID == p.Cursor.InstanceID {
				start = i + 1
				break
			}
		}
	}
	end := start + limit
	if end > len(s.pendingSubmissionsList) {
		end = len(s.pendingSubmissionsList)
	}
	if start >= len(s.pendingSubmissionsList) {
		return []*domain.FormSubmission{}, nil, s.listPendingErr
	}
	var nextCursor *domain.PaginationCursor
	if end < len(s.pendingSubmissionsList) {
		nextCursor = &domain.PaginationCursor{StartedAt: "2024-01-01T00:00:00Z", InstanceID: s.pendingSubmissionsList[end-1].SubmissionID}
	}
	return s.pendingSubmissionsList[start:end], nextCursor, s.listPendingErr
}
func (s *stubStore) EscalateToWorkflow(_ context.Context, _ domain.EscalateToWorkflowParams) (*domain.WorkflowInstance, bool, error) {
	return s.escalateToInstance, s.escalateToTransitioned, s.escalateToErr
}
func (s *stubStore) RequestChanges(_ context.Context, _, _, _ string, _ *string, _ ...domain.LifecycleCommand) error {
	return s.requestChangesErr
}
func (s *stubStore) ListPendingApprovals(_ context.Context, _ string, p domain.ListPendingApprovalsParams) ([]*domain.WorkflowInstance, *domain.PaginationCursor, error) {
	limit := p.Limit
	if limit <= 0 {
		limit = 2
	}
	start := 0
	if p.Cursor != nil {
		// Find the index after the cursor
		for i, inst := range s.pendingApprovals {
			if inst.WorkflowInstanceID == p.Cursor.InstanceID {
				start = i + 1
				break
			}
		}
	}
	end := start + limit
	if end > len(s.pendingApprovals) {
		end = len(s.pendingApprovals)
	}
	if start >= len(s.pendingApprovals) {
		return []*domain.WorkflowInstance{}, nil, s.listPendingApprovalsErr
	}
	var nextCursor *domain.PaginationCursor
	if end < len(s.pendingApprovals) {
		nextCursor = &domain.PaginationCursor{StartedAt: "2024-01-01T00:00:00Z", InstanceID: s.pendingApprovals[end-1].WorkflowInstanceID}
	}
	return s.pendingApprovals[start:end], nextCursor, s.listPendingApprovalsErr
}
func (s *stubStore) GetApprovalEvidence(_ context.Context, _ string) ([]*domain.WorkflowTransition, error) {
	return s.approvalTransitions, s.approvalEvidenceErr
}
func (s *stubStore) ListWorkflows(_ context.Context, _ string, p domain.ListWorkflowsParams) ([]*domain.WorkflowInstance, *domain.PaginationCursor, error) {
	limit := p.Limit
	if limit <= 0 {
		limit = 2
	}
	start := 0
	if p.Cursor != nil {
		for i, inst := range s.pendingApprovals {
			if inst.WorkflowInstanceID == p.Cursor.InstanceID {
				start = i + 1
				break
			}
		}
	}
	end := start + limit
	if end > len(s.pendingApprovals) {
		end = len(s.pendingApprovals)
	}
	if start >= len(s.pendingApprovals) {
		return []*domain.WorkflowInstance{}, nil, s.listPendingApprovalsErr
	}
	var nextCursor *domain.PaginationCursor
	if end < len(s.pendingApprovals) {
		nextCursor = &domain.PaginationCursor{StartedAt: "2024-01-01T00:00:00Z", InstanceID: s.pendingApprovals[end-1].WorkflowInstanceID}
	}
	return s.pendingApprovals[start:end], nextCursor, s.listPendingApprovalsErr
}
func (s *stubStore) GetInstanceSummary(_ context.Context, workflowInstanceID string) (*domain.InstanceSummary, error) {
	if s.instance == nil || s.instance.WorkflowInstanceID != workflowInstanceID {
		return nil, domain.ErrWorkflowNotFound
	}
	return &domain.InstanceSummary{
		WorkflowInstanceID: s.instance.WorkflowInstanceID,
		WorkflowType:       s.instance.WorkflowType,
		WorkflowStatus:     s.instance.WorkflowStatus,
		CurrentStage:       s.instance.CurrentStage,
		InitiatedBy:        s.instance.InitiatedBy,
		SubjectType:        s.instance.SubjectType,
		SubjectID:          s.instance.SubjectID,
		SubjectVersion:     s.instance.SubjectVersion,
		StartedAt:          s.instance.StartedAt,
		CompletedAt:        s.instance.CompletedAt,
		DueAt:              s.instance.DueAt,
		NextActionAt:       s.instance.NextActionAt,
		EscalationTarget:   s.instance.EscalationTarget,
		ReviewCycle:        s.instance.ReviewCycle,
		StagesSummary:      []domain.StageSummary{},
	}, nil
}
func (s *stubStore) ListWorkflowDefinitions(_ context.Context, p domain.ListWorkflowDefinitionsParams) ([]*domain.WorkflowDefinition, *domain.PaginationCursor, error) {
	// Sort by workflow_type DESC, version DESC to match the real store
	defs := make([]*domain.WorkflowDefinition, len(s.workflowDefinitions))
	copy(defs, s.workflowDefinitions)
	sort.Slice(defs, func(i, j int) bool {
		if defs[i].WorkflowType != defs[j].WorkflowType {
			return defs[i].WorkflowType > defs[j].WorkflowType
		}
		return defs[i].Version > defs[j].Version
	})

	limit := p.Limit
	if limit <= 0 {
		limit = 2
	}
	start := 0
	if p.Cursor != nil {
		for i, def := range defs {
			if def.WorkflowDefinitionID == p.Cursor.InstanceID {
				start = i + 1
				break
			}
		}
	}
	end := start + limit
	if end > len(defs) {
		end = len(defs)
	}
	if start >= len(defs) {
		return []*domain.WorkflowDefinition{}, nil, s.definitionErr
	}
	var nextCursor *domain.PaginationCursor
	if end < len(defs) {
		nextCursor = &domain.PaginationCursor{StartedAt: "2024-01-01T00:00:00Z", InstanceID: defs[end-1].WorkflowDefinitionID}
	}
	return defs[start:end], nextCursor, s.definitionErr
}
func (s *stubStore) SupersedeDefinition(_ context.Context, _ domain.SupersedeDefinitionParams) (*domain.WorkflowDefinition, error) {
	return s.workflowDefinition, s.definitionErr
}
func (s *stubStore) ResumeDefinition(_ context.Context, _ domain.SuspendDefinitionParams) (*domain.WorkflowDefinition, error) {
	return s.workflowDefinition, s.definitionErr
}
func (s *stubStore) SuspendDefinition(_ context.Context, _ domain.SuspendDefinitionParams) (*domain.WorkflowDefinition, error) {
	return s.workflowDefinition, s.definitionErr
}
func (s *stubStore) RetireDefinition(_ context.Context, _ domain.RetireDefinitionParams) (*domain.WorkflowDefinition, error) {
	return s.workflowDefinition, s.definitionErr
}
func (s *stubStore) ValidateDefinition(_ context.Context, p domain.ValidateDefinitionParams) (*domain.WorkflowDefinition, error) {
	return s.workflowDefinition, s.definitionErr
}
func (s *stubStore) SubmitDefinitionApproval(_ context.Context, p domain.SubmitDefinitionApprovalParams) (*domain.WorkflowDefinition, error) {
	return s.workflowDefinition, s.definitionErr
}
func (s *stubStore) ApproveDefinition(_ context.Context, p domain.ApproveDefinitionParams) (*domain.WorkflowDefinition, error) {
	return s.workflowDefinition, s.definitionErr
}
func (s *stubStore) RejectDefinition(_ context.Context, p domain.RejectDefinitionParams) (*domain.WorkflowDefinition, error) {
	return s.workflowDefinition, s.definitionErr
}
func (s *stubStore) PublishDefinition(_ context.Context, p domain.PublishDefinitionParams) (*domain.WorkflowDefinition, error) {
	return s.workflowDefinition, s.definitionErr
}
func (s *stubStore) CreateWorkItem(_ context.Context, _ domain.CreateWorkItemParams) (*domain.WorkItem, error) {
	return s.workItem, s.workItemErr
}
func (s *stubStore) GetWorkItem(_ context.Context, _ string) (*domain.WorkItem, error) {
	return s.workItem, s.workItemErr
}
func (s *stubStore) ListWorkItems(_ context.Context, _ string, _ domain.ListWorkItemsFilter) ([]*domain.WorkItem, *domain.PaginationCursor, error) {
	return []*domain.WorkItem{s.workItem}, nil, s.workItemErr
}
func (s *stubStore) ClaimWorkItem(_ context.Context, _ string, expected int, _ string, _ string, _ string) (*domain.WorkItem, bool, error) {
	s.claimExpected = expected
	return s.workItem, true, s.workItemErr
}
func (s *stubStore) ReleaseWorkItem(_ context.Context, _ string, _ int, _ string, _ string) (*domain.WorkItem, bool, error) {
	return s.workItem, true, s.workItemErr
}
func (s *stubStore) SatisfyWorkItem(_ context.Context, _ domain.SatisfyWorkItemParams) (*domain.WorkItem, bool, error) {
	return s.workItem, true, s.workItemErr
}
func (s *stubStore) WaiveWorkItem(_ context.Context, _ domain.WaiveWorkItemParams) (*domain.WorkItem, bool, error) {
	return s.workItem, true, s.workItemErr
}
func (s *stubStore) TransferWorkItem(_ context.Context, _ domain.TransferWorkItemParams) (*domain.WorkItem, bool, error) {
	return s.workItem, true, s.workItemErr
}
func (s *stubStore) CancelWorkItem(_ context.Context, _ string, _ int, _ string, _ string) (*domain.WorkItem, bool, error) {
	return s.workItem, true, s.workItemErr
}
func (s *stubStore) EscalateWorkItem(_ context.Context, p domain.EscalateWorkItemParams) (*domain.WorkItem, bool, error) {
	s.lastEscalate = p
	return s.workItem, true, s.workItemErr
}
func (s *stubStore) ReassignWorkItem(_ context.Context, _ string, _ int, _ string, _ string, _ string, _ string) (*domain.WorkItem, bool, error) {
	return s.workItem, true, s.workItemErr
}
func (s *stubStore) BulkCompleteWorkItems(_ context.Context, _ domain.BulkCompleteWorkItemsParams) ([]*domain.WorkItem, []*domain.WorkItemResult, error) {
	return []*domain.WorkItem{s.workItem}, []*domain.WorkItemResult{{WorkItemID: "wi-1", Success: true}}, s.workItemErr
}
func (s *stubStore) CreateWorkflowDefinition(_ context.Context, p domain.CreateWorkflowDefinitionParams) (*domain.WorkflowDefinition, error) {
	return s.workflowDefinition, s.definitionErr
}
func (s *stubStore) GetWorkflowDefinition(_ context.Context, p domain.GetWorkflowDefinitionParams) (*domain.WorkflowDefinition, error) {
	return s.workflowDefinition, s.definitionErr
}

func (s *stubStore) CreateCase(_ context.Context, _ domain.CreateCaseParams) (*domain.Case, bool, error) {
	return s.caseCreated, s.caseCreated != nil, s.caseFindErr
}
func (s *stubStore) FindCaseByID(_ context.Context, _ string) (*domain.Case, error) {
	return s.caseCreated, s.caseFindErr
}
func (s *stubStore) ListCases(_ context.Context, f domain.ListCasesFilter) ([]*domain.Case, error) {
	s.lastCaseFilter = f
	s.listCasesCalls++
	return s.caseList, s.caseFindErr
}
func (s *stubStore) TransitionCase(_ context.Context, p domain.TransitionCaseParams) (*domain.Case, bool, error) {
	s.caseTransition = p
	return s.caseTransitioned, true, s.caseTransitionErr
}
func (s *stubStore) FindCasesByWorkflowInstance(_ context.Context, _ string) ([]*domain.Case, error) {
	return s.caseList, s.caseFindErr
}

func (s *stubStore) CreateWorkflow(_ context.Context, p domain.CreateWorkflowParams) (*domain.WorkflowInstance, []*domain.WorkflowStage, bool, error) {
	s.createdParams = p
	created := s.createCreated
	if !s.createCreatedSet {
		created = true // default: existing tests expect the "newly created" (201) path
	}
	return s.instance, s.stages, created, s.createErr
}
func (s *stubStore) FindWorkflowByID(_ context.Context, _ string) (*domain.WorkflowInstance, error) {
	return s.findInstance, s.findErr
}
func (s *stubStore) FindStagesByWorkflowID(_ context.Context, _ string) ([]*domain.WorkflowStage, error) {
	return s.stages, nil
}
func (s *stubStore) FindCurrentStage(_ context.Context, _ string) (*domain.WorkflowStage, error) {
	return s.currentStage, s.currentStageErr
}
func (s *stubStore) IsCurrentStageApprover(_ context.Context, _, _ string) (bool, error) {
	return s.currentStageApprover, s.currentStageApproverErr
}
func (s *stubStore) HasActedOn(_ context.Context, _, _ string) (bool, error) {
	return s.hasActed, s.hasActedErr
}
func (s *stubStore) ListMyWork(_ context.Context, p domain.ListMyWorkParams) ([]*domain.MyWorkItem, error) {
	s.myWorkParams = p
	return s.myWork, s.myWorkErr
}
func (s *stubStore) IsQuorumApprover(_ context.Context, _, _ string) (bool, error) {
	return s.currentStageApprover, s.currentStageApproverErr
}
func (s *stubStore) FindCommandReplay(_ context.Context, _ string, _ domain.CommandMeta) (*domain.CommandReplay, error) {
	return s.commandReplay, s.commandReplayErr
}
func (s *stubStore) SubmitAction(_ context.Context, p domain.SubmitActionParams) (*domain.WorkflowInstance, *domain.WorkflowStage, bool, error) {
	s.submitParams = p
	return s.submitInstance, s.submitStage, s.submitTransitioned, s.submitErr
}
func (s *stubStore) SubmitQuorumVote(_ context.Context, _ domain.SubmitQuorumVoteParams) (*domain.WorkflowInstance, *domain.WorkflowStage, bool, error) {
	return s.submitInstance, s.submitStage, s.submitTransitioned, s.submitErr
}
func (s *stubStore) EscalateWorkflow(_ context.Context, _, _ string, _ ...domain.LifecycleCommand) (*domain.WorkflowInstance, bool, error) {
	return s.escalateInstance, s.escalateTransitioned, s.escalateErr
}
func (s *stubStore) CancelWorkflow(_ context.Context, _, _ string, _ ...domain.LifecycleCommand) (*domain.WorkflowInstance, bool, error) {
	return s.cancelInstance, s.cancelTransitioned, s.cancelErr
}
func (s *stubStore) ExpireWorkflow(_ context.Context, _ string, _ ...domain.LifecycleCommand) (*domain.WorkflowInstance, bool, error) {
	return s.cancelInstance, s.cancelTransitioned, s.cancelErr
}
func (s *stubStore) InvalidateWorkflow(_ context.Context, _ domain.InvalidateWorkflowParams) (*domain.WorkflowInstance, bool, error) {
	return s.invalidateInstance, s.invalidateTransitioned, s.invalidateErr
}
func (s *stubStore) VerifyRelease(_ context.Context, _ domain.VerifyReleaseParams) (*domain.ReleaseVerificationResult, error) {
	return s.verifyReleaseResult, s.verifyReleaseErr
}
func (s *stubStore) CreateOperatorAction(_ context.Context, p domain.CreateOperatorActionParams) (*domain.OperatorAction, bool, error) {
	s.operatorCreateParams = &p
	return s.operatorAction, s.operatorAction != nil, s.operatorActionErr
}
func (s *stubStore) GetOperatorAction(_ context.Context, _ string) (*domain.OperatorAction, error) {
	return s.operatorAction, s.operatorActionErr
}
func (s *stubStore) ListOperatorActions(_ context.Context, _ string, _ domain.ListOperatorActionsFilter) ([]*domain.OperatorAction, *domain.PaginationCursor, error) {
	return []*domain.OperatorAction{s.operatorAction}, nil, s.operatorActionErr
}
func (s *stubStore) ApproveOperatorAction(_ context.Context, _ domain.ApproveOperatorActionParams) (*domain.OperatorAction, bool, error) {
	if s.operatorApproveErr != nil {
		return nil, false, s.operatorApproveErr
	}
	return s.operatorAction, true, s.operatorActionErr
}
func (s *stubStore) RejectOperatorAction(_ context.Context, _ domain.RejectOperatorActionParams) (*domain.OperatorAction, bool, error) {
	return s.operatorAction, true, s.operatorActionErr
}
func (s *stubStore) ListParkedOutboxEvents(_ context.Context, _ int) ([]*domain.ParkedOutboxEvent, error) {
	return s.parkedEvents, s.operatorActionErr
}
func (s *stubStore) CreateEmergencyApproval(_ context.Context, p domain.CreateEmergencyApprovalParams) (*domain.EmergencyApproval, *domain.WorkflowInstance, bool, error) {
	s.emergencyCreateParams = &p
	return s.emergencyApproval, s.emergencyInstance, s.emergencyApproval != nil, s.emergencyApprovalErr
}
func (s *stubStore) GetEmergencyApproval(_ context.Context, _ string) (*domain.EmergencyApproval, error) {
	return s.emergencyApproval, s.emergencyApprovalErr
}
func (s *stubStore) ListEmergencyApprovals(_ context.Context, _ string, _ domain.ListEmergencyApprovalsFilter) ([]*domain.EmergencyApproval, *domain.PaginationCursor, error) {
	return []*domain.EmergencyApproval{s.emergencyApproval}, nil, s.emergencyApprovalErr
}
func (s *stubStore) CreateAuditEngagement(_ context.Context, _ domain.CreateAuditEngagementParams) (*domain.AuditEngagement, bool, error) {
	return s.auditEngagement, s.auditCreateCreated, s.auditCreateErr
}
func (s *stubStore) GetAuditEngagement(_ context.Context, _, _ string) (*domain.AuditEngagement, error) {
	return s.auditEngagement, s.auditGetErr
}
func (s *stubStore) SubmitAuditEngagementAcceptance(_ context.Context, _ domain.SubmitAuditEngagementAcceptanceParams) (*domain.AuditEngagement, bool, error) {
	return s.auditEngagement, s.auditSubmitChanged, s.auditSubmitErr
}
func (s *stubStore) TransitionAuditEngagement(_ context.Context, _ domain.TransitionAuditEngagementParams) (*domain.AuditEngagement, bool, error) {
	return s.auditEngagement, s.auditTransitionChanged, s.auditTransitionErr
}
func (s *stubStore) AmendAuditEngagementScope(_ context.Context, _ domain.AmendAuditEngagementScopeParams) (*domain.AuditEngagement, bool, error) {
	return s.auditEngagement, s.auditTransitionChanged, s.auditTransitionErr
}
func (s *stubStore) GetAuditEngagementCompletionGates(_ context.Context, _, _, _ string) ([]domain.CompletionGate, error) {
	return s.completionGates, s.completionGatesErr
}
func (s *stubStore) CreateAuditPlan(_ context.Context, _ domain.CreateAuditPlanParams) (*domain.AuditPlan, bool, error) {
	return s.auditPlan, s.auditPlanCreated, s.auditPlanCreateErr
}
func (s *stubStore) GetAuditPlan(_ context.Context, _, _ string) (*domain.AuditPlan, error) {
	return s.auditPlan, s.auditPlanGetErr
}
func (s *stubStore) GetAuditPlanByEngagement(_ context.Context, _, _ string) (*domain.AuditPlan, error) {
	return s.auditPlan, s.auditPlanGetErr
}
func (s *stubStore) RecordMateriality(_ context.Context, _ domain.RecordMaterialityParams) (*domain.MaterialityRecord, error) {
	return s.materialityRecord, s.materialityErr
}
func (s *stubStore) IdentifyRisk(_ context.Context, _ domain.IdentifyRiskParams) (*domain.RiskAssessment, bool, error) {
	return s.riskAssessment, s.riskCreated, s.riskCreateErr
}
func (s *stubStore) GetRiskAssessment(_ context.Context, _, _ string) (*domain.RiskAssessment, error) {
	return s.riskAssessment, s.riskGetErr
}
func (s *stubStore) ListRisksByPlan(_ context.Context, _, _ string) ([]*domain.RiskAssessment, error) {
	return s.risks, s.listRisksErr
}
func (s *stubStore) LinkAssertion(_ context.Context, _ domain.LinkAssertionParams) error {
	return s.linkAssertErr
}
func (s *stubStore) DesignAuditResponse(_ context.Context, _ domain.DesignAuditResponseParams) error {
	return s.designRespErr
}
func (s *stubStore) AssessRisk(_ context.Context, _ domain.AssessRiskParams) (*domain.RiskAssessment, bool, error) {
	return s.riskAssessment, s.assessChanged, s.assessErr
}
func (s *stubStore) MarkSignificantRisk(_ context.Context, _ domain.MarkSignificantRiskParams) (*domain.RiskAssessment, error) {
	return s.riskAssessment, s.markSigErr
}
func (s *stubStore) RecordRiskCoverage(_ context.Context, _ domain.RecordRiskCoverageParams) (*domain.RiskAssessment, bool, error) {
	return s.riskAssessment, true, nil
}
func (s *stubStore) ApprovePlan(_ context.Context, _ domain.ApprovePlanParams) (*domain.AuditPlan, bool, error) {
	return s.auditPlan, s.approveChanged, s.approvePlanErr
}
func (s *stubStore) GetAuditEngagementFieldworkGates(_ context.Context, _, _ string) (bool, bool, error) {
	return s.fieldworkPlanOK, s.fieldworkRiskOK, s.fieldworkErr
}
func (s *stubStore) CreateWorkpaper(_ context.Context, _ domain.CreateWorkpaperParams) (*domain.Workpaper, bool, error) {
	return s.workpaper, s.workpaperCreated, s.workpaperCreateErr
}
func (s *stubStore) GetWorkpaper(_ context.Context, _, _ string) (*domain.Workpaper, error) {
	return s.workpaper, s.workpaperGetErr
}
func (s *stubStore) ListWorkpapersByEngagement(_ context.Context, _, _ string) ([]*domain.Workpaper, error) {
	return s.workpapers, s.listWorkpapersErr
}
func (s *stubStore) RecordProcedure(_ context.Context, _ domain.RecordProcedureParams) error {
	return s.recordProcedureErr
}
func (s *stubStore) RecordResult(_ context.Context, _ domain.RecordResultParams) error {
	return s.recordResultErr
}
func (s *stubStore) RecordConclusion(_ context.Context, _ domain.RecordConclusionParams) error {
	return s.recordConclusionErr
}
func (s *stubStore) AddWorkpaperCrossReference(_ context.Context, _ domain.AddWorkpaperCrossReferenceParams) error {
	return s.addCrossRefErr
}
func (s *stubStore) LinkWorkpaperEvidence(_ context.Context, _ domain.LinkWorkpaperEvidenceParams) error {
	return s.linkEvidenceErr
}
func (s *stubStore) MarkWorkpaperPrepared(_ context.Context, _ domain.MarkWorkpaperPreparedParams) (*domain.Workpaper, bool, error) {
	return s.workpaper, s.markPreparedChanged, s.markPreparedErr
}
func (s *stubStore) LockWorkpaper(_ context.Context, _ domain.LockWorkpaperParams) (*domain.Workpaper, bool, error) {
	return s.workpaper, s.lockChanged, s.lockErr
}
func (s *stubStore) AddPostLockAddendum(_ context.Context, _ domain.AddPostLockAddendumParams) (*domain.WorkpaperAddendum, error) {
	return s.addendum, s.addendumErr
}
func (s *stubStore) GetAuditEngagementRequiredWorkpapersLocked(_ context.Context, _, _ string) (bool, error) {
	return s.workpapersLockedOK, s.workpapersLockedErr
}
func (s *stubStore) OpenReview(_ context.Context, _ domain.OpenReviewParams) (*domain.ReviewScope, bool, error) {
	return s.reviewScope, s.reviewScopeCreated, s.openReviewErr
}
func (s *stubStore) GetReviewScope(_ context.Context, _, _ string) (*domain.ReviewScope, error) {
	return s.reviewScope, s.reviewScopeGetErr
}
func (s *stubStore) AssignReviewer(_ context.Context, _ domain.AssignReviewerParams) (*domain.ReviewAssignment, error) {
	return s.reviewAssignment, s.assignReviewerErr
}
func (s *stubStore) RaiseReviewNote(_ context.Context, _ domain.RaiseReviewNoteParams) (*domain.ReviewNote, error) {
	return s.reviewNote, s.raiseNoteErr
}
func (s *stubStore) RespondToReviewNote(_ context.Context, _ domain.RespondToReviewNoteParams) (*domain.ReviewNote, error) {
	return s.reviewNote, s.respondNoteErr
}
func (s *stubStore) ResolveReviewNote(_ context.Context, _ domain.ResolveReviewNoteParams) (*domain.ReviewNote, error) {
	return s.reviewNote, s.resolveNoteErr
}
func (s *stubStore) SignOff(_ context.Context, _ domain.SignOffParams) (*domain.SignOff, error) {
	return s.signOff, s.signOffErr
}
func (s *stubStore) WithdrawSignOff(_ context.Context, _ domain.WithdrawSignOffParams) (*domain.SignOff, error) {
	return s.signOff, s.withdrawSignOffErr
}
func (s *stubStore) StartQualityReview(_ context.Context, _ domain.StartQualityReviewParams) (*domain.QualityReviewRecord, bool, error) {
	return s.qualityReview, s.qualityCreated, s.startQualityErr
}
func (s *stubStore) CompleteQualityReview(_ context.Context, _ domain.CompleteQualityReviewParams) (*domain.QualityReviewRecord, bool, error) {
	return s.qualityReview, false, s.completeQualityErr
}
func (s *stubStore) GetAuditEngagementReportGates(_ context.Context, _, _ string) (bool, bool, error) {
	return s.reportSignOffsOK, s.reportNotesOK, s.reportGatesErr
}

// ── stub publisher ───────────────────────────────────────────────────────────

type stubPublisher struct {
	startedCalls     int
	grantedCalls     int
	rejectedCalls    int
	escalatedCalls   int
	completedCalls   int
	invalidatedCalls int
	auditEvents      []string
}

func (p *stubPublisher) PublishWorkflowStarted(_ context.Context, _ domain.WorkflowInstance) error {
	p.startedCalls++
	return nil
}
func (p *stubPublisher) PublishApprovalGranted(_ context.Context, _ domain.WorkflowInstance, _ domain.WorkflowStage, _ string) error {
	p.grantedCalls++
	return nil
}
func (p *stubPublisher) PublishApprovalRejected(_ context.Context, _ domain.WorkflowInstance, _ domain.WorkflowStage, _ string) error {
	p.rejectedCalls++
	return nil
}
func (p *stubPublisher) PublishWorkflowEscalated(_ context.Context, _ domain.WorkflowInstance, _ string) error {
	p.escalatedCalls++
	return nil
}
func (p *stubPublisher) PublishWorkflowCompleted(_ context.Context, _ domain.WorkflowInstance, _ string) error {
	p.completedCalls++
	return nil
}
func (p *stubPublisher) PublishWorkflowInvalidated(_ context.Context, _ domain.WorkflowInstance, _ string) error {
	p.invalidatedCalls++
	return nil
}
func (p *stubPublisher) PublishAuditEngagementEvent(_ context.Context, eventType string, _ domain.AuditEngagement, _, _ string) error {
	p.auditEvents = append(p.auditEvents, eventType)
	return nil
}

// ── stub authz client ────────────────────────────────────────────────────────

// stubAuthz records the action_type and resource owner of every CheckAllowed
// call, so a test can assert which permission a route actually asked for.
type stubAuthz struct {
	err    error
	asked  []string
	owners []string
	// entities records the legal_entity_id every check was asked at, so a
	// test can pin platform-scope ops to the PLATFORM sentinel.
	entities []string
	// approvals counts CheckApprovalAllowed calls (WORKFLOW_APPROVE).
	approvals int
	// emergencySessions records the break-glass session of every
	// CheckEmergency; emergencyBasis overrides the granted basis.
	emergencySessions []string
	emergencyBasis    string
	// denyApprover: CheckApprovalAllowed refuses this one principal.
	denyApprover string
}

func (a *stubAuthz) CheckApprovalAllowed(_ context.Context, approver, legalEntityID, _ string, _ map[string]string) (domain.ActionAuthority, error) {
	a.entities = append(a.entities, legalEntityID)
	a.approvals++
	if a.denyApprover != "" && approver == a.denyApprover {
		return domain.ActionAuthority{}, domain.ErrAuthorizationDenied
	}
	return domain.ActionAuthority{AccessDecisionID: "ad-1", Basis: "role"}, a.err
}
func (a *stubAuthz) CheckAllowed(_ context.Context, _, legalEntityID, action, owner string) error {
	a.asked = append(a.asked, action)
	a.owners = append(a.owners, owner)
	a.entities = append(a.entities, legalEntityID)
	return a.err
}
func (a *stubAuthz) CheckAllowedWithAuthority(ctx context.Context, principalID, legalEntityID, action, owner string) (domain.ActionAuthority, error) {
	if err := a.CheckAllowed(ctx, principalID, legalEntityID, action, owner); err != nil {
		return domain.ActionAuthority{}, err
	}
	return domain.ActionAuthority{AccessDecisionID: "ad-lifecycle", Basis: "role"}, nil
}
func (a *stubAuthz) CheckDelegation(_ context.Context, _, _, _ string) (domain.ActionAuthority, error) {
	return domain.ActionAuthority{Basis: "delegated:from=approver", DelegationID: "del-1"}, a.err
}
func (a *stubAuthz) CheckEmergency(_ context.Context, _, legalEntityID, action, _, sessionID string, _ map[string]string) (domain.ActionAuthority, error) {
	a.asked = append(a.asked, action)
	a.entities = append(a.entities, legalEntityID)
	a.emergencySessions = append(a.emergencySessions, sessionID)
	if a.err != nil {
		return domain.ActionAuthority{}, a.err
	}
	basis := a.emergencyBasis
	if basis == "" {
		basis = "break_glass:session=" + sessionID + ":incident=INC-1"
	}
	return domain.ActionAuthority{AccessDecisionID: "ad-emergency", Basis: basis}, nil
}

type stubDocuments struct {
	version int
	err     error
}

func (d *stubDocuments) VerifyDocument(_ context.Context, _, _, _, _, _ string) (int, error) {
	if d.version == 0 && d.err == nil {
		return 1, nil
	}
	return d.version, d.err
}

func newTestRouter(s *stubStore) chi.Router {
	return newTestRouterFull(s, &stubPublisher{}, &stubAuthz{})
}

func newTestRouterFull(s *stubStore, p *stubPublisher, a *stubAuthz) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(s, p, a, &stubDocuments{}, zap.NewNop())
	handler.RegisterRoutes(r, h)
	return r
}

// scoped adds a verified X-Tenant-Id (read into context by
// svcmiddleware.TenantContext) and nothing else — for tests about the tenant
// check itself. Every route also needs a principal (scopedAs).
func scoped(req *http.Request) *http.Request {
	req.Header.Set("X-Tenant-Id", "11111111-1111-4111-8111-111111111111")
	return req
}

// scopedAs adds both a verified X-Tenant-Id and X-Principal-Id — for
// mutation routes, which require both. It also adds If-Match: "v1" for
// optimistic concurrency on mutation routes.
func scopedAs(req *http.Request, principalID string) *http.Request {
	req.Header.Set("X-Tenant-Id", "11111111-1111-4111-8111-111111111111")
	req.Header.Set("X-Principal-Id", principalID)
	req.Header.Set("If-Match", `"v1"`)
	return req
}

func validCreateBody() string {
	return `{"tenant_id":"11111111-1111-4111-8111-111111111111","legal_entity_id":"22222222-2222-4222-8222-222222222222","workflow_type":"PURCHASE_APPROVAL","initiated_by":"requester-1","stages":[{"approver_principal_id":"approver-1"},{"approver_principal_id":"approver-2"}]}`
}

// ── CreateWorkflow ───────────────────────────────────────────────────────────

func TestCreateWorkflow_Created(t *testing.T) {
	store := &stubStore{
		instance: &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, WorkflowStatus: "PENDING", RowVersion: 1},
		stages:   []*domain.WorkflowStage{{WorkflowStageID: "s-1", StageOrder: 1}, {WorkflowStageID: "s-2", StageOrder: 2}},
	}
	pub := &stubPublisher{}
	r := newTestRouterFull(store, pub, &stubAuthz{})

	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows", bytes.NewBufferString(validCreateBody())), "requester-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	// Direct synchronous publishing has been eliminated per Requirement 6:
	// events are durably queued by the transactional outbox inside the store transaction.
	if pub.startedCalls != 0 {
		t.Errorf("expected no direct synchronous publishing from handler, got %d", pub.startedCalls)
	}
}

func TestCreateWorkflow_NoStages(t *testing.T) {
	r := newTestRouter(&stubStore{})

	body := `{"tenant_id":"11111111-1111-4111-8111-111111111111","legal_entity_id":"22222222-2222-4222-8222-222222222222","workflow_type":"PURCHASE_APPROVAL","stages":[]}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows", bytes.NewBufferString(body)), "requester-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestCreateWorkflow_MissingField(t *testing.T) {
	r := newTestRouter(&stubStore{})

	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows", bytes.NewBufferString(`{}`)), "requester-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestCreateWorkflow_NoPrincipal_Refused(t *testing.T) {
	r := newTestRouter(&stubStore{})

	req := scoped(httptest.NewRequest(http.MethodPost, "/v1/workflows", bytes.NewBufferString(validCreateBody())))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with no X-Principal-Id, got %d", w.Code)
	}
}

func TestCreateWorkflow_NoTenantScope_Refused(t *testing.T) {
	r := newTestRouter(&stubStore{})

	req := httptest.NewRequest(http.MethodPost, "/v1/workflows", bytes.NewBufferString(validCreateBody()))
	req.Header.Set("X-Principal-Id", "requester-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with no X-Tenant-Id, got %d", w.Code)
	}
}

// TestCreateWorkflow_ForeignTenantBody_Refused proves the fix: before it,
// any caller could create a workflow attributed to any tenant just by
// naming it in the body.
func TestCreateWorkflow_ForeignTenantBody_Refused(t *testing.T) {
	r := newTestRouter(&stubStore{})

	body := `{"tenant_id":"other-tenant","legal_entity_id":"22222222-2222-4222-8222-222222222222","workflow_type":"PURCHASE_APPROVAL","stages":[{"approver_principal_id":"approver-1"}]}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows", bytes.NewBufferString(body)), "requester-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 creating a workflow in another tenant, got %d: %s", w.Code, w.Body.String())
	}
}

// TestCreateWorkflow_InitiatorAsApprover_Rejected enforces Segregation of
// Duties (docs/original_doc/zoiko_suite_doc1.txt §12.3) at creation time:
// a workflow's initiator may not be listed as an approver in any stage.
func TestCreateWorkflow_InitiatorAsApprover_Rejected(t *testing.T) {
	r := newTestRouter(&stubStore{})

	body := `{"tenant_id":"11111111-1111-4111-8111-111111111111","legal_entity_id":"22222222-2222-4222-8222-222222222222","workflow_type":"PURCHASE_APPROVAL","stages":[{"approver_principal_id":"approver-1"},{"approver_principal_id":"requester-1"}]}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows", bytes.NewBufferString(body)), "requester-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", w.Code, w.Body.String())
	}
}

// ── SubmitAction ─────────────────────────────────────────────────────────────

func TestSubmitAction_Approved_PublishesGrantedOnly_WhenNotFinalStage(t *testing.T) {
	store := &stubStore{
		findInstance:       &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, LegalEntityID: "22222222-2222-4222-8222-222222222222", WorkflowStatus: "PENDING", RowVersion: 1},
		currentStage:       &domain.WorkflowStage{StageOrder: 1, ApproverPrincipalID: "approver-1"},
		submitInstance:     &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, WorkflowStatus: "PENDING", RowVersion: 1},
		submitStage:        &domain.WorkflowStage{StageOrder: 1, StageStatus: "APPROVED"},
		submitTransitioned: true,
	}
	pub := &stubPublisher{}
	r := newTestRouterFull(store, pub, &stubAuthz{})

	body := `{"action":"APPROVE"}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testWorkflowID+"/actions", bytes.NewBufferString(body)), "approver-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	// Direct synchronous publishing has been eliminated per Requirement 6:
	// events are durably queued by the transactional outbox inside the store transaction.
	if pub.grantedCalls != 0 || pub.completedCalls != 0 {
		t.Errorf("expected no direct synchronous publishing from handler, got granted=%d completed=%d", pub.grantedCalls, pub.completedCalls)
	}
}

func TestSubmitAction_FinalApprove_PublishesCompleted(t *testing.T) {
	store := &stubStore{
		findInstance:       &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, LegalEntityID: "22222222-2222-4222-8222-222222222222", WorkflowStatus: "PENDING", RowVersion: 1},
		currentStage:       &domain.WorkflowStage{StageOrder: 2, ApproverPrincipalID: "approver-2"},
		submitInstance:     &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, WorkflowStatus: "APPROVED", RowVersion: 1},
		submitStage:        &domain.WorkflowStage{StageOrder: 2, StageStatus: "APPROVED"},
		submitTransitioned: true,
	}
	pub := &stubPublisher{}
	r := newTestRouterFull(store, pub, &stubAuthz{})

	body := `{"action":"APPROVE"}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testWorkflowID+"/actions", bytes.NewBufferString(body)), "approver-2")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var response struct {
		DecisionID string `json:"decision_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.DecisionID == "" {
		t.Fatalf("expected the committed decision's ledger id in the response, got %q (err %v): %s", response.DecisionID, err, w.Body.String())
	}
	// Direct synchronous publishing has been eliminated per Requirement 6:
	// events are durably queued by the transactional outbox inside the store transaction.
	if pub.grantedCalls != 0 || pub.completedCalls != 0 {
		t.Errorf("expected no direct synchronous publishing from handler, got granted=%d completed=%d", pub.grantedCalls, pub.completedCalls)
	}
}

func TestSubmitAction_IdempotentNoOp_DoesNotRepublish(t *testing.T) {
	store := &stubStore{
		findInstance:       &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, LegalEntityID: "22222222-2222-4222-8222-222222222222", WorkflowStatus: "PENDING", RowVersion: 1},
		currentStage:       &domain.WorkflowStage{StageOrder: 1, ApproverPrincipalID: "approver-1"},
		submitInstance:     &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, WorkflowStatus: "PENDING", RowVersion: 1},
		submitStage:        &domain.WorkflowStage{StageOrder: 1, StageStatus: "APPROVED"},
		submitTransitioned: false,
	}
	pub := &stubPublisher{}
	r := newTestRouterFull(store, pub, &stubAuthz{})

	body := `{"action":"APPROVE"}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testWorkflowID+"/actions", bytes.NewBufferString(body)), "approver-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if pub.grantedCalls != 0 {
		t.Errorf("expected no publish on idempotent no-op, got %d", pub.grantedCalls)
	}
}

func TestSubmitAction_AuthorizationDenied_Returns403_NeverTouchesStore(t *testing.T) {
	store := &stubStore{
		findInstance: &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, LegalEntityID: "22222222-2222-4222-8222-222222222222", WorkflowStatus: "PENDING", RowVersion: 1},
		currentStage: &domain.WorkflowStage{StageOrder: 1, ApproverPrincipalID: "approver-1"},
		submitErr:    domain.ErrWorkflowNotFound, // would only be hit if SubmitAction were called
	}
	r := newTestRouterFull(store, &stubPublisher{}, &stubAuthz{err: domain.ErrAuthorizationDenied})

	body := `{"action":"APPROVE"}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testWorkflowID+"/actions", bytes.NewBufferString(body)), "approver-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", w.Code, w.Body.String())
	}
}

func TestSubmitAction_AuthorizationServiceUnavailable_FailsClosed(t *testing.T) {
	store := &stubStore{
		findInstance: &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, LegalEntityID: "22222222-2222-4222-8222-222222222222", WorkflowStatus: "PENDING", RowVersion: 1},
		currentStage: &domain.WorkflowStage{StageOrder: 1, ApproverPrincipalID: "approver-1"},
	}
	r := newTestRouterFull(store, &stubPublisher{}, &stubAuthz{err: domain.ErrAuthorizationServiceUnavailable})

	body := `{"action":"APPROVE"}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testWorkflowID+"/actions", bytes.NewBufferString(body)), "approver-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 (fail-closed), got %d", w.Code)
	}
}

func TestSubmitAction_WrongApprover(t *testing.T) {
	store := &stubStore{
		findInstance: &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, LegalEntityID: "22222222-2222-4222-8222-222222222222", WorkflowStatus: "PENDING", RowVersion: 1},
		currentStage: &domain.WorkflowStage{StageOrder: 1, ApproverPrincipalID: "approver-1"},
		submitErr:    domain.ErrWrongApprover,
	}
	r := newTestRouterFull(store, &stubPublisher{}, &stubAuthz{})

	body := `{"action":"APPROVE"}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testWorkflowID+"/actions", bytes.NewBufferString(body)), "someone-else")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", w.Code)
	}
}

// TestSubmitAction_InitiatorSelfApproval_Forbidden enforces Segregation of
// Duties (docs/original_doc/zoiko_suite_doc1.txt §12.3) as defense-in-depth
// at decision time: even if the workflow's initiator was (hypothetically,
// via a path that bypasses CreateWorkflow's validation) recorded as the
// assigned approver for the current stage, they must still be rejected.
func TestSubmitAction_InitiatorSelfApproval_Forbidden(t *testing.T) {
	store := &stubStore{
		findInstance: &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, LegalEntityID: "22222222-2222-4222-8222-222222222222", WorkflowStatus: "PENDING", InitiatedBy: "requester-1", RowVersion: 1},
		currentStage: &domain.WorkflowStage{StageOrder: 1, ApproverPrincipalID: "requester-1"},
		submitErr:    domain.ErrWorkflowNotFound, // would only be hit if SubmitAction were called
	}
	r := newTestRouterFull(store, &stubPublisher{}, &stubAuthz{})

	// requester-1 is the workflow's initiator, submitting as though they
	// were the assigned approver for the current stage.
	body := `{"action":"APPROVE"}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testWorkflowID+"/actions", bytes.NewBufferString(body)), "requester-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", w.Code, w.Body.String())
	}
}

func TestSubmitAction_InvalidAction(t *testing.T) {
	store := &stubStore{findInstance: &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, LegalEntityID: "22222222-2222-4222-8222-222222222222", WorkflowStatus: "PENDING", RowVersion: 1}}
	r := newTestRouter(store)

	body := `{"action":"MAYBE"}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testWorkflowID+"/actions", bytes.NewBufferString(body)), "approver-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestSubmitAction_IllegalTransitionEdge_NegativeControl(t *testing.T) {
	// Negative Control per ZS-STATE-001 §4 step 4 & §18 T-01:
	// Attempt an illegal transition edge: CANCELLED -> APPROVE (target APPROVED).
	// Terminal state cannot be transitioned forward.
	store := &stubStore{
		findInstance: &domain.WorkflowInstance{
			WorkflowInstanceID: testCancelledID,
			LegalEntityID:      "22222222-2222-4222-8222-222222222222",
			WorkflowStatus:     "CANCELLED",
			RowVersion:         1,
		},
		currentStage: &domain.WorkflowStage{StageOrder: 1, ApproverPrincipalID: "approver-1"},
	}
	r := newTestRouterFull(store, &stubPublisher{}, &stubAuthz{})

	body := `{"action":"APPROVE"}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testCancelledID+"/actions", bytes.NewBufferString(body)), "approver-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for illegal edge CANCELLED -> APPROVED, got %d: %s", w.Code, w.Body.String())
	}

	var resp map[string]any
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response JSON: %v", err)
	}

	if resp["code"] != "invalid_transition" {
		t.Errorf("expected error = 'invalid_transition', got %v", resp["code"])
	}
	// Assert mapped to canonical governed reason code from envelope/reason.go
	if resp["reason_code"] != string(svcenvelope.ReasonRejectPolicyNotMet) {
		t.Errorf("expected reason_code = %q, got %v", svcenvelope.ReasonRejectPolicyNotMet, resp["reason_code"])
	}
	if resp["reason_family"] != string(svcenvelope.ReasonFamilyReject) {
		t.Errorf("expected reason_family = %q, got %v", svcenvelope.ReasonFamilyReject, resp["reason_family"])
	}
	if resp["exception_class"] != string(svcenvelope.ExceptionClassBusinessRule) {
		t.Errorf("expected exception_class = %q, got %v", svcenvelope.ExceptionClassBusinessRule, resp["exception_class"])
	}
}

// ── Escalate / Cancel ────────────────────────────────────────────────────────

func TestEscalateWorkflow_InvalidTransition(t *testing.T) {
	store := &stubStore{
		findInstance: &domain.WorkflowInstance{
			WorkflowInstanceID: testWorkflowID,
			TenantID:           "11111111-1111-4111-8111-111111111111",
			LegalEntityID:      "22222222-2222-4222-8222-222222222222",
			WorkflowStatus:     "APPROVED",
			RowVersion:         1,
		},
		escalateErr: domain.ErrInvalidTransition,
	}
	r := newTestRouterFull(store, &stubPublisher{}, &stubAuthz{})

	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testWorkflowID+"/escalate", nil), "admin-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d", w.Code)
	}
}

func TestCancelWorkflow_Success(t *testing.T) {
	store := &stubStore{
		findInstance: &domain.WorkflowInstance{
			WorkflowInstanceID: testWorkflowID,
			TenantID:           "11111111-1111-4111-8111-111111111111",
			LegalEntityID:      "22222222-2222-4222-8222-222222222222",
			WorkflowStatus:     "PENDING",
			RowVersion:         1,
		},
		cancelInstance:     &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, WorkflowStatus: "CANCELLED", RowVersion: 1},
		cancelTransitioned: true,
	}
	pub := &stubPublisher{}
	r := newTestRouterFull(store, pub, &stubAuthz{})

	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testWorkflowID+"/cancel", nil), "admin-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var got map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got["workflow_status"] != "CANCELLED" {
		t.Errorf("expected CANCELLED, got %v", got["workflow_status"])
	}
}

// ── GetNextApprover ──────────────────────────────────────────────────────────

func TestGetNextApprover_NotFound(t *testing.T) {
	store := &stubStore{findErr: domain.ErrWorkflowNotFound, currentStageErr: domain.ErrWorkflowNotFound}
	r := newTestRouter(store)

	req := scopedAs(httptest.NewRequest(http.MethodGet, "/v1/workflows/"+testWorkflowID+"/next-approver", nil), "reader-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

func TestGetNextApprover_Found(t *testing.T) {
	store := &stubStore{findInstance: &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, WorkflowStatus: "PENDING", InitiatedBy: "requester-1", RowVersion: 1}, currentStage: &domain.WorkflowStage{StageOrder: 1, ApproverPrincipalID: "approver-1"}}
	r := newTestRouter(store)

	req := scopedAs(httptest.NewRequest(http.MethodGet, "/v1/workflows/"+testWorkflowID+"/next-approver", nil), "reader-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestGetNextApprover_NoTenantScope_Refused(t *testing.T) {
	r := newTestRouter(&stubStore{})

	req := httptest.NewRequest(http.MethodGet, "/v1/workflows/"+testWorkflowID+"/next-approver", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with no X-Tenant-Id, got %d", w.Code)
	}
}

// ── GetWorkflow ──────────────────────────────────────────────────────────────
// Had zero test coverage of any kind before this fix.

func TestGetWorkflow_Found(t *testing.T) {
	store := &stubStore{
		findInstance: &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, WorkflowStatus: "PENDING", RowVersion: 1},
		stages:       []*domain.WorkflowStage{{WorkflowStageID: "s-1", StageOrder: 1}},
	}
	r := newTestRouter(store)

	req := scopedAs(httptest.NewRequest(http.MethodGet, "/v1/workflows/"+testWorkflowID, nil), "reader-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
}

func TestGetWorkflow_NoTenantScope_Refused(t *testing.T) {
	r := newTestRouter(&stubStore{})

	req := httptest.NewRequest(http.MethodGet, "/v1/workflows/"+testWorkflowID, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with no X-Tenant-Id, got %d", w.Code)
	}
}

// ── Subject Binding Tests ───────────────────────────────────────────────────

func validSubjectFingerprint() string {
	b := svcenvelope.NewFingerprintBuilder()
	b.Set("invoice_id", "inv-100")
	b.SetAmount("total", 1250.50, "USD")
	return b.Build()
}

func TestCreateWorkflow_WithSubjectBinding_Success(t *testing.T) {
	fp := validSubjectFingerprint()
	subjType := "SUPPLIER_INVOICE"
	subjID := "inv-100"
	subjVer := 1

	store := &stubStore{
		instance: &domain.WorkflowInstance{
			WorkflowInstanceID: testWorkflowID2,
			WorkflowStatus:     domain.WorkflowStatusPending,
			SubjectType:        &subjType,
			SubjectID:          &subjID,
			SubjectVersion:     &subjVer,
			SubjectFingerprint: &fp,
			RowVersion:         1,
		},
		stages: []*domain.WorkflowStage{{WorkflowStageID: "s-1", StageOrder: 1}},
	}
	r := newTestRouter(store)

	body := fmt.Sprintf(`{
		"tenant_id":"11111111-1111-4111-8111-111111111111",
		"legal_entity_id":"22222222-2222-4222-8222-222222222222",
		"workflow_type":"INVOICE_APPROVAL",
		"subject_type":"%s",
		"subject_id":"%s",
		"subject_version":1,
		"subject_fingerprint":"%s",
		"stages":[{"approver_principal_id":"approver-1"}]
	}`, subjType, subjID, fp)

	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows", bytes.NewBufferString(body)), "requester-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 created, got %d: %s", w.Code, w.Body.String())
	}
}

func TestCreateWorkflow_InvalidFingerprint_BadRequest(t *testing.T) {
	r := newTestRouter(&stubStore{})

	body := `{
		"tenant_id":"11111111-1111-4111-8111-111111111111",
		"legal_entity_id":"22222222-2222-4222-8222-222222222222",
		"workflow_type":"INVOICE_APPROVAL",
		"subject_type":"SUPPLIER_INVOICE",
		"subject_id":"inv-100",
		"subject_fingerprint":"md5:invalid-format",
		"stages":[{"approver_principal_id":"approver-1"}]
	}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows", bytes.NewBufferString(body)), "requester-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid fingerprint, got %d: %s", w.Code, w.Body.String())
	}
}

func TestCreateWorkflow_NegativeSubjectVersion_BadRequest(t *testing.T) {
	r := newTestRouter(&stubStore{})

	body := `{
		"tenant_id":"11111111-1111-4111-8111-111111111111",
		"legal_entity_id":"22222222-2222-4222-8222-222222222222",
		"workflow_type":"INVOICE_APPROVAL",
		"subject_version":-1,
		"stages":[{"approver_principal_id":"approver-1"}]
	}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows", bytes.NewBufferString(body)), "requester-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for negative subject version, got %d: %s", w.Code, w.Body.String())
	}
}

func TestCreateWorkflow_MissingSubjectField_BadRequest(t *testing.T) {
	r := newTestRouter(&stubStore{})

	// Has subject_type but missing subject_id
	body := `{
		"tenant_id":"11111111-1111-4111-8111-111111111111",
		"legal_entity_id":"22222222-2222-4222-8222-222222222222",
		"workflow_type":"INVOICE_APPROVAL",
		"subject_type":"SUPPLIER_INVOICE",
		"stages":[{"approver_principal_id":"approver-1"}]
	}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows", bytes.NewBufferString(body)), "requester-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for partial subject identity, got %d: %s", w.Code, w.Body.String())
	}
}

// ── InvalidateWorkflow Tests ────────────────────────────────────────────────

func TestInvalidateWorkflow_Pending_Success(t *testing.T) {
	fp := validSubjectFingerprint()
	subjType := "SUPPLIER_INVOICE"
	subjID := "inv-1"
	code := "CONTROL_FAILURE"

	store := &stubStore{
		findInstance: &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, TenantID: "11111111-1111-4111-8111-111111111111", LegalEntityID: "22222222-2222-4222-8222-222222222222", WorkflowStatus: "PENDING", InitiatedBy: "requester-1", RowVersion: 1},
		invalidateInstance: &domain.WorkflowInstance{
			WorkflowInstanceID:     testWorkflowID,
			WorkflowStatus:         domain.WorkflowStatusInvalidated,
			SubjectType:            &subjType,
			SubjectID:              &subjID,
			SubjectFingerprint:     &fp,
			InvalidationReasonCode: &code,
		},
		invalidateTransitioned: true,
	}
	pub := &stubPublisher{}
	r := newTestRouterFull(store, pub, &stubAuthz{})

	body := `{"reason_code":"CONTROL_FAILURE","narrative":"material vendor bank account changed"}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testWorkflowID+"/invalidate", bytes.NewBufferString(body)), "admin-1")
	req.Header.Set("X-Expected-Version", "1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	// Direct synchronous publishing has been eliminated per Requirement 6:
	// events are durably queued by the transactional outbox inside the store transaction.
	if pub.invalidatedCalls != 0 {
		t.Errorf("expected no direct synchronous publishing from handler, got %d", pub.invalidatedCalls)
	}
}

func TestInvalidateWorkflow_Approved_Success(t *testing.T) {
	code := "CANCEL_CUSTOMER_REQUEST"
	store := &stubStore{
		findInstance: &domain.WorkflowInstance{WorkflowInstanceID: testApprovedID, TenantID: "11111111-1111-4111-8111-111111111111", LegalEntityID: "22222222-2222-4222-8222-222222222222", WorkflowStatus: "APPROVED", InitiatedBy: "requester-1", RowVersion: 1},
		invalidateInstance: &domain.WorkflowInstance{
			WorkflowInstanceID:     testApprovedID,
			WorkflowStatus:         domain.WorkflowStatusInvalidated,
			InvalidationReasonCode: &code,
		},
		invalidateTransitioned: true,
	}
	pub := &stubPublisher{}
	r := newTestRouterFull(store, pub, &stubAuthz{})

	body := `{"reason_code":"CANCEL_CUSTOMER_REQUEST"}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testApprovedID+"/invalidate", bytes.NewBufferString(body)), "admin-1")
	req.Header.Set("X-Expected-Version", "1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	// Direct synchronous publishing has been eliminated per Requirement 6:
	// events are durably queued by the transactional outbox inside the store transaction.
	if pub.invalidatedCalls != 0 {
		t.Errorf("expected no direct synchronous publishing from handler, got %d", pub.invalidatedCalls)
	}
}

func TestInvalidateWorkflow_IdempotentReplay_DoesNotRepublish(t *testing.T) {
	code := "CONTROL_FAILURE"
	store := &stubStore{
		// PENDING when the handler read it; an identical invalidate committed
		// in between, so the store reports no transition.
		findInstance: &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, TenantID: "11111111-1111-4111-8111-111111111111", LegalEntityID: "22222222-2222-4222-8222-222222222222", WorkflowStatus: "PENDING", InitiatedBy: "requester-1", RowVersion: 1},
		invalidateInstance: &domain.WorkflowInstance{
			WorkflowInstanceID:     testWorkflowID,
			WorkflowStatus:         domain.WorkflowStatusInvalidated,
			InvalidationReasonCode: &code,
		},
		invalidateTransitioned: false, // already invalidated
	}
	pub := &stubPublisher{}
	r := newTestRouterFull(store, pub, &stubAuthz{})

	body := `{"reason_code":"CONTROL_FAILURE"}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testWorkflowID+"/invalidate", bytes.NewBufferString(body)), "admin-1")
	req.Header.Set("X-Expected-Version", "1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if pub.invalidatedCalls != 0 {
		t.Errorf("expected no publish on idempotent replay, got %d", pub.invalidatedCalls)
	}
}

func TestInvalidateWorkflow_InvalidReasonCode_BadRequest(t *testing.T) {
	r := newTestRouter(&stubStore{})

	body := `{"reason_code":"NON_GOVERNED_CUSTOM_REASON"}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testWorkflowID+"/invalidate", bytes.NewBufferString(body)), "admin-1")
	req.Header.Set("X-Expected-Version", "1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for ungoverned reason code, got %d: %s", w.Code, w.Body.String())
	}
}

func TestInvalidateWorkflow_MissingReasonCode_BadRequest(t *testing.T) {
	r := newTestRouter(&stubStore{})

	body := `{"narrative":"missing reason code"}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testWorkflowID+"/invalidate", bytes.NewBufferString(body)), "admin-1")
	req.Header.Set("X-Expected-Version", "1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing reason code, got %d: %s", w.Code, w.Body.String())
	}
}

func TestInvalidateWorkflow_TerminalState_Conflict(t *testing.T) {
	store := &stubStore{
		findInstance:  &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, TenantID: "11111111-1111-4111-8111-111111111111", LegalEntityID: "22222222-2222-4222-8222-222222222222", WorkflowStatus: "PENDING", InitiatedBy: "requester-1", RowVersion: 1},
		invalidateErr: domain.ErrInvalidTransition,
	}
	r := newTestRouter(store)

	body := `{"reason_code":"CONTROL_FAILURE"}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testWorkflowID+"/invalidate", bytes.NewBufferString(body)), "admin-1")
	req.Header.Set("X-Expected-Version", "1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 conflict, got %d: %s", w.Code, w.Body.String())
	}

	var resp map[string]any
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response JSON: %v", err)
	}
	if resp["reason_code"] != string(svcenvelope.ReasonRejectPolicyNotMet) {
		t.Errorf("expected reason_code = %q, got %v", svcenvelope.ReasonRejectPolicyNotMet, resp["reason_code"])
	}
	if resp["reason_family"] != string(svcenvelope.ReasonFamilyReject) {
		t.Errorf("expected reason_family = %q, got %v", svcenvelope.ReasonFamilyReject, resp["reason_family"])
	}
}

// ── VerifyRelease Tests ─────────────────────────────────────────────────────

func TestVerifyRelease_ApprovedMatching_CanRelease(t *testing.T) {
	fp := validSubjectFingerprint()
	store := &stubStore{
		findInstance: &domain.WorkflowInstance{WorkflowInstanceID: testApprovedID, TenantID: "11111111-1111-4111-8111-111111111111", LegalEntityID: "22222222-2222-4222-8222-222222222222", WorkflowStatus: "APPROVED", InitiatedBy: "requester-1", RowVersion: 1},
		verifyReleaseResult: &domain.ReleaseVerificationResult{
			WorkflowInstanceID: testApprovedID,
			CanRelease:         true,
			Status:             "VALID",
			WorkflowStatus:     domain.WorkflowStatusApproved,
			SubjectFingerprint: &fp,
		},
	}
	r := newTestRouter(store)

	body := fmt.Sprintf(`{"current_subject_fingerprint":"%s","expected_subject_version":1}`, fp)
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testApprovedID+"/verify-release", bytes.NewBufferString(body)), "approver-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
	}
	var res domain.ReleaseVerificationResult
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	if !res.CanRelease || res.Status != "VALID" {
		t.Errorf("expected can_release=true, got %+v", res)
	}
}

func TestVerifyRelease_FingerprintMismatch_Conflict(t *testing.T) {
	reason := domain.ErrSubjectFingerprintMismatch.Error()
	store := &stubStore{
		findInstance: &domain.WorkflowInstance{WorkflowInstanceID: testApprovedID, TenantID: "11111111-1111-4111-8111-111111111111", LegalEntityID: "22222222-2222-4222-8222-222222222222", WorkflowStatus: "APPROVED", InitiatedBy: "requester-1", RowVersion: 1},
		verifyReleaseResult: &domain.ReleaseVerificationResult{
			WorkflowInstanceID: testApprovedID,
			CanRelease:         false,
			Status:             "INVALID",
			Reason:             &reason,
			WorkflowStatus:     domain.WorkflowStatusApproved,
		},
	}
	r := newTestRouter(store)

	// Caller presents modified fingerprint
	liveFp := validSubjectFingerprint()
	body := fmt.Sprintf(`{"current_subject_fingerprint":"%s"}`, liveFp)
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testApprovedID+"/verify-release", bytes.NewBufferString(body)), "approver-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on mismatch, got %d: %s", w.Code, w.Body.String())
	}
	var res domain.ReleaseVerificationResult
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	if res.CanRelease || res.Status != "INVALID" {
		t.Errorf("expected can_release=false and status=INVALID, got %+v", res)
	}
}

func TestVerifyRelease_UnboundSubject_FailsSafely(t *testing.T) {
	reason := domain.ErrWorkflowUnboundSubject.Error()
	store := &stubStore{
		findInstance: &domain.WorkflowInstance{WorkflowInstanceID: testLegacyID, TenantID: "11111111-1111-4111-8111-111111111111", LegalEntityID: "22222222-2222-4222-8222-222222222222", WorkflowStatus: "APPROVED", InitiatedBy: "requester-1", RowVersion: 1},
		verifyReleaseResult: &domain.ReleaseVerificationResult{
			WorkflowInstanceID: testLegacyID,
			CanRelease:         false,
			Status:             "INVALID",
			Reason:             &reason,
			WorkflowStatus:     domain.WorkflowStatusApproved,
		},
	}
	r := newTestRouter(store)

	body := fmt.Sprintf(`{"current_subject_fingerprint":"%s"}`, validSubjectFingerprint())
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testLegacyID+"/verify-release", bytes.NewBufferString(body)), "approver-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for unbound subject, got %d", w.Code)
	}
	var res domain.ReleaseVerificationResult
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	if res.CanRelease {
		t.Errorf("expected can_release=false for unbound subject, got %+v", res)
	}
}

func TestVerifyRelease_InvalidFingerprintFormat_BadRequest(t *testing.T) {
	r := newTestRouter(&stubStore{
		findInstance: &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, TenantID: "11111111-1111-4111-8111-111111111111", LegalEntityID: "22222222-2222-4222-8222-222222222222", WorkflowStatus: "APPROVED", InitiatedBy: "requester-1", RowVersion: 1},
	})

	body := `{"current_subject_fingerprint":"bad-fingerprint"}`
	req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testWorkflowID+"/verify-release", bytes.NewBufferString(body)), "approver-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad fingerprint, got %d", w.Code)
	}
}

// TestListWorkflowDefinitions_API4Cursor proves cursor paging works.
func TestListWorkflowDefinitions_API4Cursor(t *testing.T) {
	defs := make([]*domain.WorkflowDefinition, 3)
	for i := 0; i < 3; i++ {
		defs[i] = &domain.WorkflowDefinition{
			WorkflowDefinitionID: fmt.Sprintf("def-%d", i),
			WorkflowType:         fmt.Sprintf("TYPE-%d", i),
			Version:              i + 1,
			IsActive:             true,
			RowVersion:           1,
		}
	}

	store := &stubStore{workflowDefinitions: defs, definitionErr: nil}
	r := newTestRouter(store)

	// Page 1
	req := scopedAs(httptest.NewRequest(http.MethodGet, "/v1/workflow-definitions?limit=2", nil), "reader-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp1 struct {
		Records    []*domain.WorkflowDefinition `json:"records"`
		NextCursor string                       `json:"next_cursor"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp1.Records) != 2 {
		t.Fatalf("expected 2 records, got %d", len(resp1.Records))
	}
	if resp1.NextCursor == "" {
		t.Fatalf("expected next_cursor on page 1")
	}

	// Page 2
	req = scopedAs(httptest.NewRequest(http.MethodGet, "/v1/workflow-definitions?limit=2&cursor="+resp1.NextCursor, nil), "reader-1")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 on page 2, got %d: %s", w.Code, w.Body.String())
	}
	var resp2 struct {
		Records    []*domain.WorkflowDefinition `json:"records"`
		NextCursor string                       `json:"next_cursor"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp2.Records) != 1 {
		t.Fatalf("expected 1 record on page 2, got %d", len(resp2.Records))
	}
	if resp2.NextCursor != "" {
		t.Fatalf("expected no next_cursor on last page")
	}

	// Verify ordering
	if resp1.Records[0].WorkflowType != "TYPE-2" || resp1.Records[1].WorkflowType != "TYPE-1" {
		t.Fatalf("expected DESC ordering by type, version")
	}
}

// TestListPendingApprovals_API4Cursor proves cursor paging works for pending approvals.
func TestListPendingApprovals_API4Cursor(t *testing.T) {
	insts := make([]*domain.WorkflowInstance, 3)
	for i := 0; i < 3; i++ {
		insts[i] = &domain.WorkflowInstance{
			WorkflowInstanceID: fmt.Sprintf("inst-%d", i),
			WorkflowStatus:     "PENDING",
			CurrentStage:       1,
			RowVersion:         1,
		}
	}

	store := &stubStore{
		pendingApprovals:  insts,
		pendingNextCursor: &domain.PaginationCursor{StartedAt: "2024-01-01T00:00:00Z", InstanceID: "inst-1"},
	}
	r := newTestRouter(store)

	// Page 1
	req := scopedAs(httptest.NewRequest(http.MethodGet, "/v1/workflows/pending?limit=2", nil), "reader-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp1 struct {
		Records    []*domain.WorkflowInstance `json:"records"`
		NextCursor string                     `json:"next_cursor"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp1.Records) != 2 {
		t.Fatalf("expected 2 records, got %d", len(resp1.Records))
	}
	if resp1.NextCursor == "" {
		t.Fatalf("expected next_cursor on page 1")
	}

	// Page 2
	req = scopedAs(httptest.NewRequest(http.MethodGet, "/v1/workflows/pending?limit=2&cursor="+resp1.NextCursor, nil), "reader-1")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 on page 2, got %d: %s", w.Code, w.Body.String())
	}
	var resp2 struct {
		Records    []*domain.WorkflowInstance `json:"records"`
		NextCursor string                     `json:"next_cursor"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp2.Records) != 1 {
		t.Fatalf("expected 1 record on page 2, got %d", len(resp2.Records))
	}
	if resp2.NextCursor != "" {
		t.Fatalf("expected no next_cursor on last page")
	}
}

// TestListPendingSubmissions_API4Cursor proves cursor paging works for form submissions.
func TestListPendingSubmissions_API4Cursor(t *testing.T) {
	subs := make([]*domain.FormSubmission, 3)
	for i := 0; i < 3; i++ {
		subs[i] = &domain.FormSubmission{
			SubmissionID: fmt.Sprintf("sub-%d", i),
			FormID:       "form-1",
			Status:       "PENDING",
		}
	}

	form := &domain.FormDefinition{
		FormID:        "form-1",
		TenantID:      "11111111-1111-4111-8111-111111111111",
		LegalEntityID: "22222222-2222-4222-8222-222222222222",
		Status:        "PUBLISHED",
	}

	store := &stubStore{
		form:                   form,
		pendingSubmissionsList: subs,
	}
	r := newTestRouter(store)

	// Page 1
	req := scopedAs(httptest.NewRequest(http.MethodGet, "/v1/forms/form-1/pending-submissions?limit=2", nil), "reader-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp1 struct {
		Records    []*domain.FormSubmission `json:"records"`
		NextCursor string                   `json:"next_cursor"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp1.Records) != 2 {
		t.Fatalf("expected 2 records, got %d", len(resp1.Records))
	}
	if resp1.NextCursor == "" {
		t.Fatalf("expected next_cursor on page 1")
	}

	// Page 2
	req = scopedAs(httptest.NewRequest(http.MethodGet, "/v1/forms/form-1/pending-submissions?limit=2&cursor="+resp1.NextCursor, nil), "reader-1")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 on page 2, got %d: %s", w.Code, w.Body.String())
	}
	var resp2 struct {
		Records    []*domain.FormSubmission `json:"records"`
		NextCursor string                   `json:"next_cursor"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp2.Records) != 1 {
		t.Fatalf("expected 1 record on page 2, got %d", len(resp2.Records))
	}
	if resp2.NextCursor != "" {
		t.Fatalf("expected no next_cursor on last page")
	}
}

// DL-2: the governance decision a workflow resolves comes from the body's
// causation_id or X-Causation-Id; the two must agree when both are sent.
func TestCreateWorkflow_DL2_CausationDecision(t *testing.T) {
	withCausation := strings.Replace(validCreateBody(), `"stages"`, `"causation_id":"policy-dec-1","stages"`, 1)
	cases := []struct {
		name, body, header string
		status             int
		want               string
	}{
		{"header", validCreateBody(), "policy-dec-1", http.StatusCreated, "policy-dec-1"},
		{"body", withCausation, "", http.StatusCreated, "policy-dec-1"},
		{"both agree", withCausation, "policy-dec-1", http.StatusCreated, "policy-dec-1"},
		{"none", validCreateBody(), "", http.StatusCreated, ""},
		{"disagree", withCausation, "other-dec", http.StatusBadRequest, ""},
		{"too long", validCreateBody(), strings.Repeat("x", 129), http.StatusBadRequest, ""},
	}
	for _, c := range cases {
		store := &stubStore{
			instance: &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, WorkflowStatus: "PENDING", RowVersion: 1},
			stages:   []*domain.WorkflowStage{{WorkflowStageID: "s-1", StageOrder: 1}},
		}
		r := newTestRouterFull(store, &stubPublisher{}, &stubAuthz{})
		req := scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows", bytes.NewBufferString(c.body)), "requester-1")
		if c.header != "" {
			req.Header.Set("X-Causation-Id", c.header)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != c.status {
			t.Fatalf("%s: status %d, want %d: %s", c.name, w.Code, c.status, w.Body.String())
		}
		if c.status == http.StatusCreated && store.createdParams.CausationDecisionID != c.want {
			t.Fatalf("%s: causation %q, want %q", c.name, store.createdParams.CausationDecisionID, c.want)
		}
	}
}
