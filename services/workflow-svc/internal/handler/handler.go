package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
	idenv "zoiko.io/identity-envelope"
	apicontract "zoiko.io/identity-envelope/apicontract"

	"zoiko.io/workflow-svc/internal/authz"
	"zoiko.io/workflow-svc/internal/documentvault"
	"zoiko.io/workflow-svc/internal/domain"
	svcenvelope "zoiko.io/workflow-svc/internal/envelope"
	"zoiko.io/workflow-svc/internal/evidence"
	svcmiddleware "zoiko.io/workflow-svc/internal/middleware"
	"zoiko.io/workflow-svc/internal/registry"
	"zoiko.io/workflow-svc/internal/signatory"
	"zoiko.io/workflow-svc/internal/store"
)

// WorkflowStore is the narrow interface the handler depends on.
type WorkflowStore interface {
	CreateWorkflow(ctx context.Context, params domain.CreateWorkflowParams) (instance *domain.WorkflowInstance, stages []*domain.WorkflowStage, created bool, err error)
	FindWorkflowByID(ctx context.Context, workflowInstanceID string) (*domain.WorkflowInstance, error)
	FindStagesByWorkflowID(ctx context.Context, workflowInstanceID string) ([]*domain.WorkflowStage, error)
	FindCurrentStage(ctx context.Context, workflowInstanceID string) (*domain.WorkflowStage, error)
	IsCurrentStageApprover(ctx context.Context, workflowInstanceID, principalID string) (bool, error)
	// HasActedOn: the principal recorded a transition or a quorum vote on the
	// workflow (a past decider reads what they decided).
	HasActedOn(ctx context.Context, workflowInstanceID, principalID string) (bool, error)
	// ListMyWork: the caller's own workflows for one view (GET /v1/workflows/mine).
	ListMyWork(ctx context.Context, params domain.ListMyWorkParams) ([]*domain.MyWorkItem, error)
	SubmitAction(ctx context.Context, params domain.SubmitActionParams) (*domain.WorkflowInstance, *domain.WorkflowStage, bool, error)
	SubmitQuorumVote(ctx context.Context, params domain.SubmitQuorumVoteParams) (*domain.WorkflowInstance, *domain.WorkflowStage, bool, error)
	FindCommandReplay(ctx context.Context, workflowInstanceID string, meta domain.CommandMeta) (*domain.CommandReplay, error)
	EscalateWorkflow(ctx context.Context, workflowInstanceID, actorPrincipalID string, cmd ...domain.LifecycleCommand) (*domain.WorkflowInstance, bool, error)
	CancelWorkflow(ctx context.Context, workflowInstanceID, actorPrincipalID string, cmd ...domain.LifecycleCommand) (*domain.WorkflowInstance, bool, error)
	ExpireWorkflow(ctx context.Context, workflowInstanceID string, cmd ...domain.LifecycleCommand) (*domain.WorkflowInstance, bool, error)
	InvalidateWorkflow(ctx context.Context, params domain.InvalidateWorkflowParams) (*domain.WorkflowInstance, bool, error)
	VerifyRelease(ctx context.Context, params domain.VerifyReleaseParams) (*domain.ReleaseVerificationResult, error)
	EscalateToWorkflow(ctx context.Context, params domain.EscalateToWorkflowParams) (*domain.WorkflowInstance, bool, error)
	RequestChanges(ctx context.Context, workflowInstanceID, actorPrincipalID, rationale string, causationID *string, cmd ...domain.LifecycleCommand) error
	ListPendingApprovals(ctx context.Context, tenantID string, params domain.ListPendingApprovalsParams) ([]*domain.WorkflowInstance, *domain.PaginationCursor, error)
	GetApprovalEvidence(ctx context.Context, workflowInstanceID string) ([]*domain.WorkflowTransition, error)
	ListWorkflows(ctx context.Context, tenantID string, params domain.ListWorkflowsParams) ([]*domain.WorkflowInstance, *domain.PaginationCursor, error)
	GetInstanceSummary(ctx context.Context, workflowInstanceID string) (*domain.InstanceSummary, error)

	// WFC-04: Cases (WF-2)
	CreateCase(ctx context.Context, params domain.CreateCaseParams) (*domain.Case, bool, error)
	FindCaseByID(ctx context.Context, caseID string) (*domain.Case, error)
	ListCases(ctx context.Context, filter domain.ListCasesFilter) ([]*domain.Case, error)
	TransitionCase(ctx context.Context, params domain.TransitionCaseParams) (*domain.Case, bool, error)
	FindCasesByWorkflowInstance(ctx context.Context, workflowInstanceID string) ([]*domain.Case, error)

	// Quorum helper
	IsQuorumApprover(ctx context.Context, workflowStageID, principalID string) (bool, error)

	// Workflow definitions (WFC-02) — see internal/store/pg_store.go.
	CreateWorkflowDefinition(ctx context.Context, params domain.CreateWorkflowDefinitionParams) (*domain.WorkflowDefinition, error)
	GetWorkflowDefinition(ctx context.Context, params domain.GetWorkflowDefinitionParams) (*domain.WorkflowDefinition, error)
	ListWorkflowDefinitions(ctx context.Context, params domain.ListWorkflowDefinitionsParams) ([]*domain.WorkflowDefinition, *domain.PaginationCursor, error)
	// Definition lifecycle on definition_status (R-001 §3.2). Until 28 Dec
	// 2026 supersede/activate/suspend/retire flipped only is_active: the row
	// kept reading PUBLISHED (or DRAFT) and a retired route still started work.
	SupersedeDefinition(ctx context.Context, params domain.SupersedeDefinitionParams) (*domain.WorkflowDefinition, error)
	ResumeDefinition(ctx context.Context, params domain.SuspendDefinitionParams) (*domain.WorkflowDefinition, error)
	SuspendDefinition(ctx context.Context, params domain.SuspendDefinitionParams) (*domain.WorkflowDefinition, error)
	RetireDefinition(ctx context.Context, params domain.RetireDefinitionParams) (*domain.WorkflowDefinition, error)

	// WFC-01 definition publication lifecycle (WF-S22)
	ValidateDefinition(ctx context.Context, params domain.ValidateDefinitionParams) (*domain.WorkflowDefinition, error)
	SubmitDefinitionApproval(ctx context.Context, params domain.SubmitDefinitionApprovalParams) (*domain.WorkflowDefinition, error)
	ApproveDefinition(ctx context.Context, params domain.ApproveDefinitionParams) (*domain.WorkflowDefinition, error)
	RejectDefinition(ctx context.Context, params domain.RejectDefinitionParams) (*domain.WorkflowDefinition, error)
	PublishDefinition(ctx context.Context, params domain.PublishDefinitionParams) (*domain.WorkflowDefinition, error)

	CreateAuditEngagement(ctx context.Context, params domain.CreateAuditEngagementParams) (*domain.AuditEngagement, bool, error)
	GetAuditEngagement(ctx context.Context, tenantID, engagementID string) (*domain.AuditEngagement, error)
	SubmitAuditEngagementAcceptance(ctx context.Context, params domain.SubmitAuditEngagementAcceptanceParams) (*domain.AuditEngagement, bool, error)
	TransitionAuditEngagement(ctx context.Context, params domain.TransitionAuditEngagementParams) (*domain.AuditEngagement, bool, error)
	AmendAuditEngagementScope(ctx context.Context, params domain.AmendAuditEngagementScopeParams) (*domain.AuditEngagement, bool, error)
	GetAuditEngagementCompletionGates(ctx context.Context, tenantID, engagementID, stage string) ([]domain.CompletionGate, error)

	// AUD-02 Planning & Risk Assessment — see internal/store/audit_plan_store.go's
	// own doc comments for the enforcement mechanisms.
	CreateAuditPlan(ctx context.Context, params domain.CreateAuditPlanParams) (*domain.AuditPlan, bool, error)
	GetAuditPlan(ctx context.Context, tenantID, planID string) (*domain.AuditPlan, error)
	GetAuditPlanByEngagement(ctx context.Context, tenantID, engagementID string) (*domain.AuditPlan, error)
	RecordMateriality(ctx context.Context, params domain.RecordMaterialityParams) (*domain.MaterialityRecord, error)
	IdentifyRisk(ctx context.Context, params domain.IdentifyRiskParams) (*domain.RiskAssessment, bool, error)
	GetRiskAssessment(ctx context.Context, tenantID, riskID string) (*domain.RiskAssessment, error)
	ListRisksByPlan(ctx context.Context, tenantID, planID string) ([]*domain.RiskAssessment, error)
	LinkAssertion(ctx context.Context, params domain.LinkAssertionParams) error
	DesignAuditResponse(ctx context.Context, params domain.DesignAuditResponseParams) error
	AssessRisk(ctx context.Context, params domain.AssessRiskParams) (*domain.RiskAssessment, bool, error)
	MarkSignificantRisk(ctx context.Context, params domain.MarkSignificantRiskParams) (*domain.RiskAssessment, error)
	RecordRiskCoverage(ctx context.Context, params domain.RecordRiskCoverageParams) (*domain.RiskAssessment, bool, error)
	ApprovePlan(ctx context.Context, params domain.ApprovePlanParams) (*domain.AuditPlan, bool, error)
	GetAuditEngagementFieldworkGates(ctx context.Context, tenantID, engagementID string) (planApproved bool, noUnresolvedHighRisk bool, err error)

	// AUD-07 Workpaper — see internal/store/workpaper_store.go's own doc
	// comments for the enforcement mechanisms.
	CreateWorkpaper(ctx context.Context, params domain.CreateWorkpaperParams) (*domain.Workpaper, bool, error)
	GetWorkpaper(ctx context.Context, tenantID, workpaperID string) (*domain.Workpaper, error)
	ListWorkpapersByEngagement(ctx context.Context, tenantID, engagementID string) ([]*domain.Workpaper, error)
	RecordProcedure(ctx context.Context, params domain.RecordProcedureParams) error
	RecordResult(ctx context.Context, params domain.RecordResultParams) error
	RecordConclusion(ctx context.Context, params domain.RecordConclusionParams) error
	AddWorkpaperCrossReference(ctx context.Context, params domain.AddWorkpaperCrossReferenceParams) error
	LinkWorkpaperEvidence(ctx context.Context, params domain.LinkWorkpaperEvidenceParams) error
	MarkWorkpaperPrepared(ctx context.Context, params domain.MarkWorkpaperPreparedParams) (*domain.Workpaper, bool, error)
	LockWorkpaper(ctx context.Context, params domain.LockWorkpaperParams) (*domain.Workpaper, bool, error)
	AddPostLockAddendum(ctx context.Context, params domain.AddPostLockAddendumParams) (*domain.WorkpaperAddendum, error)
	GetAuditEngagementRequiredWorkpapersLocked(ctx context.Context, tenantID, engagementID string) (bool, error)

	// AUD-09 Review & Sign-Off — see internal/store/audit_review_store.go's
	// own doc comments for the enforcement mechanisms.
	OpenReview(ctx context.Context, params domain.OpenReviewParams) (*domain.ReviewScope, bool, error)
	GetReviewScope(ctx context.Context, tenantID, reviewScopeID string) (*domain.ReviewScope, error)
	AssignReviewer(ctx context.Context, params domain.AssignReviewerParams) (*domain.ReviewAssignment, error)
	RaiseReviewNote(ctx context.Context, params domain.RaiseReviewNoteParams) (*domain.ReviewNote, error)
	RespondToReviewNote(ctx context.Context, params domain.RespondToReviewNoteParams) (*domain.ReviewNote, error)
	ResolveReviewNote(ctx context.Context, params domain.ResolveReviewNoteParams) (*domain.ReviewNote, error)
	SignOff(ctx context.Context, params domain.SignOffParams) (*domain.SignOff, error)
	WithdrawSignOff(ctx context.Context, params domain.WithdrawSignOffParams) (*domain.SignOff, error)
	StartQualityReview(ctx context.Context, params domain.StartQualityReviewParams) (*domain.QualityReviewRecord, bool, error)
	CompleteQualityReview(ctx context.Context, params domain.CompleteQualityReviewParams) (*domain.QualityReviewRecord, bool, error)
	GetAuditEngagementReportGates(ctx context.Context, tenantID, engagementID string) (allSignOffsValid bool, noUnresolvedMandatoryNotes bool, err error)

	// BIZ-04 Form Definition & Submission — see
	// internal/store/form_store.go's own doc comments for the enforcement
	// mechanisms.
	CreateForm(ctx context.Context, params domain.CreateFormParams) (*domain.FormDefinition, bool, error)
	GetForm(ctx context.Context, tenantID, formID string) (*domain.FormDefinition, error)
	PublishForm(ctx context.Context, params domain.PublishFormParams) (*domain.FormDefinition, error)
	RetireForm(ctx context.Context, params domain.RetireFormParams) (*domain.FormDefinition, error)
	SaveDraft(ctx context.Context, params domain.SaveDraftParams) (*domain.FormSubmission, error)
	SubmitForm(ctx context.Context, params domain.SubmitFormParams) (*domain.FormSubmission, error)
	ValidateSubmission(ctx context.Context, params domain.ValidateSubmissionParams) (*domain.FormSubmission, error)
	GetSubmission(ctx context.Context, tenantID, submissionID string) (*domain.FormSubmission, error)
	SupersedeSubmission(ctx context.Context, params domain.SupersedeSubmissionParams) (*domain.FormSubmission, error)
	RouteToDomain(ctx context.Context, params domain.RouteToDomainParams) (*domain.FormSubmissionRoute, error)
	GetSubmissionVersion(ctx context.Context, tenantID, submissionID string) (*domain.FormSubmissionVersionInfo, error)
	GetValidationResult(ctx context.Context, tenantID, submissionID string) (*domain.ValidationResult, error)
	ListPendingSubmissions(ctx context.Context, tenantID, formID string, params domain.ListPendingSubmissionsParams) ([]*domain.FormSubmission, *domain.PaginationCursor, error)

	// WFC-02: Work Items (WF-S23)
	CreateWorkItem(ctx context.Context, params domain.CreateWorkItemParams) (*domain.WorkItem, error)
	GetWorkItem(ctx context.Context, workItemID string) (*domain.WorkItem, error)
	ListWorkItems(ctx context.Context, tenantID string, filter domain.ListWorkItemsFilter) ([]*domain.WorkItem, *domain.PaginationCursor, error)
	ClaimWorkItem(ctx context.Context, workItemID string, expectedVersion int, assigneePrincipalID string, actorPrincipalID string, correlationID string) (*domain.WorkItem, bool, error)
	ReleaseWorkItem(ctx context.Context, workItemID string, expectedVersion int, actorPrincipalID string, correlationID string) (*domain.WorkItem, bool, error)
	SatisfyWorkItem(ctx context.Context, params domain.SatisfyWorkItemParams) (*domain.WorkItem, bool, error)
	WaiveWorkItem(ctx context.Context, params domain.WaiveWorkItemParams) (*domain.WorkItem, bool, error)
	TransferWorkItem(ctx context.Context, params domain.TransferWorkItemParams) (*domain.WorkItem, bool, error)
	CancelWorkItem(ctx context.Context, workItemID string, expectedVersion int, actorPrincipalID string, correlationID string) (*domain.WorkItem, bool, error)
	EscalateWorkItem(ctx context.Context, p domain.EscalateWorkItemParams) (*domain.WorkItem, bool, error)
	ReassignWorkItem(ctx context.Context, workItemID string, expectedVersion int, newAssigneePrincipalID string, actorPrincipalID string, reason string, correlationID string) (*domain.WorkItem, bool, error)
	BulkCompleteWorkItems(ctx context.Context, params domain.BulkCompleteWorkItemsParams) ([]*domain.WorkItem, []*domain.WorkItemResult, error)

	// WF-S24: Operator repair (F30) — internal/store/operator_store.go
	CreateOperatorAction(ctx context.Context, params domain.CreateOperatorActionParams) (*domain.OperatorAction, bool, error)
	GetOperatorAction(ctx context.Context, operatorActionID string) (*domain.OperatorAction, error)
	ListOperatorActions(ctx context.Context, tenantID string, filter domain.ListOperatorActionsFilter) ([]*domain.OperatorAction, *domain.PaginationCursor, error)
	ApproveOperatorAction(ctx context.Context, params domain.ApproveOperatorActionParams) (*domain.OperatorAction, bool, error)
	RejectOperatorAction(ctx context.Context, params domain.RejectOperatorActionParams) (*domain.OperatorAction, bool, error)
	ListParkedOutboxEvents(ctx context.Context, limit int) ([]*domain.ParkedOutboxEvent, error)

	// WF-S25: Emergency approval (F31)
	CreateEmergencyApproval(ctx context.Context, params domain.CreateEmergencyApprovalParams) (*domain.EmergencyApproval, *domain.WorkflowInstance, bool, error)
	GetEmergencyApproval(ctx context.Context, emergencyApprovalID string) (*domain.EmergencyApproval, error)
	ListEmergencyApprovals(ctx context.Context, tenantID string, filter domain.ListEmergencyApprovalsFilter) ([]*domain.EmergencyApproval, *domain.PaginationCursor, error)
}

// EventPublisher is the narrow interface the handler depends on. actorID on
// every method except PublishWorkflowStarted (which already has
// w.InitiatedBy) is the already-verified req.ActorPrincipalID from that
// request — the real principal who took the action, not necessarily the
// same as stage.ApproverPrincipalID (the stage's assigned approver, which
// CheckApprovalAllowed already confirmed matches, but the envelope's actor
// should name who the request says acted, per Doc 03 §19).
type EventPublisher interface {
	PublishWorkflowStarted(ctx context.Context, w domain.WorkflowInstance) error
	PublishApprovalGranted(ctx context.Context, w domain.WorkflowInstance, stage domain.WorkflowStage, actorID string) error
	PublishApprovalRejected(ctx context.Context, w domain.WorkflowInstance, stage domain.WorkflowStage, actorID string) error
	PublishWorkflowEscalated(ctx context.Context, w domain.WorkflowInstance, actorID string) error
	PublishWorkflowCompleted(ctx context.Context, w domain.WorkflowInstance, actorID string) error
	PublishWorkflowInvalidated(ctx context.Context, w domain.WorkflowInstance, actorID string) error
	PublishAuditEngagementEvent(ctx context.Context, eventType string, engagement domain.AuditEngagement, actorID, correlationID string) error

	// The BIZ-04 form events are not published here: the store writes them to the outbox in
	// the same transaction as the change.
}

// DocumentVaultClient verifies evidence references without making workflow-svc
// an evidence owner. The returned version is the immutable vault version that
// is pinned to the acceptance record.
type DocumentVaultClient interface {
	VerifyDocument(ctx context.Context, tenantID, legalEntityID, documentID, actorID, correlationID string) (int, error)
}

// EvidenceClient is AUD-07's own dependency on AUD-06 — see
// internal/evidence/client.go's own doc comment. Optional: a nil client
// means LinkEvidence never surfaces a contradiction flag (evidence-check
// disabled), used by tests that don't exercise AUD-06 integration.
type EvidenceClient interface {
	GetContradictionFlag(ctx context.Context, tenantID, evidenceID, actorID, correlationID string) (bool, error)
}

type Handler struct {
	store     WorkflowStore
	publisher EventPublisher
	authz     authz.Client
	documents DocumentVaultClient
	evidence  EvidenceClient
	registry  registry.Checker
	readAuthz string
	// signatory verifies policy-svc signatory decisions (ZS-GOV-INT-002 §4.2).
	signatory signatory.Verifier
	log       *zap.Logger
}

func New(store WorkflowStore, publisher EventPublisher, authzClient authz.Client, documents documentvault.Client, log *zap.Logger) *Handler {
	return &Handler{store: store, publisher: publisher, authz: authzClient, documents: documents,
		registry: registry.Noop{}, log: log}
}

// WithRegistryChecker attaches the legal-entity check against
// tenant-entity-registry-svc. Without it the handler admits any entity in the
// caller's tenant (Noop), which is only acceptable in local/dev.
func (h *Handler) WithRegistryChecker(checker registry.Checker) *Handler {
	h.registry = checker
	return h
}

// WithEvidenceClient attaches the optional AUD-06 evidence client — an
// optional-dependency builder method, same pattern as
// WithLedgerClient/WithPeriodChecker elsewhere in this build, so New(...)'s
// required parameter list stays unchanged.
func (h *Handler) WithEvidenceClient(client evidence.Client) *Handler {
	h.evidence = client
	return h
}

func RegisterRoutes(r chi.Router, h *Handler) {
	r.Use(correlationIDMiddleware)

	// Workflow Instances
	r.Post("/v1/workflows", h.CreateWorkflow)
	r.Get("/v1/workflows/{workflow_instance_id}", h.GetWorkflow)
	r.Get("/v1/workflows/{workflow_instance_id}/next-approver", h.GetNextApprover)
	r.Post("/v1/workflows/{workflow_instance_id}/actions", h.SubmitAction)
	r.Post("/v1/workflows/{workflow_instance_id}/quorum-votes", h.SubmitQuorumVote)
	r.Post("/v1/workflows/{workflow_instance_id}/escalate", h.EscalateWorkflow)
	// escalate-to had a handler and no route: escalating to a named owner
	// was unreachable (Governance audit row 28).
	r.Post("/v1/workflows/{workflow_instance_id}/escalate-to", h.EscalateToWorkflow)
	r.Post("/v1/workflows/{workflow_instance_id}/cancel", h.CancelWorkflow)
	r.Post("/v1/workflows/{workflow_instance_id}/invalidate", h.InvalidateWorkflow)
	r.Post("/v1/workflows/{workflow_instance_id}/verify-release", h.VerifyRelease)

	// Workflow Definitions (WFC-02)
	r.Route("/v1/workflow-definitions", func(r chi.Router) {
		r.Post("/", h.CreateWorkflowDefinition)
		r.Get("/", h.ListWorkflowDefinitions)
		r.Get("/{workflow_definition_id}", h.GetWorkflowDefinition)
		r.Post("/{workflow_definition_id}/supersede", h.SupersedeWorkflowDefinition)
		r.Post("/{workflow_definition_id}/activate", h.ActivateWorkflowDefinition)
		r.Post("/{workflow_definition_id}/suspend", h.SuspendWorkflowDefinition)
		r.Post("/{workflow_definition_id}/retire", h.RetireWorkflowDefinition)

		// WFC-01 definition publication lifecycle (WF-S22)
		r.Post("/{workflow_definition_id}/validate", h.ValidateDefinition)
		r.Post("/{workflow_definition_id}/submit-approval", h.SubmitDefinitionApproval)
		r.Post("/{workflow_definition_id}/approve", h.ApproveDefinition)
		r.Post("/{workflow_definition_id}/reject", h.RejectDefinition)
		r.Post("/{workflow_definition_id}/publish", h.PublishDefinition)
	})

	// List endpoints
	r.Get("/v1/workflows", h.ListWorkflows)
	r.Get("/v1/workflows/pending", h.ListPendingApprovals)
	// The caller's own work (ZS-MW-TA-001 Tasks & Approvals): rows chosen by
	// the caller's part in them, so no tenant-wide read grant is needed.
	r.Get("/v1/workflows/mine", h.ListMyWork)
	r.Get("/v1/workflows/{workflow_instance_id}/summary", h.GetInstanceSummary)
	r.Get("/v1/workflows/{workflow_instance_id}/evidence", h.GetApprovalEvidence)
	r.Post("/v1/workflows/{workflow_instance_id}/request-changes", h.RequestChanges)
	r.Route("/v1/audit/engagements", func(r chi.Router) {
		r.Post("/", h.CreateAuditEngagement)
		r.Get("/{engagement_id}", h.GetAuditEngagement)
		r.Post("/{engagement_id}/submit-acceptance", h.SubmitAuditEngagementAcceptance)
		r.Post("/{engagement_id}/acceptance-decision", h.RecordAuditAcceptanceDecision)
		r.Post("/{engagement_id}/activate", h.ActivateAuditEngagement)
		r.Post("/{engagement_id}/withdraw", h.WithdrawAuditEngagement)
		r.Post("/{engagement_id}/amend-scope", h.AmendAuditEngagementScope)
		r.Get("/{engagement_id}/completion-gates", h.GetCompletionGates)
		r.Post("/{engagement_id}/mark-fieldwork-complete", h.MarkFieldworkComplete)
		r.Post("/{engagement_id}/enter-completion-review", h.EnterCompletionReview)
		r.Post("/{engagement_id}/mark-report-ready", h.MarkReportReady)
		r.Post("/{engagement_id}/release", h.ReleaseEngagement)
		r.Post("/{engagement_id}/close", h.CloseEngagement)
		r.Post("/{engagement_id}/plan", h.CreateAuditPlan)
		r.Get("/{engagement_id}/plan", h.GetAuditPlan)
	})
	r.Route("/v1/audit/plans", func(r chi.Router) {
		r.Post("/{plan_id}/materiality", h.RecordMateriality)
		r.Post("/{plan_id}/risks", h.IdentifyRisk)
		r.Get("/{plan_id}/risks", h.ListRisks)
		r.Post("/{plan_id}/approve", h.ApprovePlan)
	})
	r.Route("/v1/audit/risks", func(r chi.Router) {
		r.Post("/{risk_id}/assertions", h.LinkAssertion)
		r.Post("/{risk_id}/response", h.DesignAuditResponse)
		r.Post("/{risk_id}/assess", h.AssessRisk)
		r.Post("/{risk_id}/mark-significant", h.MarkSignificantRisk)
		r.Post("/{risk_id}/coverage", h.RecordRiskCoverage)
	})
	r.Route("/v1/audit/engagements/{engagement_id}/workpapers", func(r chi.Router) {
		r.Post("/", h.CreateWorkpaper)
	})
	r.Route("/v1/audit/workpapers", func(r chi.Router) {
		r.Get("/{workpaper_id}", h.GetWorkpaper)
		r.Post("/{workpaper_id}/procedures", h.RecordProcedure)
		r.Post("/{workpaper_id}/results", h.RecordResult)
		r.Post("/{workpaper_id}/conclusions", h.RecordConclusion)
		r.Post("/{workpaper_id}/cross-references", h.AddCrossReference)
		r.Post("/{workpaper_id}/evidence-links", h.LinkEvidence)
		r.Post("/{workpaper_id}/mark-prepared", h.MarkWorkpaperPrepared)
		r.Post("/{workpaper_id}/lock", h.LockWorkpaper)
		r.Post("/{workpaper_id}/addenda", h.AddPostLockAddendum)
	})
	r.Route("/v1/audit/engagements/{engagement_id}/reviews", func(r chi.Router) {
		r.Post("/", h.OpenReview)
		r.Post("/quality", h.StartQualityReview)
		r.Get("/release-gates", h.EvaluateReleaseGates)
	})
	r.Route("/v1/audit/review-scopes", func(r chi.Router) {
		r.Post("/{review_scope_id}/reviewers", h.AssignReviewer)
		r.Post("/{review_scope_id}/notes", h.RaiseReviewNote)
		r.Post("/{review_scope_id}/sign-off", h.SignOff)
	})
	r.Route("/v1/audit/review-notes", func(r chi.Router) {
		r.Post("/{review_note_id}/respond", h.RespondToReviewNote)
		r.Post("/{review_note_id}/resolve", h.ResolveReviewNote)
	})
	r.Post("/v1/audit/sign-offs/{sign_off_id}/withdraw", h.WithdrawSignOff)
	r.Post("/v1/audit/quality-reviews/{quality_review_id}/complete", h.CompleteQualityReview)

	r.Route("/v1/forms", func(r chi.Router) {
		r.Post("/", h.CreateForm)
		r.Get("/{form_id}", h.GetForm)
		r.Post("/{form_id}/publish", h.PublishForm)
		r.Post("/{form_id}/retire", h.RetireForm)
		r.Post("/{form_id}/drafts", h.SaveDraft)
		r.Get("/{form_id}/pending-submissions", h.ListPendingSubmissions)
	})
	r.Route("/v1/form-submissions", func(r chi.Router) {
		r.Get("/{submission_id}", h.GetSubmission)
		r.Post("/{submission_id}/drafts", h.SaveDraft)
		r.Post("/{submission_id}/submit", h.SubmitForm)
		r.Post("/{submission_id}/validate", h.ValidateSubmission)
		r.Get("/{submission_id}/version", h.GetSubmissionVersion)
		r.Get("/{submission_id}/validation-result", h.GetValidationResult)
		r.Post("/{submission_id}/supersede", h.SupersedeSubmission)
		r.Post("/{submission_id}/route", h.RouteToDomain)
	})

	// WFC-02: Work Items (WF-S23)
	r.Route("/v1/work-items", func(r chi.Router) {
		r.Post("/", h.CreateWorkItem)
		r.Get("/", h.ListWorkItems)
		r.Get("/{work_item_id}", h.GetWorkItem)
		r.Post("/{work_item_id}/claim", h.ClaimWorkItem)
		r.Post("/{work_item_id}/release", h.ReleaseWorkItem)
		r.Post("/{work_item_id}/complete", h.CompleteWorkItem)
		r.Post("/{work_item_id}/reassign", h.ReassignWorkItem)
		r.Post("/{work_item_id}/cancel", h.CancelWorkItem)
		r.Post("/{work_item_id}/escalate", h.EscalateWorkItem)
	})
	r.Post("/v1/work-items/bulk-complete", h.BulkCompleteWorkItems)

	// WFC-04: Cases (WF-2)
	r.Route("/v1/cases", func(r chi.Router) {
		r.Post("/", h.CreateCase)
		r.Get("/", h.ListCases)
		r.Get("/{case_id}", h.GetCase)
		r.Post("/{case_id}/status", h.TransitionCase)
		r.Get("/{case_id}/workflow", h.GetCaseWorkflow)
	})

	// ST-1/2/3: State Machine Registry
	r.Route("/v1/state-machines", func(r chi.Router) {
		r.Get("/{workflow_type}", h.GetStateMachine)
	})
	r.Get("/v1/workflows/{workflow_instance_id}/available-actions", h.GetAvailableActions)
	r.Get("/v1/workflows/{workflow_instance_id}/transition-history", h.GetTransitionHistory)

	// WF-S24 operator repair and WF-S25 emergency approval (28 Dec 2026):
	// the store had both since 000026, with no route (internal/handler/operator.go).
	r.Route("/v1/operator-actions", func(r chi.Router) {
		r.Post("/", h.CreateOperatorAction)
		r.Get("/", h.ListOperatorActions)
		r.Get("/{operator_action_id}", h.GetOperatorAction)
		r.Post("/{operator_action_id}/approve", h.ApproveOperatorAction)
		r.Post("/{operator_action_id}/reject", h.RejectOperatorAction)
	})
	r.Get("/v1/outbox/parked", h.ListParkedOutboxEvents)
	r.Post("/v1/workflows/{workflow_instance_id}/emergency-approve", h.EmergencyApprove)
	r.Get("/v1/emergency-approvals", h.ListEmergencyApprovals)
	r.Get("/v1/emergency-approvals/{emergency_approval_id}", h.GetEmergencyApproval)
}

// requireTenant reads the caller's verified tenant scope, set into
// context by svcmiddleware.TenantContext from X-Tenant-Id, rejecting the
// request if absent.
//
// Before this fix, every method routing through FindWorkflowByID (which
// is all of them) fell back to an UNSCOPED lookup when the header was
// simply omitted — the exact "filter that disables itself when absent"
// shape already found in document-vault-svc. Omitting the header, the
// easier request to make, was strictly more permissive than supplying a
// real one.
func (h *Handler) requireTenant(w http.ResponseWriter, r *http.Request) (string, bool) {
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	if tenantID == "" {
		writeJSON(w, r, http.StatusUnauthorized, map[string]string{
			"error":   "missing_tenant_scope",
			"message": "X-Tenant-Id is required — the gateway sets it from a verified identity envelope",
		})
		return "", false
	}
	// A non-UUID tenant used to reach the ::uuid cast and come back as a 503
	// store outage (row 54); it is the caller's error.
	if !isValidUUID(strings.ToLower(tenantID)) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error":   "invalid_tenant",
			"message": "X-Tenant-Id must be a UUID",
		})
		return "", false
	}
	return tenantID, true
}

// requirePrincipal reads the caller's verified principal from the
// X-Principal-Id header the gateway sets from a verified identity
// envelope, rejecting the request if absent.
//
// Before this fix, initiated_by / actor_principal_id came straight from
// the request body on every route — any caller could submit an approval
// or rejection as any principal_id, and if that principal happened to
// hold the right role, authorization-svc's CheckApprovalAllowed would
// have no way to tell the claim was forged.
func (h *Handler) requirePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		writeJSON(w, r, http.StatusUnauthorized, map[string]string{
			"error":   "missing_principal",
			"message": "X-Principal-Id is required — the gateway sets it from a verified identity envelope",
		})
		return "", false
	}
	return principalID, true
}

// servicePrincipalPrefixes mark the platform's service and system principals
// (svc-policy, svc-workflow, system:workflow-svc).
var servicePrincipalPrefixes = []string{"svc-", "system:"}

// nonHumanReason says why the caller is not a person ("" when they are): the
// envelope's principal_type, or a service/system principal id.
func nonHumanReason(r *http.Request, principalID string) string {
	reason := ""
	if id, ok := idenv.FromContext(r.Context()); ok && id.Claims != nil {
		if pt := strings.TrimSpace(id.Claims.Principal.PrincipalType); pt != "" && !strings.EqualFold(pt, "HUMAN") {
			reason = "principal_type " + pt
		}
	}
	for _, p := range servicePrincipalPrefixes {
		if strings.HasPrefix(strings.ToLower(principalID), p) {
			reason = "service principal"
		}
	}
	return reason
}

func isNonHumanPrincipal(r *http.Request, principalID string) bool {
	return nonHumanReason(r, principalID) != ""
}

// refuseNonHumanApprover writes 403 approver_not_human and returns true when
// the caller is a service account or workload rather than a person (R-INV-08,
// decision Q-5, 21 Oct 2026). A verified envelope says so in
// principal.principal_type; the platform's service principals are also known
// by their prefix, which covers a caller whose envelope was not verified. A
// workload calling over mTLS (basis mtls_peer) may still carry a decision for
// the person it authenticated: the principal it names is checked, not the
// workload.
func (h *Handler) refuseNonHumanApprover(w http.ResponseWriter, r *http.Request, principalID string) bool {
	reason := nonHumanReason(r, principalID)
	if reason == "" {
		return false
	}
	writeJSON(w, r, http.StatusForbidden, map[string]string{
		"error":   "approver_not_human",
		"message": domain.ErrApproverNotHuman.Error() + " (" + reason + ")",
	})
	return true
}

// refuseRejectWithoutRationale writes 400 rationale_required and returns true
// for a REJECT with no rationale: a rejection is the decision an initiator and
// an auditor most need the reason for (row 38).
func refuseRejectWithoutRationale(w http.ResponseWriter, r *http.Request, action string, rationale *string) bool {
	if action != "REJECT" || strings.TrimSpace(derefString(rationale)) != "" {
		return false
	}
	writeJSON(w, r, http.StatusBadRequest, map[string]string{
		"error":   "rationale_required",
		"field":   "rationale",
		"message": domain.ErrRationaleRequired.Error(),
	})
	return true
}

// refuseForeignTenant reports whether claimed names a tenant other than
// verifiedTenant, writing a 403 if so.
func (h *Handler) refuseForeignTenant(w http.ResponseWriter, r *http.Request, claimed, verifiedTenant string) bool {
	if claimed != "" && claimed != verifiedTenant {
		writeJSON(w, r, http.StatusForbidden, map[string]string{
			"error":   "tenant_scope_mismatch",
			"message": "request tenant_id does not match the caller's verified tenant scope",
		})
		return true
	}
	return false
}

// requireCorrelationID reads the X-Correlation-ID header, rejecting the
// request if absent. Used by mutation endpoints that require an explicit
// correlation ID for idempotency and traceability.
func (h *Handler) requireCorrelationID(w http.ResponseWriter, r *http.Request) (string, bool) {
	correlationID := r.Header.Get("X-Correlation-ID")
	if correlationID == "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_correlation_id"})
		return "", false
	}
	return correlationID, true
}

// commandMeta builds the lineage a state-changing command records with its
// transition. The ledger decision id is allocated here, before the store
// transaction, so the transition, its outbox events and the ledger record all
// carry the same id. bodyParts is the command's canonical body: an
// Idempotency-Key replayed with different bodyParts is
// ErrIdempotencyMismatch, while a retry of the same command replays.
func (h *Handler) commandMeta(r *http.Request, correlationID string, bodyParts ...string) domain.CommandMeta {
	meta := domain.CommandMeta{
		IdempotencyKey: strings.TrimSpace(r.Header.Get("Idempotency-Key")),
		CorrelationID:  correlationID,
		DecisionID:     uuid.NewString(),
		Jurisdiction:   strings.TrimSpace(r.Header.Get("X-Jurisdiction-Context")),
	}
	if meta.IdempotencyKey != "" {
		sum := sha256.Sum256([]byte(strings.Join(bodyParts, "\x00")))
		meta.RequestHash = hex.EncodeToString(sum[:])
	}
	return meta
}

// decisionIDFor returns the ledger decision id only when this call committed a
// new transition; an idempotent no-op has no new evidence to point at.
func decisionIDFor(meta domain.CommandMeta, transitioned bool) string {
	if !transitioned {
		return ""
	}
	return meta.DecisionID
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func correlationIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id := r.Header.Get("X-Correlation-ID"); id != "" {
			w.Header().Set("X-Correlation-ID", id)
		}
		next.ServeHTTP(w, r)
	})
}

// ── POST /v1/workflows ───────────────────────────────────────────────────────

type createWorkflowRequest struct {
	TenantID                  string                            `json:"tenant_id"`
	LegalEntityID             string                            `json:"legal_entity_id"`
	WorkflowType              string                            `json:"workflow_type"`
	SubjectType               *string                           `json:"subject_type,omitempty"`
	SubjectID                 *string                           `json:"subject_id,omitempty"`
	SubjectVersion            *int                              `json:"subject_version,omitempty"`
	SubjectFingerprint        *string                           `json:"subject_fingerprint,omitempty"`
	EscalationTarget          *string                           `json:"escalation_target,omitempty"`
	WorkflowDefinitionID      string                            `json:"workflow_definition_id,omitempty"`
	WorkflowDefinitionVersion int                               `json:"workflow_definition_version,omitempty"`
	Stages                    []domain.CreateWorkflowStageInput `json:"stages"`
	// SignatoryDecisionID names a policy-svc SIGNATORY_MATRIX decision
	// (SIGNATURE_REQUIRED) this workflow collects the signatures for. It is
	// fetched from policy-svc and verified, never taken on the caller's word.
	SignatoryDecisionID string `json:"signatory_decision_id,omitempty"`
	// CausationID names the governance decision this workflow resolves (an
	// escalated policy or authorization decision in the decision log). It
	// defaults to the X-Causation-Id header and, failing both, to the bound
	// signatory decision; when the header and the body both name one they
	// must agree. Every ledger record of the workflow carries it as
	// causation_id (DL-2).
	CausationID string `json:"causation_id,omitempty"`
}

// maxCausationIDLen is the decision log's causation_id limit.
const maxCausationIDLen = 128

// causationDecision resolves the governance decision a new workflow resolves:
// the body's causation_id or the X-Causation-Id header (which must agree when
// both are sent), else the bound signatory decision. It answers the problem
// with the request, or "".
func causationDecision(r *http.Request, req createWorkflowRequest, binding *domain.SignatoryBinding) (string, string) {
	body := strings.TrimSpace(req.CausationID)
	header := strings.TrimSpace(r.Header.Get("X-Causation-Id"))
	if body != "" && header != "" && body != header {
		return "", "causation_id disagrees with X-Causation-Id"
	}
	id := body
	if id == "" {
		id = header
	}
	if id == "" && binding != nil {
		id = binding.DecisionID
	}
	if len(id) > maxCausationIDLen {
		return "", "causation_id must be at most 128 characters"
	}
	return id, ""
}

func (req createWorkflowRequest) missingField() string {
	switch {
	case req.TenantID == "":
		return "tenant_id"
	case req.LegalEntityID == "":
		return "legal_entity_id"
	case req.WorkflowType == "":
		return "workflow_type"
	default:
		return ""
	}
}

type workflowResponse struct {
	*domain.WorkflowInstance
	Stages []*domain.WorkflowStage `json:"stages"`
	// SignatoryBinding is the policy-svc decision a signature workflow was
	// created from; absent for every other workflow.
	SignatoryBinding *domain.SignatoryBinding `json:"signatory_binding,omitempty"`
	// DecisionID is the governance-ledger record written with a decision
	// (row 39: evidence_id returned). It is empty on an idempotent replay that
	// made no new transition.
	DecisionID string `json:"decision_id,omitempty"`
}

// CreateWorkflow handles POST /v1/workflows.
//
// Response: 201 created / 200 idempotent replay (same X-Correlation-ID as
// an existing instance) / 400 missing field or no stages / 503 unavailable.
func (h *Handler) CreateWorkflow(w http.ResponseWriter, r *http.Request) {
	correlationID := r.Header.Get("X-Correlation-ID")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	var req createWorkflowRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json", "message": err.Error()})
		return
	}
	if missing := req.missingField(); missing != "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": missing})
		return
	}
	if h.refuseForeignTenant(w, r, req.TenantID, tenantScope) {
		return
	}
	// The envelope's X-Legal-Entity-Id and the body name the same entity; the
	// body's is what is authorized and stored, so they may not disagree
	// (row 53). A non-UUID entity used to reach the cast as a 503 (row 54).
	if !isValidUUID(strings.ToLower(req.LegalEntityID)) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_uuid", "field": "legal_entity_id"})
		return
	}
	if hdr := strings.TrimSpace(r.Header.Get("X-Legal-Entity-Id")); hdr != "" && !strings.EqualFold(hdr, req.LegalEntityID) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error":   "legal_entity_mismatch",
			"message": "body legal_entity_id does not match the X-Legal-Entity-Id header",
		})
		return
	}

	// Resolve the pinned definition first: when the caller names one without
	// spelling out stages, the instance follows that definition's route
	// (including ROLE stages and deadlines). Doing this before validation
	// means definition-supplied stages get the same checks as caller-supplied
	// ones.
	var instanceDueAt *time.Time
	if req.WorkflowDefinitionID != "" {
		if !isValidUUID(req.WorkflowDefinitionID) {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_uuid", "field": "workflow_definition_id"})
			return
		}
		// A governed route is the definition's, not the caller's: stages sent
		// alongside a definition replaced its route while the instance still
		// recorded the definition and version it claimed to follow (R-INV-01).
		if len(req.Stages) > 0 {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{
				"error":   "stages_with_definition",
				"message": "send either workflow_definition_id (the route comes from the definition) or stages, not both",
			})
			return
		}
		defID := req.WorkflowDefinitionID
		def, defErr := h.store.GetWorkflowDefinition(r.Context(), domain.GetWorkflowDefinitionParams{
			TenantID:             req.TenantID,
			WorkflowDefinitionID: &defID,
		})
		if defErr != nil {
			if errors.Is(defErr, domain.ErrWorkflowNotFound) {
				writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "workflow_definition_not_found"})
				return
			}
			writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "store_unavailable"})
			return
		}
		if def.WorkflowType != req.WorkflowType {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{
				"error":   "workflow_definition_type_mismatch",
				"message": "workflow_definition_id does not match workflow_type",
			})
			return
		}
		if !def.IsActive {
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "workflow_definition_not_active"})
			return
		}
		// Only a PUBLISHED definition inside its effective window may start
		// work (R-001 §3.2: DRAFT through APPROVAL_PENDING are "no production
		// use"; SUSPENDED blocks new starts). Until 28 Dec 2026 only is_active
		// was checked, and it is true from the moment a draft is saved, so an
		// unapproved or rejected route started live workflows.
		if def.Status == nil || *def.Status != "PUBLISHED" {
			status := ""
			if def.Status != nil {
				status = *def.Status
			}
			writeJSON(w, r, http.StatusConflict, map[string]string{
				"error":             "workflow_definition_not_published",
				"definition_status": status,
				"message":           "only a PUBLISHED workflow definition can start a workflow",
			})
			return
		}
		if now := time.Now().UTC(); (def.EffectiveFrom != nil && now.Before(*def.EffectiveFrom)) || (def.EffectiveTo != nil && !now.Before(*def.EffectiveTo)) {
			writeJSON(w, r, http.StatusConflict, map[string]string{
				"error":   "workflow_definition_not_effective",
				"message": "the workflow definition is outside its effective window",
			})
			return
		}
		if req.WorkflowDefinitionVersion != 0 && req.WorkflowDefinitionVersion != def.Version {
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "workflow_definition_version_mismatch"})
			return
		}
		// Always pin the resolved version, even when the caller omitted it.
		req.WorkflowDefinitionVersion = def.Version

		{
			defStages, stageErr := store.DefinitionStages(def)
			if stageErr != nil {
				writeJSON(w, r, http.StatusBadRequest, map[string]string{
					"error": "invalid_definition_stages", "message": stageErr.Error(),
				})
				return
			}
			req.Stages = defStages
		}
		if req.EscalationTarget == nil {
			req.EscalationTarget = def.EscalationTarget
		}
		if def.ExpiryHours != nil && *def.ExpiryHours > 0 {
			t := time.Now().UTC().Add(time.Duration(*def.ExpiryHours) * time.Hour)
			instanceDueAt = &t
		}
	}
	if len(req.Stages) == 0 {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "no_stages"})
		return
	}

	// Each stage is SINGLE (default, one named approver) or QUORUM (an
	// eligible pool with an N-of-M threshold — ZS-SVC-R-001 §5.1).
	// Segregation of Duties (docs/original_doc/zoiko_suite_doc1.txt §12.3):
	// the initiator of a workflow may not be listed as an approver in any
	// of its own stages, for either shape — a validation error on the
	// caller-supplied workflow definition, not an authz decision.
	for i, st := range req.Stages {
		stageType := st.StageType
		if stageType == "" {
			stageType = domain.StageTypeSingle
		}
		switch stageType {
		case domain.StageTypeSingle:
			if st.ApproverPrincipalID == "" {
				writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": "stages[].approver_principal_id"})
				return
			}
			if st.ApproverPrincipalID == principalID {
				writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "initiator_cannot_be_approver", "field": "stages[].approver_principal_id"})
				return
			}
		case domain.StageTypeQuorum:
			if len(st.QuorumApprovers) == 0 {
				writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": "stages[].quorum_approvers"})
				return
			}
			if st.RequiredApprovals <= 0 || st.RequiredApprovals > len(st.QuorumApprovers) {
				writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_required_approvals", "field": "stages[].required_approvals"})
				return
			}
			seen := make(map[string]bool, len(st.QuorumApprovers))
			for _, approver := range st.QuorumApprovers {
				if seen[approver] {
					writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "duplicate_quorum_approver", "field": "stages[].quorum_approvers"})
					return
				}
				seen[approver] = true
				if approver == principalID {
					writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "initiator_cannot_be_approver", "field": "stages[].quorum_approvers"})
					return
				}
			}
		case domain.StageTypeRole:
			if strings.TrimSpace(st.ApproverRole) == "" {
				writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": "stages[].approver_role"})
				return
			}
			// A ROLE stage names a role, not a principal: naming both would
			// leave it ambiguous who the stage is for.
			if st.ApproverPrincipalID != "" || len(st.QuorumApprovers) > 0 {
				writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "role_stage_takes_no_approver", "field": fmt.Sprintf("stages[%d]", i)})
				return
			}
		default:
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_stage_type", "field": fmt.Sprintf("stages[%d].stage_type", i)})
			return
		}
	}

	// The legal entity is tenant-entity-registry-svc's fact, not one this
	// service may assume from a UUID the caller supplied.
	if h.registry != nil {
		if err := h.registry.CheckEntity(r.Context(), req.TenantID, req.LegalEntityID); err != nil {
			switch {
			case errors.Is(err, domain.ErrLegalEntityNotFound):
				writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "legal_entity_not_found"})
			default:
				h.log.Error("CreateWorkflow: tenant-entity-registry-svc unavailable — failing closed",
					zap.String("correlation_id", correlationID), zap.Error(err))
				writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "registry_unavailable"})
			}
			return
		}
	}

	// Validate each named approver is authorized to approve for this legal
	// entity: the one approver of a SINGLE stage, every member of a QUORUM
	// pool. A ROLE stage names no principal, so there is no one to check
	// until decision time. Defense in depth; full server-resolved routing
	// (WFC-01) requires a separate rule engine service per R-001.
	for _, st := range req.Stages {
		for _, approver := range stageApprovers(st) {
			attrs := map[string]string{
				authz.AttrWorkflowType: req.WorkflowType,
			}
			if st.ApproverRole != "" {
				attrs[authz.AttrApproverRole] = st.ApproverRole
			}
			if _, err := h.authz.CheckApprovalAllowed(r.Context(), approver, req.LegalEntityID, principalID, attrs); err != nil {
				switch {
				case errors.Is(err, domain.ErrAuthorizationDenied):
					writeJSON(w, r, http.StatusForbidden, map[string]string{
						"error":                 "approver_not_authorized",
						"approver_principal_id": approver,
						"message":               "approver is not authorized to approve for this legal entity",
					})
				default:
					h.log.Error("CreateWorkflow: authorization-svc unavailable for approver check — failing closed",
						zap.String("correlation_id", correlationID), zap.Error(err))
					writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "authorization_service_unavailable"})
				}
				return
			}
		}
	}

	// The escalation target decides an escalated stage, so it is held to the
	// approver rules: never the initiator, and it must hold WORKFLOW_APPROVE
	// here. Until 28 Dec 2026 it was stored unchecked, and an escalation to
	// the requester or to someone without the grant stranded the workflow.
	if req.EscalationTarget != nil && strings.TrimSpace(*req.EscalationTarget) != "" {
		if !h.checkEscalationTarget(w, r, strings.TrimSpace(*req.EscalationTarget), principalID, req.LegalEntityID, req.WorkflowType, correlationID, "CreateWorkflow") {
			return
		}
	}

	// Duplicate approver check: the same principal cannot appear in more than
	// one stage, whether as a SINGLE approver or inside a QUORUM pool (it would
	// strand the workflow at a later stage; see findStageByApprover). Duplicates
	// inside one pool are refused above.
	seenApprovers := make(map[string]int)
	for i, st := range req.Stages {
		for _, approver := range stageApprovers(st) {
			if existingStage, ok := seenApprovers[approver]; ok {
				writeJSON(w, r, http.StatusBadRequest, map[string]string{
					"error":                 "duplicate_approver",
					"approver_principal_id": approver,
					"first_stage":           strconv.Itoa(existingStage),
					"duplicate_stage":       strconv.Itoa(i + 1),
					"message":               "same approver cannot appear in multiple stages",
				})
				return
			}
		}
		for _, approver := range stageApprovers(st) {
			seenApprovers[approver] = i + 1
		}
	}

	// Validate subject binding parameters per ZS-STATE-001 §6.1
	if req.SubjectFingerprint != nil && strings.TrimSpace(*req.SubjectFingerprint) != "" {
		trimmedFp := strings.TrimSpace(*req.SubjectFingerprint)
		if !svcenvelope.IsValidFingerprint(trimmedFp) {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{
				"error":   "invalid_subject_fingerprint",
				"message": "subject_fingerprint must match sha256:<64 lowercase hex characters>",
			})
			return
		}
		req.SubjectFingerprint = &trimmedFp
	}
	if req.SubjectVersion != nil && *req.SubjectVersion < 0 {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error":   "invalid_subject_version",
			"message": "subject_version must be non-negative",
		})
		return
	}
	hasType := req.SubjectType != nil && strings.TrimSpace(*req.SubjectType) != ""
	hasID := req.SubjectID != nil && strings.TrimSpace(*req.SubjectID) != ""
	if hasType != hasID {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error":   "missing_subject_field",
			"message": "subject_type and subject_id must both be provided if either is present",
		})
		return
	}

	if req.WorkflowDefinitionID == "" && req.WorkflowDefinitionVersion != 0 {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error":   "missing_field",
			"field":   "workflow_definition_id",
			"message": "workflow_definition_version requires workflow_definition_id",
		})
		return
	}
	var binding *domain.SignatoryBinding
	if req.SignatoryDecisionID != "" {
		b, ok := h.bindSignatoryDecision(w, r, &req, principalID, correlationID)
		if !ok {
			return
		}
		binding = b
	}
	causation, problem := causationDecision(r, req, binding)
	if problem != "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "causation_id", "message": problem})
		return
	}
	instance, stages, created, err := h.store.CreateWorkflow(r.Context(), domain.CreateWorkflowParams{
		// initiated_by is always the verified caller, never the request
		// body �?" see requirePrincipal's doc comment.
		TenantID: req.TenantID, LegalEntityID: req.LegalEntityID, WorkflowType: req.WorkflowType,
		SubjectType: req.SubjectType, SubjectID: req.SubjectID, SubjectVersion: req.SubjectVersion,
		SubjectFingerprint: req.SubjectFingerprint,
		InitiatedBy:        principalID, CorrelationID: correlationID, Stages: req.Stages,
		IdempotencyKey:            r.Header.Get("Idempotency-Key"),
		EscalationTarget:          req.EscalationTarget,
		WorkflowDefinitionID:      req.WorkflowDefinitionID,
		WorkflowDefinitionVersion: req.WorkflowDefinitionVersion,
		DueAt:                     instanceDueAt,
		Signatory:                 binding,
		CausationDecisionID:       causation,
	})
	if err != nil {
		if errors.Is(err, domain.ErrNoStages) {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "no_stages"})
			return
		}
		if errors.Is(err, domain.ErrIdempotencyMismatch) {
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "idempotency_mismatch", "message": "same idempotency key used with different request body"})
			return
		}
		h.log.Error("CreateWorkflow: store unavailable", zap.String("correlation_id", correlationID), zap.Error(err))
		writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "store_unavailable"})
		return
	}

	// A retried call (created=false) resolves to the workflow the ORIGINAL
	// call already started and already published workflow.started for —
	// publishing it again here would be a duplicate business event for a
	// workflow that was never actually re-initiated.
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		// Event publication is handled by the transactional outbox (outbox_events),
		// written atomically in CreateWorkflow's DB transaction.
		h.log.Info("workflow started",
			zap.String("workflow_instance_id", instance.WorkflowInstanceID),
			zap.String("workflow_type", instance.WorkflowType),
			zap.Int("stage_count", len(stages)),
			zap.String("correlation_id", correlationID),
		)
	}
	writeJSON(w, r, status, workflowResponse{WorkflowInstance: instance, Stages: stages})
}

// ── GET /v1/workflows/{id} ───────────────────────────────────────────────────

// GetWorkflow handles GET /v1/workflows/{workflow_instance_id}.
//
// Response: 200 instance + stages / 400 invalid UUID / 404 not found / 503 unavailable.
func (h *Handler) GetWorkflow(w http.ResponseWriter, r *http.Request) {
	workflowInstanceID := chi.URLParam(r, "workflow_instance_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	if !isValidUUID(workflowInstanceID) {
		writeError(w, r, http.StatusBadRequest, "invalid_uuid", "workflow_instance_id must be a valid UUID", correlationID, nil)
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	instance, err := h.store.FindWorkflowByID(r.Context(), workflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "GetWorkflow")
		return
	}
	if !h.authorizeRead(w, r, instance, principalID, correlationID, "GetWorkflow") {
		return
	}
	stages, err := h.store.FindStagesByWorkflowID(r.Context(), workflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "GetWorkflow")
		return
	}
	resp := workflowResponse{WorkflowInstance: instance, Stages: stages}
	if ss, ok := h.signatoryStore(); ok {
		if b, err := ss.FindSignatoryBinding(r.Context(), instance.WorkflowInstanceID); err == nil {
			resp.SignatoryBinding = b
		}
	}
	writeJSONWithETag(w, r, http.StatusOK, resp, instance.RowVersion)
}

// ── GET /v1/workflows/{id}/next-approver ─────────────────────────────────────

// GetNextApprover handles GET /v1/workflows/{workflow_instance_id}/next-approver
// — the "resolve next approver" capability.
//
// Response: 200 the current stage / 400 invalid UUID / 404 not found or workflow already terminal / 503 unavailable.
func (h *Handler) GetNextApprover(w http.ResponseWriter, r *http.Request) {
	workflowInstanceID := chi.URLParam(r, "workflow_instance_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	if !isValidUUID(workflowInstanceID) {
		writeError(w, r, http.StatusBadRequest, "invalid_uuid", "workflow_instance_id must be a valid UUID", correlationID, nil)
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	instance, err := h.store.FindWorkflowByID(r.Context(), workflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "GetNextApprover")
		return
	}
	if !h.authorizeRead(w, r, instance, principalID, correlationID, "GetNextApprover") {
		return
	}

	stage, err := h.store.FindCurrentStage(r.Context(), workflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "GetNextApprover")
		return
	}
	writeJSON(w, r, http.StatusOK, stage)
}

// ── POST /v1/workflows/{id}/actions ──────────────────────────────────────────

type submitActionRequest struct {
	Action    string  `json:"action"`
	Rationale *string `json:"rationale,omitempty"`
	// CausationID is optional: the event/decision that caused this specific
	// action, when the caller knows it.
	CausationID *string `json:"causation_id,omitempty"`
}

type submitQuorumVoteRequest struct {
	Action      string  `json:"action"`
	Rationale   *string `json:"rationale,omitempty"`
	CausationID *string `json:"causation_id,omitempty"`
	// DocumentHash is the document signed; on a signature-bound workflow an
	// APPROVE must name exactly the bound hash.
	DocumentHash string `json:"document_hash,omitempty"`
}

// SubmitAction handles POST /v1/workflows/{workflow_instance_id}/actions.
//
// Confirms via authorization-svc that the actor is authorized to submit an
// approval action before touching the workflow — "approval workflows
// extend authorization, they do not replace it." Fails closed if
// authorization-svc is unreachable or denies.
//
// Idempotent: resubmitting the identical action on an already-resolved
// stage is a no-op (200, no re-publish) — doctrine requirement ("duplicate
// approval submission must not create double-state transition").
//
// Response:
//
//	200 → action applied (or idempotent no-op)
//	400 → missing/invalid field
//	403 → not authorized to approve (from authorization-svc), or wrong approver for this stage
//	404 → workflow not found
//	409 → workflow not PENDING, or stage already resolved to the opposite outcome
//	503 → store or authorization-svc unavailable
func (h *Handler) SubmitAction(w http.ResponseWriter, r *http.Request) {
	workflowInstanceID := chi.URLParam(r, "workflow_instance_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	if !isValidUUID(workflowInstanceID) {
		writeError(w, r, http.StatusBadRequest, "invalid_uuid", "workflow_instance_id must be a valid UUID", correlationID, nil)
		return
	}

	// actor_principal_id used to come straight from the request body: any
	// caller could submit an approval as any principal, and if that
	// principal happened to hold the right role, CheckApprovalAllowed
	// below had no way to tell the claim was forged. It is now always the
	// verified caller.
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	var req submitActionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json", "message": err.Error()})
		return
	}
	if req.Action != "APPROVE" && req.Action != "REJECT" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "action", "message": "must be APPROVE or REJECT"})
		return
	}
	if refuseRejectWithoutRationale(w, r, req.Action, req.Rationale) || h.refuseNonHumanApprover(w, r, principalID) {
		return
	}

	instanceForAuthzCheck, err := h.store.FindWorkflowByID(r.Context(), workflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "SubmitAction")
		return
	}

	// A retry of a decision that already committed replays its result. It
	// carries the If-Match of its first attempt, stale by now, so the replay
	// is recognised before the version check.
	meta := h.commandMeta(r, correlationID, req.Action, derefString(req.Rationale), derefString(req.CausationID), workflowInstanceID)
	if h.replayDecision(w, r, instanceForAuthzCheck, principalID, meta, correlationID, "SubmitAction") {
		return
	}

	// API-3: optimistic concurrency via If-Match header
	if !requireIfMatch(w, r, instanceForAuthzCheck.RowVersion) {
		return
	}

	// Segregation of Duties (docs/original_doc/zoiko_suite_doc1.txt §12.3),
	// defense-in-depth: the principal who initiated the workflow may never
	// submit an approve/reject action on it, regardless of whether they are
	// (incorrectly) recorded as an assigned approver for the current stage.
	// This covers instances created before CreateWorkflow's validation
	// existed, or via any path that bypasses it.
	if principalID == instanceForAuthzCheck.InitiatedBy {
		writeJSON(w, r, http.StatusForbidden, map[string]string{"error": "self_approval_not_allowed", "message": domain.ErrSelfApprovalNotAllowed.Error()})
		return
	}

	// Verify transition edge exists in pinned state-machine definition (ZS-STATE-001 §4 step 4)
	targetState := "APPROVED"
	if req.Action == "REJECT" {
		targetState = "REJECTED"
	}
	if edgeErr := svcenvelope.ValidateTransitionEdge("workflow_instance", instanceForAuthzCheck.WorkflowStatus, targetState); edgeErr != nil {
		var illegalErr *svcenvelope.IllegalEdgeError
		if errors.As(edgeErr, &illegalErr) {
			writeJSON(w, r, http.StatusConflict, map[string]any{
				"error":           "invalid_transition",
				"message":         illegalErr.Error(),
				"from_state":      illegalErr.FromState,
				"to_state":        illegalErr.ToState,
				"reason_family":   string(illegalErr.ReasonFamily),
				"reason_code":     string(illegalErr.ReasonCode),
				"exception_class": string(illegalErr.ExceptionClass),
			})
			return
		}
	}

	// Resolve the current stage: it names the approver (or the role) the
	// authorization question is about.
	currentStage, err := h.store.FindCurrentStage(r.Context(), workflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "SubmitAction")
		return
	}

	attrs := map[string]string{
		authz.AttrWorkflowType: instanceForAuthzCheck.WorkflowType,
		authz.AttrStageOrder:   strconv.Itoa(currentStage.StageOrder),
	}
	if currentStage.ApproverRole != nil && *currentStage.ApproverRole != "" {
		attrs[authz.AttrApproverRole] = *currentStage.ApproverRole
	}
	authority, err := h.authz.CheckApprovalAllowed(r.Context(), principalID, instanceForAuthzCheck.LegalEntityID, instanceForAuthzCheck.InitiatedBy, attrs)
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrAuthorizationDenied):
			writeJSON(w, r, http.StatusForbidden, map[string]string{"error": "authorization_denied"})
		default:
			h.log.Error("SubmitAction: authorization-svc unavailable — failing closed",
				zap.String("correlation_id", correlationID), zap.Error(err))
			writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "authorization_service_unavailable"})
		}
		return
	}

	actingAs, assignedApproverID := "", ""
	switch {
	case instanceForAuthzCheck.WorkflowStatus == domain.WorkflowStatusEscalated &&
		instanceForAuthzCheck.EscalationTarget != nil && *instanceForAuthzCheck.EscalationTarget == principalID:
		actingAs = "escalation"
	case currentStage.StageType == domain.StageTypeRole:
		actingAs = "role"
	case currentStage.ApproverPrincipalID != "" && currentStage.ApproverPrincipalID != principalID:
		// Caller is not the assigned approver — check if they're a delegate.
		delegated, err := h.authz.CheckDelegation(r.Context(), principalID, currentStage.ApproverPrincipalID, instanceForAuthzCheck.LegalEntityID)
		if err != nil {
			switch {
			case errors.Is(err, domain.ErrAuthorizationDenied):
				writeJSON(w, r, http.StatusForbidden, map[string]string{"error": "wrong_approver"})
			default:
				h.log.Error("SubmitAction: authorization-svc unavailable for delegation check — failing closed",
					zap.String("correlation_id", correlationID), zap.Error(err))
				writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "authorization_service_unavailable"})
			}
			return
		}
		// Delegate authorized: use the assigned approver's ID for stage lookup.
		assignedApproverID = currentStage.ApproverPrincipalID
		authority.DelegationID = delegated.DelegationID
		if authority.Basis == "" {
			authority.Basis = delegated.Basis
		}
	}

	instance, stage, transitioned, err := h.store.SubmitAction(r.Context(), domain.SubmitActionParams{
		WorkflowInstanceID: workflowInstanceID, ActorPrincipalID: principalID, AssignedApproverID: assignedApproverID,
		Action: req.Action, Rationale: req.Rationale, CausationID: req.CausationID,
		ActingAs: actingAs, Authority: authority, Meta: meta,
	})
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrWorkflowNotFound):
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "workflow_not_found"})
		case errors.Is(err, domain.ErrWrongApprover):
			writeJSON(w, r, http.StatusForbidden, map[string]string{"error": "wrong_approver"})
		case errors.Is(err, domain.ErrInvalidTransition):
			writeJSON(w, r, http.StatusConflict, map[string]any{
				"error":           "invalid_transition",
				"reason_family":   string(svcenvelope.ReasonFamilyReject),
				"reason_code":     string(svcenvelope.ReasonRejectPolicyNotMet),
				"exception_class": string(svcenvelope.ExceptionClassBusinessRule),
			})
		default:
			h.log.Error("SubmitAction: store unavailable", zap.String("correlation_id", correlationID), zap.Error(err))
			writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "store_unavailable"})
		}
		return
	}

	h.log.Info("workflow action submitted",
		zap.String("workflow_instance_id", workflowInstanceID),
		zap.String("action", req.Action),
		zap.Bool("transitioned", transitioned),
		zap.String("workflow_status", instance.WorkflowStatus),
		zap.String("correlation_id", correlationID),
	)
	writeJSONWithETag(w, r, http.StatusOK, workflowResponse{WorkflowInstance: instance, Stages: []*domain.WorkflowStage{stage}, DecisionID: decisionIDFor(meta, transitioned)}, instance.RowVersion)
}

// replayDecision answers a retried decision from what it committed the first
// time: 200 with the instance as it is now, the stage that was decided and the
// original ledger decision id, marked Idempotent-Replayed. The key used with
// another body, or by another principal, is 409 idempotency_mismatch. It
// returns false when the key committed nothing yet (the caller goes on).
func (h *Handler) replayDecision(w http.ResponseWriter, r *http.Request, instance *domain.WorkflowInstance, principalID string, meta domain.CommandMeta, correlationID, op string) bool {
	replay, err := h.store.FindCommandReplay(r.Context(), instance.WorkflowInstanceID, meta)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, op)
		return true
	}
	if replay == nil {
		return false
	}
	if replay.ActedBy != principalID {
		writeStoreErr(w, r, h.log, domain.ErrIdempotencyMismatch, correlationID, op)
		return true
	}
	stages, err := h.store.FindStagesByWorkflowID(r.Context(), instance.WorkflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, op)
		return true
	}
	decided := []*domain.WorkflowStage{}
	for _, st := range stages {
		if replay.StageOrder != nil && st.StageOrder == *replay.StageOrder {
			decided = append(decided, st)
		}
	}
	w.Header().Set("Idempotent-Replayed", "true")
	writeJSONWithETag(w, r, http.StatusOK, workflowResponse{WorkflowInstance: instance, Stages: decided, DecisionID: derefString(replay.DecisionID)}, instance.RowVersion)
	return true
}

// ── POST /v1/workflows/{id}/quorum-votes ─────────────────────────────────────

// SubmitQuorumVote casts one eligible approver's vote against the
// workflow's current QUORUM stage (ZS-SVC-R-001 §5.1/§8.3). Mirrors
// SubmitAction's authorization/validation shape but calls the store's
// separate SubmitQuorumVote path — see that method's own doc comment
// for why quorum voting is not threaded through SubmitAction itself.
func (h *Handler) SubmitQuorumVote(w http.ResponseWriter, r *http.Request) {
	workflowInstanceID := chi.URLParam(r, "workflow_instance_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	// The one action route that never checked its path id (row 54).
	if !isValidUUID(workflowInstanceID) {
		writeError(w, r, http.StatusBadRequest, "invalid_uuid", "workflow_instance_id must be a valid UUID", correlationID, nil)
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	var req submitQuorumVoteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json", "message": err.Error()})
		return
	}
	if req.Action != "APPROVE" && req.Action != "REJECT" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "action", "message": "must be APPROVE or REJECT"})
		return
	}
	if refuseRejectWithoutRationale(w, r, req.Action, req.Rationale) || h.refuseNonHumanApprover(w, r, principalID) {
		return
	}

	instanceForAuthzCheck, err := h.store.FindWorkflowByID(r.Context(), workflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "SubmitQuorumVote")
		return
	}

	// A retried vote that already committed replays (see SubmitAction).
	meta := h.commandMeta(r, correlationID, req.Action, derefString(req.Rationale), derefString(req.CausationID), workflowInstanceID)
	if h.replayDecision(w, r, instanceForAuthzCheck, principalID, meta, correlationID, "SubmitQuorumVote") {
		return
	}

	// API-3: optimistic concurrency via If-Match header
	if !requireIfMatch(w, r, instanceForAuthzCheck.RowVersion) {
		return
	}

	// Segregation of Duties, defense-in-depth — same guard as
	// SubmitAction: the initiator may never vote on their own workflow,
	// regardless of whether CreateWorkflow's own pool validation was
	// somehow bypassed.
	if principalID == instanceForAuthzCheck.InitiatedBy {
		writeJSON(w, r, http.StatusForbidden, map[string]string{"error": "self_approval_not_allowed", "message": domain.ErrSelfApprovalNotAllowed.Error()})
		return
	}

	currentStage, err := h.store.FindCurrentStage(r.Context(), workflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "SubmitQuorumVote")
		return
	}
	authority, err := h.authz.CheckApprovalAllowed(r.Context(), principalID, instanceForAuthzCheck.LegalEntityID, instanceForAuthzCheck.InitiatedBy,
		map[string]string{
			authz.AttrWorkflowType: instanceForAuthzCheck.WorkflowType,
			authz.AttrStageOrder:   strconv.Itoa(currentStage.StageOrder),
		})
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrAuthorizationDenied):
			writeJSON(w, r, http.StatusForbidden, map[string]string{"error": "authorization_denied"})
		default:
			h.log.Error("SubmitQuorumVote: authorization-svc unavailable — failing closed",
				zap.String("correlation_id", correlationID), zap.Error(err))
			writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "authorization_service_unavailable"})
		}
		return
	}

	// A signature on a signature-bound workflow: Authorization says, now,
	// which accepted offices the signer holds (Doc 02 §4.2).
	var offices []string
	if ss, ok := h.signatoryStore(); ok && req.Action == "APPROVE" {
		binding, err := ss.FindSignatoryBinding(r.Context(), workflowInstanceID)
		if err != nil {
			writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "store_unavailable"})
			return
		}
		if binding != nil {
			requirement, err := domain.ParseSignatureRequirement(binding.Requirement)
			if err != nil {
				writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "store_unavailable"})
				return
			}
			offices, err = h.signerOffices(r.Context(), principalID, instanceForAuthzCheck.LegalEntityID, instanceForAuthzCheck.InitiatedBy, requirement)
			if err != nil {
				h.log.Error("SubmitQuorumVote: authorization-svc unavailable for signer offices — failing closed",
					zap.String("correlation_id", correlationID), zap.Error(err))
				writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "authorization_service_unavailable"})
				return
			}
			if len(offices) == 0 {
				writeJSON(w, r, http.StatusForbidden, map[string]any{"error": "signer_not_eligible",
					"message": domain.ErrSignerNotEligible.Error(), "accepted_offices": requirement.AcceptedOffices()})
				return
			}
		}
	}

	instance, stage, transitioned, err := h.store.SubmitQuorumVote(r.Context(), domain.SubmitQuorumVoteParams{
		WorkflowInstanceID: workflowInstanceID, ActorPrincipalID: principalID, Action: req.Action,
		Rationale: req.Rationale, CausationID: req.CausationID, Authority: authority, Meta: meta,
		SignerOffices: offices, DocumentHash: strings.TrimSpace(req.DocumentHash),
	})
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrWorkflowNotFound):
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "workflow_not_found"})
		case errors.Is(err, domain.ErrNotQuorumStage):
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "not_quorum_stage"})
		case errors.Is(err, domain.ErrNotEligibleQuorumApprover):
			writeJSON(w, r, http.StatusForbidden, map[string]string{"error": "not_eligible_quorum_approver"})
		case errors.Is(err, domain.ErrSignatureDocumentChanged):
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "signature_document_changed",
				"reason_code": "SIGNATURE_DOCUMENT_CHANGED", "message": err.Error()})
		case errors.Is(err, domain.ErrSignatureOutOfOrder):
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "signature_out_of_order", "message": err.Error()})
		case errors.Is(err, domain.ErrSignerNotEligible):
			writeJSON(w, r, http.StatusForbidden, map[string]string{"error": "signer_not_eligible", "message": err.Error()})
		case errors.Is(err, domain.ErrInvalidTransition):
			writeJSON(w, r, http.StatusConflict, map[string]any{
				"error":           "invalid_transition",
				"reason_family":   string(svcenvelope.ReasonFamilyReject),
				"reason_code":     string(svcenvelope.ReasonRejectPolicyNotMet),
				"exception_class": string(svcenvelope.ExceptionClassBusinessRule),
			})
		default:
			h.log.Error("SubmitQuorumVote: store unavailable", zap.String("correlation_id", correlationID), zap.Error(err))
			writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "store_unavailable"})
		}
		return
	}

	h.log.Info("workflow quorum vote submitted",
		zap.String("workflow_instance_id", workflowInstanceID),
		zap.String("action", req.Action),
		zap.Bool("transitioned", transitioned),
		zap.String("workflow_status", instance.WorkflowStatus),
		zap.String("correlation_id", correlationID),
	)
	writeJSONWithETag(w, r, http.StatusOK, workflowResponse{WorkflowInstance: instance, Stages: []*domain.WorkflowStage{stage}, DecisionID: decisionIDFor(meta, transitioned)}, instance.RowVersion)
}

// ── Lifecycle authorization (cancel / escalate / invalidate) ─────────────────

// Cancel and escalate used to be checked against WORKFLOW_APPROVE, and
// invalidate against nothing, so anyone who could approve in a legal entity
// could cancel or escalate every workflow in it. Each now has its own action,
// and acting on a workflow you take no part in needs the administrative one.
const (
	actionWorkflowCancel     = "WORKFLOW_CANCEL"
	actionWorkflowEscalate   = "WORKFLOW_ESCALATE"
	actionWorkflowInvalidate = "WORKFLOW_INVALIDATE"
	actionWorkflowAdminister = "WORKFLOW_ADMINISTER"
	actionWorkflowDefine     = "WORKFLOW_DEFINE"
	actionWorkflowEscalateTo = "WORKFLOW_ESCALATE_TO"
)

// platformScopeSentinel is the legal_entity_id that goes to authorization-svc
// for an act that belongs to no single legal entity (workflow definition
// lifecycle). authorization-svc accepts this literal and resolves it to its
// configured platform-scope entity (AUTHZ_PLATFORM_SCOPE_ENTITY_ID). It
// refuses an empty legal_entity_id with a 400 — which this service can only
// read as the authorization plane being down, so sending "" made every
// definition route fail closed with a 503 against a live authorization-svc.
// Must stay in lockstep with authorization-svc's handler.PlatformScopeSentinel.
const platformScopeSentinel = "PLATFORM"

// actionWorkflowRead gates every read of an instance, its evidence and the
// definitions. Reads were tenant-scoped only: anyone holding a tenant header
// could read the tenant's whole approval history (GCP §2 invariant #3, "read
// strongly scoped").
const actionWorkflowRead = "WORKFLOW_READ"

// Read authorization modes (WORKFLOW_READ_AUTHZ).
const (
	ReadAuthzEnforce = "enforce"
	ReadAuthzWarn    = "warn"
	ReadAuthzOff     = "off"
)

// WithReadAuthz sets the read-authorization mode: enforce (default), warn
// (log a refusal and serve the read — for a rollout while role templates are
// granted) or off.
func (h *Handler) WithReadAuthz(mode string) *Handler {
	h.readAuthz = strings.ToLower(strings.TrimSpace(mode))
	return h
}

// authorizeRead decides a read. instance nil means a tenant-wide read (the
// pending list, definitions), authorized at the platform scope. A participant
// — the initiator, an approver of the current stage, the escalation owner, or
// someone who already decided on it — reads its own instance without the
// grant; anyone else needs WORKFLOW_READ on the instance's legal entity.
// Writes the 403/503 and returns false when the caller must stop.
func (h *Handler) authorizeRead(w http.ResponseWriter, r *http.Request, instance *domain.WorkflowInstance, principalID, correlationID, op string) bool {
	if h.readAuthz == ReadAuthzOff {
		return true
	}
	entity, owner := platformScopeSentinel, principalID
	if instance != nil {
		if principalID == instance.InitiatedBy {
			return true
		}
		if instance.EscalationTarget != nil && *instance.EscalationTarget != "" && *instance.EscalationTarget == principalID {
			return true
		}
		onStage, err := h.store.IsCurrentStageApprover(r.Context(), instance.WorkflowInstanceID, principalID)
		if err == nil && onStage {
			return true
		}
		// Decision history (ZS-MW-TA-001): a past decider opens what they
		// decided, after the route has moved past them.
		acted, err := h.store.HasActedOn(r.Context(), instance.WorkflowInstanceID, principalID)
		if err == nil && acted {
			return true
		}
		entity, owner = instance.LegalEntityID, instance.InitiatedBy
	}
	err := h.authz.CheckAllowed(r.Context(), principalID, entity, actionWorkflowRead, owner)
	if err == nil {
		return true
	}
	if h.readAuthz == ReadAuthzWarn {
		h.log.Warn(op+": read not authorized — served because WORKFLOW_READ_AUTHZ=warn",
			zap.String("principal_id", principalID), zap.String("correlation_id", correlationID), zap.Error(err))
		return true
	}
	if errors.Is(err, domain.ErrAuthorizationDenied) {
		writeError(w, r, http.StatusForbidden, "authorization_denied", "principal is not authorized to read this workflow", correlationID,
			map[string]any{"action_type": actionWorkflowRead})
		return false
	}
	h.log.Error(op+": authorization-svc unavailable — failing closed", zap.String("correlation_id", correlationID), zap.Error(err))
	writeError(w, r, http.StatusServiceUnavailable, "authorization_service_unavailable", "authorization service unavailable", correlationID,
		map[string]any{"retryable": true})
	return false
}

// authorizeLifecycle asks authorization-svc whether principalID may perform
// action on instance, failing closed. The initiator goes along as the resource
// owner, so an own-object rule declared for the action still applies. Writes
// the 403 / 503 itself and returns false when the caller must stop.
// For workflow definition operations (instance == nil), uses platform scope.
func (h *Handler) authorizeLifecycle(w http.ResponseWriter, r *http.Request, instance *domain.WorkflowInstance, principalID, action, correlationID, op string) bool {
	_, ok := h.authorizeLifecycleCommand(w, r, instance, principalID, action, correlationID, op)
	return ok
}

// authorizeLifecycleCommand is authorizeLifecycle for commands that are
// written as lifecycle transitions: it returns the authorization-svc decision
// so the ledger record and outbox event carry the access_decision_id and
// basis, the same lineage approval decisions already record.
func (h *Handler) authorizeLifecycleCommand(w http.ResponseWriter, r *http.Request, instance *domain.WorkflowInstance, principalID, action, correlationID, op string) (domain.ActionAuthority, bool) {
	var legalEntityID string
	if instance != nil {
		legalEntityID = instance.LegalEntityID
	} else {
		// Workflow definition operations use platform scope
		legalEntityID = platformScopeSentinel
	}
	var initiatedBy string
	if instance != nil {
		initiatedBy = instance.InitiatedBy
	} else {
		initiatedBy = principalID
	}
	authority, err := h.authz.CheckAllowedWithAuthority(r.Context(), principalID, legalEntityID, action, initiatedBy)
	if err == nil {
		return authority, true
	}
	if errors.Is(err, domain.ErrAuthorizationDenied) {
		writeError(w, r, http.StatusForbidden, "authorization_denied", "principal is not authorized for "+action+" on this workflow", correlationID, map[string]any{
			"action_type": action,
		})
		return domain.ActionAuthority{}, false
	}
	h.log.Error(op+": authorization-svc unavailable — failing closed",
		zap.String("correlation_id", correlationID), zap.String("action_type", action), zap.Error(err))
	writeError(w, r, http.StatusServiceUnavailable, "authorization_service_unavailable", "authorization service unavailable", correlationID, map[string]any{
		"retryable": true,
	})
	return domain.ActionAuthority{}, false
}

// ── POST /v1/workflows/{id}/escalate ─────────────────────────────────────────

// EscalateWorkflow handles POST /v1/workflows/{workflow_instance_id}/escalate.
//
// Response: 200 escalated (or idempotent no-op) / 400 invalid UUID / 401 no verified principal or tenant / 403 authorization denied / 404 not found / 409 illegal transition / 503 unavailable.
func (h *Handler) EscalateWorkflow(w http.ResponseWriter, r *http.Request) {
	workflowInstanceID := chi.URLParam(r, "workflow_instance_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	if !isValidUUID(workflowInstanceID) {
		writeError(w, r, http.StatusBadRequest, "invalid_uuid", "workflow_instance_id must be a valid UUID", correlationID, nil)
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	instanceForAuthzCheck, err := h.store.FindWorkflowByID(r.Context(), workflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "EscalateWorkflow")
		return
	}

	// API-3: optimistic concurrency via If-Match header
	if !requireIfMatch(w, r, instanceForAuthzCheck.RowVersion) {
		return
	}

	// The initiator chasing their request, or an approver sitting on the
	// current stage, escalates under WORKFLOW_ESCALATE; anyone else is acting
	// on someone else's workflow and needs WORKFLOW_ADMINISTER.
	action := actionWorkflowAdminister
	if principalID == instanceForAuthzCheck.InitiatedBy {
		action = actionWorkflowEscalate
	} else {
		onStage, err := h.store.IsCurrentStageApprover(r.Context(), workflowInstanceID, principalID)
		if err != nil {
			writeStoreErr(w, r, h.log, err, correlationID, "EscalateWorkflow")
			return
		}
		if onStage {
			action = actionWorkflowEscalate
		}
	}
	authority, ok := h.authorizeLifecycleCommand(w, r, instanceForAuthzCheck, principalID, action, correlationID, "EscalateWorkflow")
	if !ok {
		return
	}

	instance, _, err := h.store.EscalateWorkflow(r.Context(), workflowInstanceID, principalID,
		domain.LifecycleCommand{Authority: authority, Meta: h.commandMeta(r, correlationID, "ESCALATE", workflowInstanceID)})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "EscalateWorkflow")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, instance, instance.RowVersion)
}

// ── POST /v1/workflows/{id}/cancel ───────────────────────────────────────────

// CancelWorkflow handles POST /v1/workflows/{workflow_instance_id}/cancel.
//
// Response: 200 cancelled (or idempotent no-op) / 400 invalid UUID / 401 no verified principal or tenant / 403 authorization denied / 404 not found / 409 illegal transition (already terminal) / 503 unavailable.
func (h *Handler) CancelWorkflow(w http.ResponseWriter, r *http.Request) {
	workflowInstanceID := chi.URLParam(r, "workflow_instance_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	if !isValidUUID(workflowInstanceID) {
		writeError(w, r, http.StatusBadRequest, "invalid_uuid", "workflow_instance_id must be a valid UUID", correlationID, nil)
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	instanceForAuthzCheck, err := h.store.FindWorkflowByID(r.Context(), workflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "CancelWorkflow")
		return
	}

	// API-3: optimistic concurrency via If-Match header
	if !requireIfMatch(w, r, instanceForAuthzCheck.RowVersion) {
		return
	}

	// The initiator withdrawing their own request cancels under
	// WORKFLOW_CANCEL; cancelling anyone else's workflow is an administrative
	// act and needs WORKFLOW_ADMINISTER.
	action := actionWorkflowAdminister
	if principalID == instanceForAuthzCheck.InitiatedBy {
		action = actionWorkflowCancel
	}
	authority, ok := h.authorizeLifecycleCommand(w, r, instanceForAuthzCheck, principalID, action, correlationID, "CancelWorkflow")
	if !ok {
		return
	}

	instance, _, err := h.store.CancelWorkflow(r.Context(), workflowInstanceID, principalID,
		domain.LifecycleCommand{Authority: authority, Meta: h.commandMeta(r, correlationID, "CANCEL", workflowInstanceID)})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "CancelWorkflow")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, instance, instance.RowVersion)
}

// ── POST /v1/workflows/{id}/invalidate ───────────────────────────────────────

type invalidateWorkflowRequest struct {
	ReasonCode   string   `json:"reason_code"`
	Narrative    *string  `json:"narrative,omitempty"`
	EvidenceRefs []string `json:"evidence_refs,omitempty"`
	CausationID  *string  `json:"causation_id,omitempty"`
}

// InvalidateWorkflow handles POST /v1/workflows/{workflow_instance_id}/invalidate per ZS-STATE-001 §6.1 / §7.
//
// Transitions a PENDING or APPROVED workflow to INVALIDATED when its bound business
// object has materially changed or an authoritative policy invalidates it.
//
// Response: 200 invalidated (or idempotent no-op) / 400 invalid UUID / 400 invalid reason / 401 no verified principal or tenant / 403 authorization denied / 404 not found / 409 illegal transition / 503 unavailable.
func (h *Handler) InvalidateWorkflow(w http.ResponseWriter, r *http.Request) {
	workflowInstanceID := chi.URLParam(r, "workflow_instance_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	if !isValidUUID(workflowInstanceID) {
		writeError(w, r, http.StatusBadRequest, "invalid_uuid", "workflow_instance_id must be a valid UUID", correlationID, nil)
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	var req invalidateWorkflowRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json", "message": err.Error()})
		return
	}

	reasonCode := strings.TrimSpace(req.ReasonCode)
	if reasonCode == "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": "reason_code"})
		return
	}

	// Validate governed reason code per ZS-STATE-001 §16 and Appendix B
	_, validatedCode, parseErr := svcenvelope.ParseReason(reasonCode)
	if parseErr != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error":   "invalid_reason_code",
			"message": fmt.Sprintf("reason code %q is not registered in ZS-STATE-001 Appendix B: %v", reasonCode, parseErr),
		})
		return
	}
	canonicalReason := string(validatedCode)

	// Build and validate canonical transition command (ZS-STATE-001 §4)
	env := svcenvelope.Parse(r)
	if env.TenantID == "" {
		env.TenantID = tenantScope
	}
	if env.ActorSubjectID == "" {
		env.ActorSubjectID = principalID
	}
	if env.CorrelationID == "" {
		env.CorrelationID = correlationID
	}
	if env.IdempotencyKey == "" {
		env.IdempotencyKey = r.Header.Get("Idempotency-Key")
		if env.IdempotencyKey == "" {
			env.IdempotencyKey = "inv-" + workflowInstanceID
		}
	}
	if env.SourceChannel == "" {
		env.SourceChannel = svcenvelope.ChannelWeb
	}
	// X-Expected-Version is a mandatory optimistic-concurrency precondition
	// for governed transitions. Never synthesise a default: doing so would
	// turn a caller's stale write into an unguarded update.
	env.ExpectedVersion = r.Header.Get("X-Expected-Version")
	if env.ExpectedVersion == "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error":   "missing_expected_version",
			"message": "X-Expected-Version header is required for governed transitions",
		})
		return
	}

	payload := &svcenvelope.TransitionPayload{
		ReasonCode:   canonicalReason,
		EvidenceRefs: req.EvidenceRefs,
	}
	if req.Narrative != nil {
		payload.Narrative = *req.Narrative
	}
	cmd, cmdErr := svcenvelope.NewTransitionCommand(
		env,
		"workflow_instance",
		workflowInstanceID,
		"invalidate",
		payload,
	)
	if cmdErr != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_transition_command", "message": cmdErr.Error()})
		return
	}

	existing, findErr := h.store.FindWorkflowByID(r.Context(), workflowInstanceID)
	if findErr != nil {
		writeStoreErr(w, r, h.log, findErr, correlationID, "InvalidateWorkflow")
		return
	}

	// API-3: optimistic concurrency via If-Match header
	if !requireIfMatch(w, r, existing.RowVersion) {
		return
	}

	// Invalidation is a system transition: the service that owns the bound
	// business object calls it when that object changes. It has no participant
	// rule, only its own permission.
	authority, ok := h.authorizeLifecycleCommand(w, r, existing, principalID, actionWorkflowInvalidate, correlationID, "InvalidateWorkflow")
	if !ok {
		return
	}

	// Verify transition edge exists in pinned state-machine definition (ZS-STATE-001 §4 step 4).
	// An already-INVALIDATED workflow skips it: INVALIDATED -> INVALIDATED is
	// no edge, so a plain retry answered 409 and never reached the store's
	// idempotent no-op (N-1).
	if existing.WorkflowStatus == domain.WorkflowStatusInvalidated {
		writeJSON(w, r, http.StatusOK, existing)
		return
	}
	if edgeErr := svcenvelope.ValidateTransitionEdge("workflow_instance", existing.WorkflowStatus, "INVALIDATED"); edgeErr != nil {
		var illegalErr *svcenvelope.IllegalEdgeError
		if errors.As(edgeErr, &illegalErr) {
			writeJSON(w, r, http.StatusConflict, map[string]any{
				"error":           "invalid_transition",
				"message":         illegalErr.Error(),
				"from_state":      illegalErr.FromState,
				"to_state":        illegalErr.ToState,
				"reason_family":   string(illegalErr.ReasonFamily),
				"reason_code":     string(illegalErr.ReasonCode),
				"exception_class": string(illegalErr.ExceptionClass),
			})
			return
		}
	}

	instance, transitioned, err := h.store.InvalidateWorkflow(r.Context(), domain.InvalidateWorkflowParams{
		WorkflowInstanceID: workflowInstanceID,
		TenantID:           tenantScope,
		ActorPrincipalID:   principalID,
		ReasonCode:         canonicalReason,
		Narrative:          req.Narrative,
		EvidenceRefs:       req.EvidenceRefs,
		CorrelationID:      correlationID,
		CausationID:        req.CausationID,
		ExpectedVersion:    &cmd.ExpectedObjectVersion,
		Authority:          authority,
		Meta: h.commandMeta(r, correlationID, canonicalReason, derefString(req.Narrative),
			derefString(req.CausationID), strings.Join(req.EvidenceRefs, ","), workflowInstanceID),
	})
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrConcurrencyConflict):
			writeJSON(w, r, http.StatusConflict, map[string]string{
				"error":   "concurrency_conflict",
				"message": "X-Expected-Version does not match the current workflow version",
			})
		case errors.Is(err, domain.ErrWorkflowNotFound):
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "workflow_not_found"})
		case errors.Is(err, domain.ErrInvalidTransition):
			writeJSON(w, r, http.StatusConflict, map[string]any{
				"error":           "invalid_transition",
				"message":         "cannot invalidate a workflow in terminal rejected or cancelled state",
				"reason_family":   string(svcenvelope.ReasonFamilyReject),
				"reason_code":     string(svcenvelope.ReasonRejectPolicyNotMet),
				"exception_class": string(svcenvelope.ExceptionClassBusinessRule),
			})
		default:
			h.log.Error("InvalidateWorkflow: store unavailable", zap.String("correlation_id", correlationID), zap.Error(err))
			writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "store_unavailable"})
		}
		return
	}

	if transitioned {
		// Event publication is handled by the transactional outbox (outbox_events),
		// written atomically in InvalidateWorkflow's DB transaction.
		h.log.Info("workflow invalidated",
			zap.String("workflow_instance_id", workflowInstanceID),
			zap.String("reason_code", reasonCode),
			zap.String("actor_id", principalID),
			zap.String("correlation_id", correlationID),
		)

		// Record governance decision per GOV §1 "No evidence afterthought"
	}
	writeJSONWithETag(w, r, http.StatusOK, instance, instance.RowVersion)
}

// ── POST /v1/workflows/{id}/verify-release ───────────────────────────────────

type verifyReleaseRequest struct {
	ExpectedSubjectVersion    *int   `json:"expected_subject_version,omitempty"`
	CurrentSubjectFingerprint string `json:"current_subject_fingerprint"`
	// CurrentSignatoryDecisionID is a fresh policy-svc decision for the same
	// resource and document; required to release a signature-bound workflow.
	CurrentSignatoryDecisionID string `json:"current_signatory_decision_id,omitempty"`
}

// VerifyRelease handles POST /v1/workflows/{workflow_instance_id}/verify-release.
//
// Evaluates the Critical Release Rule per ZS-STATE-001 §6.1, Invariants I-06, I-07, T-02, T-04:
// confirms that the workflow is APPROVED, bound to a subject, that versions match, and that the
// current material fingerprint matches the approved fingerprint without stale divergence.
//
// Response:
//
//	200 OK: {"can_release": true, "status": "VALID", ...}
//	409 Conflict: {"can_release": false, "status": "INVALID", "reason": "...", ...}
//	400 Bad Request: missing or invalid input
//	404 Not Found: workflow does not exist
//	503 Service Unavailable: store unavailable
func (h *Handler) VerifyRelease(w http.ResponseWriter, r *http.Request) {
	workflowInstanceID := chi.URLParam(r, "workflow_instance_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	if !isValidUUID(workflowInstanceID) {
		writeError(w, r, http.StatusBadRequest, "invalid_uuid", "workflow_instance_id must be a valid UUID", correlationID, nil)
		return
	}

	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	// Resolve the workflow first so authorization is evaluated against its
	// legal entity and initiator.
	instanceForAuthz, err := h.store.FindWorkflowByID(r.Context(), workflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "VerifyRelease")
		return
	}

	// verify-release evaluates; it changes nothing, so If-Match (API-3, for
	// mutations) is optional here. A caller that sends one binds the answer to
	// the version it read, and a stale one is still 412. Requiring it (428)
	// broke every caller that only asks the question: obligations-svc's
	// waiver and exemption checks (workflowclient.VerifyApproval) send none,
	// so each one failed closed (found by the live test of 26 Nov 2026).
	if r.Header.Get("If-Match") != "" && !requireIfMatch(w, r, instanceForAuthz.RowVersion) {
		return
	}

	// Who may ask is who may read the workflow: its requester, its current
	// approver, or a WORKFLOW_READ holder on its legal entity (authorizeRead,
	// fail closed). The answer tells them nothing a GET of the workflow does
	// not (status, bound subject fingerprint). It used to need the APPROVAL
	// authority, which the requester never holds over their own request (the
	// own-object rule), so obligations-svc — which asks as the person waiving
	// a clock, normally the one who requested the waiver — was refused 403 on
	// every waiver (found by the live test of 26 Nov 2026).
	if !h.authorizeRead(w, r, instanceForAuthz, principalID, correlationID, "VerifyRelease") {
		return
	}

	var req verifyReleaseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json", "message": err.Error()})
		return
	}

	fp := strings.TrimSpace(req.CurrentSubjectFingerprint)
	if fp == "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": "current_subject_fingerprint"})
		return
	}
	if !svcenvelope.IsValidFingerprint(fp) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error":   "invalid_subject_fingerprint",
			"message": "current_subject_fingerprint must match sha256:<64 lowercase hex characters>",
		})
		return
	}
	if req.ExpectedSubjectVersion != nil && *req.ExpectedSubjectVersion < 0 {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error":   "invalid_subject_version",
			"message": "expected_subject_version must be non-negative",
		})
		return
	}

	res, err := h.store.VerifyRelease(r.Context(), domain.VerifyReleaseParams{
		WorkflowInstanceID:        workflowInstanceID,
		TenantID:                  svcmiddleware.TenantFromContext(r.Context()),
		ExpectedSubjectVersion:    req.ExpectedSubjectVersion,
		CurrentSubjectFingerprint: fp,
	})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "VerifyRelease")
		return
	}

	// A signature-bound workflow is released only if the signature
	// requirement in force NOW is still met by the signatures given
	// (Doc 02 §8.4: none waived because an earlier decision said PERMIT).
	if ss, ok := h.signatoryStore(); ok && res.CanRelease {
		binding, err := ss.FindSignatoryBinding(r.Context(), workflowInstanceID)
		if err != nil {
			writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "store_unavailable"})
			return
		}
		if binding != nil {
			reason, ok := h.signatureReleaseCheck(w, r, instanceForAuthz, binding, strings.TrimSpace(req.CurrentSignatoryDecisionID), principalID, correlationID)
			if !ok {
				return
			}
			if reason != "" {
				res.CanRelease, res.Status, res.Reason = false, "INVALID", &reason
			}
		}
	}

	if !res.CanRelease {
		writeJSON(w, r, http.StatusConflict, res)
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, res, instanceForAuthz.RowVersion)
}

// ── Workflow Definition Handlers (WFC-02) ───────────────────────────────────

type createWorkflowDefinitionRequest struct {
	TenantID     string  `json:"tenant_id"`
	WorkflowType string  `json:"workflow_type"`
	Version      int     `json:"version"`
	StagesJSON   []byte  `json:"stages_json"`
	Name         *string `json:"name,omitempty"`
	Description  *string `json:"description,omitempty"`
	// Emergency approval (WF-S25): off unless the author turns it on and names
	// what it may bypass; the route's maker-checker approval covers it.
	EmergencyAllowed    bool     `json:"emergency_allowed,omitempty"`
	EmergencyConditions []string `json:"emergency_conditions,omitempty"`
}

func (req createWorkflowDefinitionRequest) missingField() string {
	switch {
	case req.TenantID == "":
		return "tenant_id"
	case req.WorkflowType == "":
		return "workflow_type"
	case req.Version <= 0:
		return "version"
	case len(req.StagesJSON) == 0:
		return "stages_json"
	default:
		return ""
	}
}

// CreateWorkflowDefinition handles POST /v1/workflow-definitions.
func (h *Handler) CreateWorkflowDefinition(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	correlationID := r.Header.Get("X-Correlation-ID")

	if !h.authorizeLifecycle(w, r, nil, principalID, actionWorkflowDefine, correlationID, "CreateWorkflowDefinition") {
		return
	}

	var req createWorkflowDefinitionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json", "message": err.Error()})
		return
	}
	if missing := req.missingField(); missing != "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": missing})
		return
	}
	if h.refuseForeignTenant(w, r, req.TenantID, tenantScope) {
		return
	}

	var conditions []string
	for _, c := range req.EmergencyConditions {
		c = strings.ToUpper(strings.TrimSpace(c))
		if c != string(domain.EmergencyConditionQuorum) && c != string(domain.EmergencyConditionTiming) {
			writeError(w, r, http.StatusBadRequest, "invalid_emergency_condition", "emergency_conditions may only name QUORUM and TIMING", correlationID, map[string]any{"field": "emergency_conditions"})
			return
		}
		conditions = append(conditions, c)
	}
	if req.EmergencyAllowed && len(conditions) == 0 {
		writeError(w, r, http.StatusBadRequest, "emergency_conditions_required", "a route that allows emergency approval names what it may bypass (QUORUM, TIMING)", correlationID, map[string]any{"field": "emergency_conditions"})
		return
	}
	if !req.EmergencyAllowed {
		conditions = nil
	}
	definition, err := h.store.CreateWorkflowDefinition(r.Context(), domain.CreateWorkflowDefinitionParams{
		TenantID:            req.TenantID,
		WorkflowType:        req.WorkflowType,
		Version:             req.Version,
		StagesJSON:          req.StagesJSON,
		Name:                req.Name,
		Description:         req.Description,
		CreatedBy:           principalID,
		EmergencyAllowed:    req.EmergencyAllowed,
		EmergencyConditions: conditions,
	})
	if err != nil {
		h.log.Error("CreateWorkflowDefinition: store unavailable", zap.String("correlation_id", correlationID), zap.Error(err))
		writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "store_unavailable"})
		return
	}
	writeJSON(w, r, http.StatusCreated, definition)
}

// ListWorkflowDefinitions handles GET /v1/workflow-definitions.
// Supports cursor paging (API-4).
func (h *Handler) ListWorkflowDefinitions(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if !h.authorizeRead(w, r, nil, principalID, r.Header.Get("X-Correlation-ID"), "ListWorkflowDefinitions") {
		return
	}

	limit := getIntQuery(r, "limit", 50)
	if limit > 200 {
		limit = 200
	}

	var cursor *domain.PaginationCursor
	if cursorStr := r.URL.Query().Get("cursor"); cursorStr != "" {
		c, err := domain.DecodePaginationCursor(cursorStr)
		if err != nil {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{
				"error":   "invalid_cursor",
				"message": "cursor is not valid",
			})
			return
		}
		cursor = c
	}

	definitions, nextCursor, err := h.store.ListWorkflowDefinitions(r.Context(), domain.ListWorkflowDefinitionsParams{
		TenantID:     tenantScope,
		WorkflowType: getOptionalQuery(r, "workflow_type"),
		IsActive:     getOptionalBoolQuery(r, "is_active"),
		Limit:        limit,
		Cursor:       cursor,
	})
	if err != nil {
		h.log.Error("ListWorkflowDefinitions: store unavailable", zap.Error(err))
		writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "store_unavailable"})
		return
	}
	if definitions == nil {
		definitions = []*domain.WorkflowDefinition{}
	}

	type listResponse struct {
		Records    []*domain.WorkflowDefinition `json:"records"`
		NextCursor string                       `json:"next_cursor,omitempty"`
	}

	resp := listResponse{
		Records: definitions,
	}
	if nextCursor != nil {
		if encoded, err := domain.EncodePaginationCursor(nextCursor); err == nil {
			resp.NextCursor = encoded
		}
	}

	writeJSON(w, r, http.StatusOK, resp)
}

// GetWorkflowDefinition handles GET /v1/workflow-definitions/{workflow_definition_id}.
func (h *Handler) GetWorkflowDefinition(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if !h.authorizeRead(w, r, nil, principalID, r.Header.Get("X-Correlation-ID"), "GetWorkflowDefinition") {
		return
	}

	workflowDefinitionID := chi.URLParam(r, "workflow_definition_id")
	if !isValidUUID(workflowDefinitionID) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_uuid", "field": "workflow_definition_id"})
		return
	}

	definition, err := h.store.GetWorkflowDefinition(r.Context(), domain.GetWorkflowDefinitionParams{
		TenantID:             tenantScope,
		WorkflowDefinitionID: &workflowDefinitionID,
	})
	if err != nil {
		if errors.Is(err, domain.ErrWorkflowNotFound) {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "workflow_definition_not_found"})
			return
		}
		h.log.Error("GetWorkflowDefinition: store unavailable", zap.Error(err))
		writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "store_unavailable"})
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, definition, definition.RowVersion)
}

// refuseUnknownDefinition fetches a workflow definition under tenant scope,
// writing 404 and returning true when it does not exist for that tenant.
// Definition lifecycle store methods (supersede/activate/suspend/retire)
// take only the definition ID, so this is their defense-in-depth tenant
// check.
func (h *Handler) refuseUnknownDefinition(w http.ResponseWriter, r *http.Request, tenantScope, definitionID, correlationID, op string) bool {
	_, err := h.store.GetWorkflowDefinition(r.Context(), domain.GetWorkflowDefinitionParams{
		TenantID:             tenantScope,
		WorkflowDefinitionID: &definitionID,
	})
	if err == nil {
		return false
	}
	if errors.Is(err, domain.ErrWorkflowNotFound) {
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "workflow_definition_not_found"})
		return true
	}
	writeStoreErr(w, r, h.log, err, correlationID, op)
	return true
}

// SupersedeWorkflowDefinition handles POST /v1/workflow-definitions/{workflow_definition_id}/supersede.
func (h *Handler) SupersedeWorkflowDefinition(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID := r.Header.Get("X-Correlation-ID")

	if !h.authorizeLifecycle(w, r, nil, principalID, actionWorkflowDefine, correlationID, "SupersedeWorkflowDefinition") {
		return
	}

	oldDefID := chi.URLParam(r, "workflow_definition_id")
	if !isValidUUID(oldDefID) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_uuid", "field": "workflow_definition_id"})
		return
	}

	// Fetch the definition to check its version for If-Match
	oldDef, err := h.store.GetWorkflowDefinition(r.Context(), domain.GetWorkflowDefinitionParams{
		TenantID:             tenantScope,
		WorkflowDefinitionID: &oldDefID,
	})
	if err != nil {
		if errors.Is(err, domain.ErrWorkflowNotFound) {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "workflow_definition_not_found"})
		} else {
			writeStoreErr(w, r, h.log, err, correlationID, "SupersedeWorkflowDefinition")
		}
		return
	}

	// API-3: optimistic concurrency via If-Match header
	if !requireIfMatch(w, r, oldDef.RowVersion) {
		return
	}

	var req struct {
		NewDefinitionID string `json:"new_definition_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json", "message": err.Error()})
		return
	}
	if req.NewDefinitionID == "" || !isValidUUID(req.NewDefinitionID) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": "new_definition_id"})
		return
	}

	def, err := h.store.SupersedeDefinition(r.Context(), domain.SupersedeDefinitionParams{
		WorkflowDefinitionID: oldDefID, NewDefinitionID: req.NewDefinitionID,
		ActorPrincipalID: principalID, CorrelationID: correlationID,
	})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "SupersedeWorkflowDefinition")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, def, def.RowVersion)
}

// ActivateWorkflowDefinition handles POST /v1/workflow-definitions/{workflow_definition_id}/activate.
func (h *Handler) ActivateWorkflowDefinition(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID := r.Header.Get("X-Correlation-ID")

	if !h.authorizeLifecycle(w, r, nil, principalID, actionWorkflowDefine, correlationID, "ActivateWorkflowDefinition") {
		return
	}

	workflowDefinitionID := chi.URLParam(r, "workflow_definition_id")
	if !isValidUUID(workflowDefinitionID) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_uuid", "field": "workflow_definition_id"})
		return
	}

	def, err := h.store.GetWorkflowDefinition(r.Context(), domain.GetWorkflowDefinitionParams{
		TenantID:             tenantScope,
		WorkflowDefinitionID: &workflowDefinitionID,
	})
	if err != nil {
		if errors.Is(err, domain.ErrWorkflowNotFound) {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "workflow_definition_not_found"})
		} else {
			writeStoreErr(w, r, h.log, err, correlationID, "ActivateWorkflowDefinition")
		}
		return
	}

	// API-3: optimistic concurrency via If-Match header
	if !requireIfMatch(w, r, def.RowVersion) {
		return
	}

	// Activate resumes a SUSPENDED route; any other state is a 409.
	resumed, err := h.store.ResumeDefinition(r.Context(), domain.SuspendDefinitionParams{
		WorkflowDefinitionID: workflowDefinitionID, ActorPrincipalID: principalID, CorrelationID: correlationID,
	})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "ActivateWorkflowDefinition")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, resumed, resumed.RowVersion)
}

// SuspendWorkflowDefinition handles POST /v1/workflow-definitions/{workflow_definition_id}/suspend.
func (h *Handler) SuspendWorkflowDefinition(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID := r.Header.Get("X-Correlation-ID")

	if !h.authorizeLifecycle(w, r, nil, principalID, actionWorkflowDefine, correlationID, "SuspendWorkflowDefinition") {
		return
	}

	workflowDefinitionID := chi.URLParam(r, "workflow_definition_id")
	if !isValidUUID(workflowDefinitionID) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_uuid", "field": "workflow_definition_id"})
		return
	}

	def, err := h.store.GetWorkflowDefinition(r.Context(), domain.GetWorkflowDefinitionParams{
		TenantID:             tenantScope,
		WorkflowDefinitionID: &workflowDefinitionID,
	})
	if err != nil {
		if errors.Is(err, domain.ErrWorkflowNotFound) {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "workflow_definition_not_found"})
		} else {
			writeStoreErr(w, r, h.log, err, correlationID, "SuspendWorkflowDefinition")
		}
		return
	}

	// API-3: optimistic concurrency via If-Match header
	if !requireIfMatch(w, r, def.RowVersion) {
		return
	}

	suspended, err := h.store.SuspendDefinition(r.Context(), domain.SuspendDefinitionParams{
		WorkflowDefinitionID: workflowDefinitionID, ActorPrincipalID: principalID, CorrelationID: correlationID,
	})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "SuspendWorkflowDefinition")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, suspended, suspended.RowVersion)
}

// RetireWorkflowDefinition handles POST /v1/workflow-definitions/{workflow_definition_id}/retire.
func (h *Handler) RetireWorkflowDefinition(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID := r.Header.Get("X-Correlation-ID")

	if !h.authorizeLifecycle(w, r, nil, principalID, actionWorkflowDefine, correlationID, "RetireWorkflowDefinition") {
		return
	}

	workflowDefinitionID := chi.URLParam(r, "workflow_definition_id")
	if !isValidUUID(workflowDefinitionID) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_uuid", "field": "workflow_definition_id"})
		return
	}

	def, err := h.store.GetWorkflowDefinition(r.Context(), domain.GetWorkflowDefinitionParams{
		TenantID:             tenantScope,
		WorkflowDefinitionID: &workflowDefinitionID,
	})
	if err != nil {
		if errors.Is(err, domain.ErrWorkflowNotFound) {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "workflow_definition_not_found"})
		} else {
			writeStoreErr(w, r, h.log, err, correlationID, "RetireWorkflowDefinition")
		}
		return
	}

	// API-3: optimistic concurrency via If-Match header
	if !requireIfMatch(w, r, def.RowVersion) {
		return
	}

	retired, err := h.store.RetireDefinition(r.Context(), domain.RetireDefinitionParams{
		WorkflowDefinitionID: workflowDefinitionID, ActorPrincipalID: principalID, CorrelationID: correlationID,
	})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "RetireWorkflowDefinition")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, retired, retired.RowVersion)
}

// ValidateDefinition handles POST /v1/workflow-definitions/{workflow_definition_id}/validate.
func (h *Handler) ValidateDefinition(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID := r.Header.Get("X-Correlation-ID")

	if !h.authorizeLifecycle(w, r, nil, principalID, actionWorkflowDefine, correlationID, "ValidateDefinition") {
		return
	}

	workflowDefinitionID := chi.URLParam(r, "workflow_definition_id")
	if !isValidUUID(workflowDefinitionID) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_uuid", "field": "workflow_definition_id"})
		return
	}

	def, err := h.store.GetWorkflowDefinition(r.Context(), domain.GetWorkflowDefinitionParams{
		TenantID:             tenantScope,
		WorkflowDefinitionID: &workflowDefinitionID,
	})
	if err != nil {
		if errors.Is(err, domain.ErrWorkflowNotFound) {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "workflow_definition_not_found"})
		} else {
			writeStoreErr(w, r, h.log, err, correlationID, "ValidateDefinition")
		}
		return
	}

	// API-3: optimistic concurrency via If-Match header
	if !requireIfMatch(w, r, def.RowVersion) {
		return
	}

	definition, err := h.store.ValidateDefinition(r.Context(), domain.ValidateDefinitionParams{
		WorkflowDefinitionID: workflowDefinitionID,
		ActorPrincipalID:     principalID,
		CorrelationID:        correlationID,
		Meta:                 h.commandMeta(r, correlationID, "VALIDATE"),
	})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "ValidateDefinition")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, definition, definition.RowVersion)
}

// SubmitDefinitionApproval handles POST /v1/workflow-definitions/{workflow_definition_id}/submit-approval.
func (h *Handler) SubmitDefinitionApproval(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID := r.Header.Get("X-Correlation-ID")

	if !h.authorizeLifecycle(w, r, nil, principalID, actionWorkflowDefine, correlationID, "SubmitDefinitionApproval") {
		return
	}

	workflowDefinitionID := chi.URLParam(r, "workflow_definition_id")
	if !isValidUUID(workflowDefinitionID) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_uuid", "field": "workflow_definition_id"})
		return
	}

	def, err := h.store.GetWorkflowDefinition(r.Context(), domain.GetWorkflowDefinitionParams{
		TenantID:             tenantScope,
		WorkflowDefinitionID: &workflowDefinitionID,
	})
	if err != nil {
		if errors.Is(err, domain.ErrWorkflowNotFound) {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "workflow_definition_not_found"})
		} else {
			writeStoreErr(w, r, h.log, err, correlationID, "SubmitDefinitionApproval")
		}
		return
	}

	// API-3: optimistic concurrency via If-Match header
	if !requireIfMatch(w, r, def.RowVersion) {
		return
	}

	definition, err := h.store.SubmitDefinitionApproval(r.Context(), domain.SubmitDefinitionApprovalParams{
		WorkflowDefinitionID: workflowDefinitionID,
		ActorPrincipalID:     principalID,
		CorrelationID:        correlationID,
		Meta:                 h.commandMeta(r, correlationID, "SUBMIT_APPROVAL"),
	})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "SubmitDefinitionApproval")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, definition, definition.RowVersion)
}

// ApproveDefinition handles POST /v1/workflow-definitions/{workflow_definition_id}/approve.
func (h *Handler) ApproveDefinition(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID := r.Header.Get("X-Correlation-ID")

	if !h.authorizeLifecycle(w, r, nil, principalID, actionWorkflowDefine, correlationID, "ApproveDefinition") {
		return
	}

	workflowDefinitionID := chi.URLParam(r, "workflow_definition_id")
	if !isValidUUID(workflowDefinitionID) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_uuid", "field": "workflow_definition_id"})
		return
	}

	def, err := h.store.GetWorkflowDefinition(r.Context(), domain.GetWorkflowDefinitionParams{
		TenantID:             tenantScope,
		WorkflowDefinitionID: &workflowDefinitionID,
	})
	if err != nil {
		if errors.Is(err, domain.ErrWorkflowNotFound) {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "workflow_definition_not_found"})
		} else {
			writeStoreErr(w, r, h.log, err, correlationID, "ApproveDefinition")
		}
		return
	}

	// API-3: optimistic concurrency via If-Match header
	if !requireIfMatch(w, r, def.RowVersion) {
		return
	}

	var req struct {
		ReasonCode string  `json:"reason_code"`
		Narrative  *string `json:"narrative,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json", "message": err.Error()})
		return
	}
	if req.ReasonCode == "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": "reason_code"})
		return
	}

	definition, err := h.store.ApproveDefinition(r.Context(), domain.ApproveDefinitionParams{
		WorkflowDefinitionID: workflowDefinitionID,
		ActorPrincipalID:     principalID,
		CorrelationID:        correlationID,
		ReasonCode:           req.ReasonCode,
		Narrative:            req.Narrative,
		Authority:            domain.ActionAuthority{},
		Meta:                 h.commandMeta(r, correlationID, "APPROVE", req.ReasonCode),
	})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "ApproveDefinition")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, definition, definition.RowVersion)
}

// RejectDefinition handles POST /v1/workflow-definitions/{workflow_definition_id}/reject.
func (h *Handler) RejectDefinition(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID := r.Header.Get("X-Correlation-ID")

	if !h.authorizeLifecycle(w, r, nil, principalID, actionWorkflowDefine, correlationID, "RejectDefinition") {
		return
	}

	workflowDefinitionID := chi.URLParam(r, "workflow_definition_id")
	if !isValidUUID(workflowDefinitionID) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_uuid", "field": "workflow_definition_id"})
		return
	}

	def, err := h.store.GetWorkflowDefinition(r.Context(), domain.GetWorkflowDefinitionParams{
		TenantID:             tenantScope,
		WorkflowDefinitionID: &workflowDefinitionID,
	})
	if err != nil {
		if errors.Is(err, domain.ErrWorkflowNotFound) {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "workflow_definition_not_found"})
		} else {
			writeStoreErr(w, r, h.log, err, correlationID, "RejectDefinition")
		}
		return
	}

	// API-3: optimistic concurrency via If-Match header
	if !requireIfMatch(w, r, def.RowVersion) {
		return
	}

	var req struct {
		ReasonCode string  `json:"reason_code"`
		Narrative  *string `json:"narrative,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json", "message": err.Error()})
		return
	}
	if req.ReasonCode == "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": "reason_code"})
		return
	}

	definition, err := h.store.RejectDefinition(r.Context(), domain.RejectDefinitionParams{
		WorkflowDefinitionID: workflowDefinitionID,
		ActorPrincipalID:     principalID,
		CorrelationID:        correlationID,
		ReasonCode:           req.ReasonCode,
		Narrative:            req.Narrative,
		Authority:            domain.ActionAuthority{},
		Meta:                 h.commandMeta(r, correlationID, "REJECT", req.ReasonCode),
	})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "RejectDefinition")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, definition, definition.RowVersion)
}

// PublishDefinition handles POST /v1/workflow-definitions/{workflow_definition_id}/publish.
func (h *Handler) PublishDefinition(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID := r.Header.Get("X-Correlation-ID")

	if !h.authorizeLifecycle(w, r, nil, principalID, actionWorkflowDefine, correlationID, "PublishDefinition") {
		return
	}

	workflowDefinitionID := chi.URLParam(r, "workflow_definition_id")
	if !isValidUUID(workflowDefinitionID) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_uuid", "field": "workflow_definition_id"})
		return
	}

	def, err := h.store.GetWorkflowDefinition(r.Context(), domain.GetWorkflowDefinitionParams{
		TenantID:             tenantScope,
		WorkflowDefinitionID: &workflowDefinitionID,
	})
	if err != nil {
		if errors.Is(err, domain.ErrWorkflowNotFound) {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "workflow_definition_not_found"})
		} else {
			writeStoreErr(w, r, h.log, err, correlationID, "PublishDefinition")
		}
		return
	}

	// API-3: optimistic concurrency via If-Match header
	if !requireIfMatch(w, r, def.RowVersion) {
		return
	}

	var req struct {
		EffectiveFrom *string `json:"effective_from,omitempty"`
		EffectiveTo   *string `json:"effective_to,omitempty"`
	}
	// The body is optional (an effective window only): an empty one is not
	// malformed JSON (it answered 400 EOF before 28 Dec 2026).
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json", "message": err.Error()})
		return
	}

	var effectiveFrom, effectiveTo *time.Time
	if req.EffectiveFrom != nil {
		if t, err := time.Parse(time.RFC3339, *req.EffectiveFrom); err == nil {
			effectiveFrom = &t
		}
	}
	if req.EffectiveTo != nil {
		if t, err := time.Parse(time.RFC3339, *req.EffectiveTo); err == nil {
			effectiveTo = &t
		}
	}

	definition, err := h.store.PublishDefinition(r.Context(), domain.PublishDefinitionParams{
		WorkflowDefinitionID: workflowDefinitionID,
		ActorPrincipalID:     principalID,
		CorrelationID:        correlationID,
		EffectiveFrom:        effectiveFrom,
		EffectiveTo:          effectiveTo,
		Meta:                 h.commandMeta(r, correlationID, "PUBLISH"),
	})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "PublishDefinition")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, definition, definition.RowVersion)
}

// EscalateToWorkflow handles POST /v1/workflows/{workflow_instance_id}/escalate-to.
func (h *Handler) EscalateToWorkflow(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	correlationID := r.Header.Get("X-Correlation-ID")

	workflowInstanceID := chi.URLParam(r, "workflow_instance_id")
	if !isValidUUID(workflowInstanceID) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_uuid", "field": "workflow_instance_id"})
		return
	}

	instanceForAuthzCheck, err := h.store.FindWorkflowByID(r.Context(), workflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "EscalateToWorkflow")
		return
	}

	// API-3: optimistic concurrency via If-Match header
	if !requireIfMatch(w, r, instanceForAuthzCheck.RowVersion) {
		return
	}

	if instanceForAuthzCheck.TenantID != tenantScope {
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "workflow_not_found"})
		return
	}

	var req struct {
		EscalationTarget string  `json:"escalation_target"`
		ReasonCode       string  `json:"reason_code"`
		Narrative        *string `json:"narrative,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json", "message": err.Error()})
		return
	}
	if req.EscalationTarget == "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": "escalation_target"})
		return
	}
	if req.ReasonCode == "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": "reason_code"})
		return
	}

	action := actionWorkflowEscalateTo
	authority, ok := h.authorizeLifecycleCommand(w, r, instanceForAuthzCheck, principalID, action, correlationID, "EscalateToWorkflow")
	if !ok {
		return
	}
	// The new owner must be able to decide it (ZS-STATE-001 §4.2): not the
	// initiator, and holding WORKFLOW_APPROVE on the workflow's entity.
	if !h.checkEscalationTarget(w, r, req.EscalationTarget, instanceForAuthzCheck.InitiatedBy, instanceForAuthzCheck.LegalEntityID, instanceForAuthzCheck.WorkflowType, correlationID, "EscalateToWorkflow") {
		return
	}

	instance, _, err := h.store.EscalateToWorkflow(r.Context(), domain.EscalateToWorkflowParams{
		WorkflowInstanceID: workflowInstanceID,
		ActorPrincipalID:   principalID,
		EscalationTarget:   req.EscalationTarget,
		ReasonCode:         req.ReasonCode,
		Narrative:          req.Narrative,
		CorrelationID:      correlationID,
		Authority:          authority,
		Meta: h.commandMeta(r, correlationID, req.EscalationTarget, req.ReasonCode,
			derefString(req.Narrative), workflowInstanceID),
	})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "EscalateToWorkflow")
		return
	}

	h.log.Info("workflow escalated to target",
		zap.String("workflow_instance_id", workflowInstanceID),
		zap.String("escalation_target", req.EscalationTarget),
		zap.String("actor_id", principalID),
		zap.String("correlation_id", correlationID),
	)
	writeJSONWithETag(w, r, http.StatusOK, instance, instance.RowVersion)
}

// ListPendingApprovals handles GET /v1/workflows/pending.
func (h *Handler) ListPendingApprovals(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	correlationID := r.Header.Get("X-Correlation-ID")
	if !h.authorizeRead(w, r, nil, principalID, correlationID, "ListPendingApprovals") {
		return
	}

	limit := getIntQuery(r, "limit", 50)
	if limit > 200 {
		limit = 200
	}

	var cursor *domain.PaginationCursor
	if cursorStr := r.URL.Query().Get("cursor"); cursorStr != "" {
		c, err := domain.DecodePaginationCursor(cursorStr)
		if err != nil {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{
				"error":   "invalid_cursor",
				"message": "cursor is not valid",
			})
			return
		}
		cursor = c
	}

	instances, nextCursor, err := h.store.ListPendingApprovals(r.Context(), tenantScope, domain.ListPendingApprovalsParams{
		TenantID: tenantScope,
		Limit:    limit,
		Cursor:   cursor,
	})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "ListPendingApprovals")
		return
	}
	if instances == nil {
		instances = []*domain.WorkflowInstance{}
	}

	type listResponse struct {
		Records    []*domain.WorkflowInstance `json:"records"`
		NextCursor string                     `json:"next_cursor,omitempty"`
		Watermark  string                     `json:"watermark,omitempty"`
	}

	resp := listResponse{
		Records: instances,
	}
	if nextCursor != nil {
		if encoded, err := domain.EncodePaginationCursor(nextCursor); err == nil {
			resp.NextCursor = encoded
		}
	}

	writeJSON(w, r, http.StatusOK, resp)
}

// ListWorkflows handles GET /v1/workflows.
func (h *Handler) ListWorkflows(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	correlationID := r.Header.Get("X-Correlation-ID")
	if !h.authorizeRead(w, r, nil, principalID, correlationID, "ListWorkflows") {
		return
	}

	limit := getIntQuery(r, "limit", 50)
	if limit > 200 {
		limit = 200
	}

	var cursor *domain.PaginationCursor
	if cursorStr := r.URL.Query().Get("cursor"); cursorStr != "" {
		c, err := domain.DecodePaginationCursor(cursorStr)
		if err != nil {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{
				"error":   "invalid_cursor",
				"message": "cursor is not valid",
			})
			return
		}
		cursor = c
	}

	params := domain.ListWorkflowsParams{
		TenantID:             tenantScope,
		LegalEntityID:        r.URL.Query().Get("legal_entity_id"),
		WorkflowType:         r.URL.Query().Get("workflow_type"),
		WorkflowStatus:       r.URL.Query().Get("workflow_status"),
		SubjectType:          r.URL.Query().Get("subject_type"),
		SubjectID:            r.URL.Query().Get("subject_id"),
		WorkflowDefinitionID: r.URL.Query().Get("workflow_definition_id"),
		Limit:                limit,
		Cursor:               cursor,
	}

	instances, nextCursor, err := h.store.ListWorkflows(r.Context(), tenantScope, params)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "ListWorkflows")
		return
	}
	if instances == nil {
		instances = []*domain.WorkflowInstance{}
	}

	type listResponse struct {
		Records    []*domain.WorkflowInstance `json:"records"`
		NextCursor string                     `json:"next_cursor,omitempty"`
		Watermark  string                     `json:"watermark,omitempty"`
	}

	resp := listResponse{
		Records: instances,
	}
	if nextCursor != nil {
		if encoded, err := domain.EncodePaginationCursor(nextCursor); err == nil {
			resp.NextCursor = encoded
		}
	}

	writeJSON(w, r, http.StatusOK, resp)
}

// GetInstanceSummary handles GET /v1/workflows/{workflow_instance_id}/summary.
func (h *Handler) GetInstanceSummary(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	_, ok = h.requireTenant(w, r)
	if !ok {
		return
	}
	workflowInstanceID := chi.URLParam(r, "workflow_instance_id")

	correlationID := r.Header.Get("X-Correlation-ID")
	if !h.authorizeRead(w, r, nil, principalID, correlationID, "GetInstanceSummary") {
		return
	}

	summary, err := h.store.GetInstanceSummary(r.Context(), workflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "GetInstanceSummary")
		return
	}

	writeJSON(w, r, http.StatusOK, summary)
}

// GetApprovalEvidence handles GET /v1/workflows/{workflow_instance_id}/evidence.
func (h *Handler) GetApprovalEvidence(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	correlationID := r.Header.Get("X-Correlation-ID")

	workflowInstanceID := chi.URLParam(r, "workflow_instance_id")
	if !isValidUUID(workflowInstanceID) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_uuid", "field": "workflow_instance_id"})
		return
	}

	instance, err := h.store.FindWorkflowByID(r.Context(), workflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "GetApprovalEvidence")
		return
	}
	if instance.TenantID != tenantScope {
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "workflow_not_found"})
		return
	}
	if !h.authorizeRead(w, r, instance, principalID, correlationID, "GetApprovalEvidence") {
		return
	}

	transitions, err := h.store.GetApprovalEvidence(r.Context(), workflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "GetApprovalEvidence")
		return
	}
	if transitions == nil {
		transitions = []*domain.WorkflowTransition{}
	}
	writeJSON(w, r, http.StatusOK, transitions)
}

// authorizeRequestChanges lets the decider the current stage waits on send it
// back for changes: the escalation owner, the stage's named approver or a
// quorum member, or anyone authorization-svc admits to a role-routed stage.
// They pass the same approval check SubmitAction asks (WORKFLOW_APPROVE with
// the stage's attributes). Anyone else — or a decider whose approval check is
// denied — needs WORKFLOW_ADMINISTER, as before. Fails closed: an unreachable
// authorization-svc is 503, never a pass.
func (h *Handler) authorizeRequestChanges(w http.ResponseWriter, r *http.Request, instance *domain.WorkflowInstance, principalID, correlationID string) (domain.ActionAuthority, bool) {
	open := instance.WorkflowStatus == domain.WorkflowStatusPending || instance.WorkflowStatus == domain.WorkflowStatusEscalated
	if open && !isNonHumanPrincipal(r, principalID) {
		stage, err := h.store.FindCurrentStage(r.Context(), instance.WorkflowInstanceID)
		if err == nil && stage != nil {
			decider := instance.EscalationTarget != nil && *instance.EscalationTarget != "" && *instance.EscalationTarget == principalID
			if !decider && stage.StageType == domain.StageTypeRole {
				decider = true
			}
			if !decider {
				onStage, err := h.store.IsCurrentStageApprover(r.Context(), instance.WorkflowInstanceID, principalID)
				decider = err == nil && onStage
			}
			if decider {
				attrs := map[string]string{
					authz.AttrWorkflowType: instance.WorkflowType,
					authz.AttrStageOrder:   strconv.Itoa(stage.StageOrder),
				}
				if stage.ApproverRole != nil && *stage.ApproverRole != "" {
					attrs[authz.AttrApproverRole] = *stage.ApproverRole
				}
				authority, err := h.authz.CheckApprovalAllowed(r.Context(), principalID, instance.LegalEntityID, instance.InitiatedBy, attrs)
				if err == nil {
					return authority, true
				}
				if !errors.Is(err, domain.ErrAuthorizationDenied) {
					h.log.Error("RequestChanges: authorization-svc unavailable — failing closed",
						zap.String("correlation_id", correlationID), zap.Error(err))
					writeError(w, r, http.StatusServiceUnavailable, "authorization_service_unavailable", "authorization service unavailable", correlationID,
						map[string]any{"retryable": true})
					return domain.ActionAuthority{}, false
				}
			}
		}
	}
	return h.authorizeLifecycleCommand(w, r, instance, principalID, actionWorkflowAdminister, correlationID, "RequestChanges")
}

// RequestChanges handles POST /v1/workflows/{workflow_instance_id}/request-changes.
func (h *Handler) RequestChanges(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	correlationID := r.Header.Get("X-Correlation-ID")

	workflowInstanceID := chi.URLParam(r, "workflow_instance_id")
	if !isValidUUID(workflowInstanceID) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_uuid", "field": "workflow_instance_id"})
		return
	}

	instance, err := h.store.FindWorkflowByID(r.Context(), workflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "RequestChanges")
		return
	}
	// Optional If-Match (API-3): when the caller names the version it read,
	// a stale one is 412 (the console sends it; until 28 Dec 2026 it was
	// ignored, so a send-back could land on a workflow that had moved on).
	if r.Header.Get("If-Match") != "" && !requireIfMatch(w, r, instance.RowVersion) {
		return
	}
	if instance.TenantID != tenantScope {
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "workflow_not_found"})
		return
	}

	var req struct {
		Rationale   *string `json:"rationale,omitempty"`
		CausationID *string `json:"causation_id,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json", "message": err.Error()})
		return
	}
	// The initiator is told what to change; they never send their own open
	// request back (the same separation SubmitAction holds). Reopening a
	// REJECTED one keeps its WORKFLOW_ADMINISTER rule below.
	open := instance.WorkflowStatus == domain.WorkflowStatusPending || instance.WorkflowStatus == domain.WorkflowStatusEscalated
	if open && principalID == instance.InitiatedBy {
		writeJSON(w, r, http.StatusForbidden, map[string]string{"error": "self_approval_not_allowed", "message": domain.ErrSelfApprovalNotAllowed.Error()})
		return
	}
	// ZS-MW-TA-001 §4.3 / AC-17: a request for changes says what must change.
	rationale := strings.TrimSpace(derefString(req.Rationale))
	if rationale == "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error":   "rationale_required",
			"field":   "rationale",
			"message": "a request for changes needs a rationale saying what must change",
		})
		return
	}

	authority, ok := h.authorizeRequestChanges(w, r, instance, principalID, correlationID)
	if !ok {
		return
	}

	if err := h.store.RequestChanges(r.Context(), workflowInstanceID, principalID, rationale, req.CausationID,
		domain.LifecycleCommand{Authority: authority, Meta: h.commandMeta(r, correlationID, "REQUEST_CHANGES", rationale, workflowInstanceID)}); err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "RequestChanges")
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]string{"status": "changes_requested"})
}

// ── helpers for query params ───────────────────────────────────────────────────

func getOptionalQuery(r *http.Request, key string) *string {
	val := strings.TrimSpace(r.URL.Query().Get(key))
	if val == "" {
		return nil
	}
	return &val
}

func getOptionalBoolQuery(r *http.Request, key string) *bool {
	val := strings.TrimSpace(r.URL.Query().Get(key))
	if val == "" {
		return nil
	}
	parsed, err := strconv.ParseBool(val)
	if err != nil {
		return nil
	}
	return &parsed
}

func getIntQuery(r *http.Request, key string, def int) int {
	val := strings.TrimSpace(r.URL.Query().Get(key))
	if val == "" {
		return def
	}
	parsed, err := strconv.Atoi(val)
	if err != nil {
		return def
	}
	return parsed
}

// ── helpers ──────────────────────────────────────────────────────────────────

var uuidRegex = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// isValidUUID validates that a string is a valid UUID v4 format.
func isValidUUID(s string) bool {
	return uuidRegex.MatchString(s)
}

// writeError writes a RFC 9457 problem details response using the shared apicontract package.
func writeError(w http.ResponseWriter, r *http.Request, status int, errorCode, message, correlationID string, details map[string]any) {
	extra := map[string]any{}
	for k, v := range details {
		extra[k] = v
	}
	apicontract.WriteProblem(w, r, apicontract.Problem{
		Status:    status,
		Code:      errorCode,
		Detail:    message,
		Retryable: status >= 500,
		Extra:     extra,
	})
}

// writeStoreErr converts store-layer errors to standardized HTTP responses.
func writeStoreErr(w http.ResponseWriter, r *http.Request, log *zap.Logger, err error, correlationID, op string) {
	switch {
	case errors.Is(err, domain.ErrWorkflowNotFound):
		writeError(w, r, http.StatusNotFound, "workflow_not_found", "workflow instance not found", correlationID, nil)
	case errors.Is(err, domain.ErrInvalidTransition):
		writeError(w, r, http.StatusConflict, "invalid_transition", "invalid workflow status transition", correlationID, map[string]any{
			"reason_family":   string(svcenvelope.ReasonFamilyReject),
			"reason_code":     string(svcenvelope.ReasonRejectPolicyNotMet),
			"exception_class": string(svcenvelope.ExceptionClassBusinessRule),
		})
	case errors.Is(err, domain.ErrConcurrencyConflict):
		writeError(w, r, http.StatusConflict, "concurrency_conflict", "workflow was modified by another request", correlationID, nil)
	case errors.Is(err, domain.ErrIdempotencyMismatch):
		writeError(w, r, http.StatusConflict, "idempotency_mismatch", "same idempotency key used with different request body", correlationID, nil)
	case errors.Is(err, domain.ErrWrongApprover):
		writeError(w, r, http.StatusForbidden, "wrong_approver", "actor is not the approver for the current stage", correlationID, nil)
	case errors.Is(err, domain.ErrNoCurrentStage):
		writeError(w, r, http.StatusNotFound, "no_current_stage", "workflow has no stage awaiting a decision", correlationID, nil)
	case errors.Is(err, domain.ErrNotEscalationOwner):
		writeError(w, r, http.StatusForbidden, "not_escalation_owner", "only the escalation target may decide this stage", correlationID, nil)
	case errors.Is(err, domain.ErrAlreadyDecided):
		writeError(w, r, http.StatusConflict, "already_decided", "principal already decided another stage of this workflow", correlationID, nil)
	case errors.Is(err, domain.ErrSelfApprovalNotAllowed):
		writeError(w, r, http.StatusForbidden, "self_approval_not_allowed", "principal may not decide their own submission", correlationID, nil)
	case errors.Is(err, domain.ErrNotQuorumStage):
		writeError(w, r, http.StatusConflict, "not_quorum_stage", "the current stage is not a QUORUM stage", correlationID, nil)
	case errors.Is(err, domain.ErrNotEligibleQuorumApprover):
		writeError(w, r, http.StatusForbidden, "not_eligible_quorum_approver", "actor is not eligible to vote on this stage", correlationID, nil)
	case errors.Is(err, domain.ErrLegalEntityNotFound):
		writeError(w, r, http.StatusNotFound, "legal_entity_not_found", "legal entity not found in the caller's tenant", correlationID, nil)
	case errors.Is(err, domain.ErrRegistryUnavailable):
		writeError(w, r, http.StatusServiceUnavailable, "registry_unavailable", "tenant-entity-registry-svc unavailable", correlationID, map[string]any{"retryable": true})
	case errors.Is(err, domain.ErrDefinitionInvalid):
		writeError(w, r, http.StatusUnprocessableEntity, "definition_invalid", err.Error(), correlationID, nil)
	// Until 26 Nov 2026 these fell through to 503 store_unavailable (with
	// retryable=true), so a client retried a mistake that can never succeed.
	case errors.Is(err, domain.ErrCaseNotFound):
		writeError(w, r, http.StatusNotFound, "case_not_found", "case not found", correlationID, nil)
	case errors.Is(err, domain.ErrWorkItemNotFound):
		writeError(w, r, http.StatusNotFound, "work_item_not_found", "work item not found", correlationID, nil)
	case errors.Is(err, domain.ErrInvalidCaseTransition), errors.Is(err, domain.ErrInvalidWorkItemTransition):
		writeError(w, r, http.StatusConflict, "invalid_transition", err.Error(), correlationID, nil)
	case errors.Is(err, domain.ErrInvalidIdentifier):
		writeError(w, r, http.StatusBadRequest, "invalid_identifier", "an identifier in the request is not a valid UUID", correlationID, nil)
	case errors.Is(err, domain.ErrTenantMissing):
		writeError(w, r, http.StatusForbidden, "tenant_scope_mismatch", "the request names another tenant than the caller's", correlationID, nil)
	case errors.Is(err, domain.ErrOperatorActionNotFound):
		writeError(w, r, http.StatusNotFound, "operator_action_not_found", "operator action not found", correlationID, nil)
	case errors.Is(err, domain.ErrOperatorActionRequesterCannotApprove):
		writeError(w, r, http.StatusForbidden, "requester_cannot_approve", "the person who asked for an operator action cannot approve it", correlationID, nil)
	case errors.Is(err, domain.ErrOperatorActionNotPending):
		writeError(w, r, http.StatusConflict, "operator_action_not_pending", "the operator action is not waiting for a decision", correlationID, nil)
	case errors.Is(err, domain.ErrOutboxEventNotParked):
		writeError(w, r, http.StatusConflict, "outbox_event_not_parked", "the outbox event does not exist in this tenant or is not parked", correlationID, nil)
	case errors.Is(err, domain.ErrEmergencyApprovalNotFound):
		writeError(w, r, http.StatusNotFound, "emergency_approval_not_found", "emergency approval not found", correlationID, nil)
	case errors.Is(err, domain.ErrEmergencyNotAllowed):
		writeError(w, r, http.StatusConflict, "emergency_not_allowed", err.Error(), correlationID, nil)
	case errors.Is(err, domain.ErrActorCannotCompleteReview):
		writeError(w, r, http.StatusForbidden, "actor_cannot_complete_review", err.Error(), correlationID, nil)
	case errors.Is(err, domain.ErrInvalidField):
		writeError(w, r, http.StatusBadRequest, "invalid_field", "a field in the request is missing or invalid", correlationID, nil)
	default:
		log.Error(op+": store unavailable", zap.String("correlation_id", correlationID), zap.Error(err))
		writeError(w, r, http.StatusServiceUnavailable, "store_unavailable", "workflow store temporarily unavailable", correlationID, map[string]any{
			"retryable": true,
		})
	}
}

// writeJSON serialises v. An error body ({"error": code, ...}) is rendered as
// RFC 9457 application/problem+json with the §16 error_class via apicontract.
func writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	// Most refusals are map[string]string literals; both map shapes are
	// error bodies. A 2xx (or a 409 decision result) has no "error" member.
	var errResp map[string]any
	switch t := v.(type) {
	case map[string]any:
		errResp = t
	case map[string]string:
		errResp = make(map[string]any, len(t))
		for k, s := range t {
			errResp[k] = s
		}
	}
	if errCode, ok := errResp["error"].(string); ok && status >= 400 {
		message := ""
		if msg, ok := errResp["message"].(string); ok {
			message = msg
		}
		correlationID, _ := errResp["correlation_id"].(string)
		extra := map[string]any{}
		for k, v := range errResp {
			if k != "error" && k != "message" && k != "correlation_id" {
				extra[k] = v
			}
		}
		apicontract.WriteProblem(w, r, apicontract.Problem{
			Status:        status,
			Code:          errCode,
			Detail:        message,
			CorrelationID: correlationID,
			Retryable:     status >= 500,
			Extra:         extra,
		})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		_ = err
	}
}

// writeJSONWithETag writes a JSON response with an ETag header based on the
// provided record version. Per API-3 (ZS-API-001 §9), every GET on a mutable
// aggregate returns ETag, and every mutation requires If-Match.
func writeJSONWithETag(w http.ResponseWriter, r *http.Request, status int, v any, version int) {
	apicontract.WriteETag(w, int64(version))
	writeJSON(w, r, status, v)
}

// requireIfMatch checks the If-Match header against the current version.
// Returns true if the request should proceed, false if it was rejected
// (428 Precondition Required or 412 Precondition Failed already written).
func requireIfMatch(w http.ResponseWriter, r *http.Request, currentVersion int) bool {
	return apicontract.CheckIfMatch(w, r, int64(currentVersion))
}

// checkEscalationTarget refuses an escalation owner who could not decide the
// stage: the initiator (400 initiator_cannot_be_approver) or a principal
// without WORKFLOW_APPROVE on the entity (403 approver_not_authorized).
// authorization-svc unreachable fails closed (503).
func (h *Handler) checkEscalationTarget(w http.ResponseWriter, r *http.Request, target, initiatedBy, legalEntityID, workflowType, correlationID, op string) bool {
	if target == initiatedBy {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error": "initiator_cannot_be_approver", "field": "escalation_target",
			"message": "the initiator cannot be the escalation owner of their own workflow",
		})
		return false
	}
	attrs := map[string]string{authz.AttrWorkflowType: workflowType}
	if _, err := h.authz.CheckApprovalAllowed(r.Context(), target, legalEntityID, initiatedBy, attrs); err != nil {
		if errors.Is(err, domain.ErrAuthorizationDenied) {
			writeJSON(w, r, http.StatusForbidden, map[string]string{
				"error": "approver_not_authorized", "field": "escalation_target", "approver_principal_id": target,
				"message": "the escalation target is not authorized to approve for this legal entity",
			})
			return false
		}
		h.log.Error(op+": authorization-svc unavailable for escalation target check — failing closed",
			zap.String("correlation_id", correlationID), zap.Error(err))
		writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "authorization_service_unavailable"})
		return false
	}
	return true
}

// stageApprovers lists every principal a stage names as an approver: the one
// approver of a SINGLE stage, or the eligible pool of a QUORUM stage.
func stageApprovers(st domain.CreateWorkflowStageInput) []string {
	if st.StageType == domain.StageTypeQuorum {
		return st.QuorumApprovers
	}
	if st.ApproverPrincipalID == "" {
		return nil
	}
	return []string{st.ApproverPrincipalID}
}
