package handler

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/clients"
	"zoiko.io/financial-close-svc/internal/domain"
	"zoiko.io/financial-close-svc/internal/evidencereq"
	svcmiddleware "zoiko.io/financial-close-svc/internal/middleware"
)

type Store interface {
	CreateCloseRequirement(ctx context.Context, cr *domain.CloseRequirement) (created bool, err error)
	GetCloseRequirement(ctx context.Context, requirementID string) (*domain.CloseRequirement, error)
	ListCloseRequirements(ctx context.Context, legalEntityID string) ([]domain.CloseRequirement, error)
	// ListRemovedSubledgerControls returns the entity's removed SUBLEDGER_CONTROL requirements, latest removal first.
	ListRemovedSubledgerControls(ctx context.Context, legalEntityID string) ([]domain.CloseRequirement, error)
	RemoveCloseRequirement(ctx context.Context, requirementID, principalID, reason string, at time.Time) (*domain.CloseRequirement, error)
	CreateFiscalPeriod(ctx context.Context, fp *domain.FiscalPeriod) (created bool, err error)
	GetFiscalPeriod(ctx context.Context, id string) (*domain.FiscalPeriod, error)
	GetFiscalPeriodByName(ctx context.Context, legalEntityID, name string) (*domain.FiscalPeriod, error)
	ListFiscalPeriods(ctx context.Context, legalEntityID string) ([]domain.FiscalPeriod, error)
	// ApplyPeriodTransition moves a period to u.To from one of allowedFrom,
	// recording the transition atomically; ErrInvalidPeriodTransition (with
	// the current period) when its state no longer allows it.
	// If fact is non-empty, a period lifecycle event is enqueued to the
	// transactional outbox in the same transaction (e.g. "soft_closed",
	// "close_review_started", "reopened", "reclosed").
	ApplyPeriodTransition(ctx context.Context, id string, allowedFrom []string, u domain.PeriodUpdate, fact, legacyType, correlationID, actorID string) (*domain.FiscalPeriod, error)
	// StartSoftCloseTransition/EnterCloseReviewTransition claim the caller's
	// Idempotency-Key (SPEC_DEVIATIONS A11); HardClose/Reclose/Reopen above
	// keep using the unclaimed ApplyPeriodTransition.
	StartSoftCloseTransition(ctx context.Context, id string, u domain.PeriodUpdate, fact, legacyType, correlationID, actorID, idempotencyKey, requestHash string) (*domain.FiscalPeriod, bool, error)
	EnterCloseReviewTransition(ctx context.Context, id string, u domain.PeriodUpdate, fact, legacyType, correlationID, actorID, idempotencyKey, requestHash string) (*domain.FiscalPeriod, bool, error)
	CreateReopenRequest(ctx context.Context, req *domain.ReopenRequest, correlationID, actorID string) error
	// Tracker ID-01: the claimed reopen request and its pre-validation replay lookup.
	CreateReopenRequestClaimed(ctx context.Context, req *domain.ReopenRequest, correlationID, actorID, idempotencyKey, requestHash string) (bool, error)
	ReplayReopenRequest(ctx context.Context, idempotencyKey, requestHash string) (*domain.ReopenRequest, error)
	GetReopenRequest(ctx context.Context, requestID string) (*domain.ReopenRequest, error)
	ApproveReopenRequest(ctx context.Context, requestID, approverID, reason string, at time.Time, correlationID, actorID string) (*domain.ReopenRequest, *domain.FiscalPeriod, error)
	RejectReopenRequest(ctx context.Context, requestID, deciderID, reason string, at time.Time, correlationID, actorID string) (*domain.ReopenRequest, error)
	GetCloseHistory(ctx context.Context, fiscalPeriodID string) (*domain.CloseHistory, error)
	// GetLatestTransitionPrincipal answers who most recently moved a period
	// into toState (SPEC_DEVIATIONS A6: the close certifier must differ from
	// this preparer).
	GetLatestTransitionPrincipal(ctx context.Context, fiscalPeriodID, toState string) (string, error)
	// GetCurrentReopenRequester answers who requested the reopen behind the
	// period's latest move into AUTHORIZED_REOPEN (tracker PC-02), or "" when
	// that transition or its request is not on record.
	GetCurrentReopenRequester(ctx context.Context, fiscalPeriodID string) (string, error)
	CreateCloseEvidence(ctx context.Context, evidence *domain.CloseEvidence, correlationID, actorID string, periodName, legalEntityID string) error
	ListCloseEvidence(ctx context.Context, fiscalPeriodID string) ([]domain.CloseEvidence, error)
	// CreateControlRun persists one ACC-06 subledger-to-GL reconciliation
	// result — append-only, see migration 000004's doc comment.
	// If the run's status is EXCEPTION, enqueues a period.subledger_control_exception event.
	CreateControlRun(ctx context.Context, run *domain.SubledgerControlRun, correlationID, actorID string) error
	// Tracker ID-01: the claimed variant RunSubledgerControl uses, and the pre-computation replay lookup.
	CreateControlRunClaimed(ctx context.Context, run *domain.SubledgerControlRun, correlationID, actorID, idempotencyKey, requestHash string) (bool, error)
	ReplayControlRun(ctx context.Context, idempotencyKey, requestHash string) (*domain.SubledgerControlRun, error)
	// Tracker PC-04: the ACC-06 lifecycle after a break. ControlStartBlocker / ControlReperformBlocker answer, before anything is
	// measured, whether a start / a reperformance of controlRunID would be refused; ReperformControlRunClaimed records run as the
	// claimed reperformance of priorID and ReplayControlReperformance is its pre-computation replay lookup.
	ControlStartBlocker(ctx context.Context, legalEntityID, fiscalPeriod, subledger, bookID string) error
	ControlReperformBlocker(ctx context.Context, controlRunID string) error
	ReperformControlRunClaimed(ctx context.Context, priorID string, run *domain.SubledgerControlRun, correlationID, actorID, idempotencyKey, requestHash string) (bool, error)
	ReplayControlReperformance(ctx context.Context, idempotencyKey, requestHash string) (*domain.SubledgerControlRun, error)
	ListControlRuns(ctx context.Context, legalEntityID, fiscalPeriod string) ([]domain.SubledgerControlRun, error)

	// ACC-06 governance (migration 000025, SPEC_DEVIATIONS A1): the
	// resolution workflow for a run that lands EXCEPTION, and
	// certification of a control's latest run.
	GetControlRun(ctx context.Context, controlRunID string) (*domain.SubledgerControlRun, error)
	GetLatestControlRun(ctx context.Context, legalEntityID, fiscalPeriod, subledger, bookID string) (*domain.SubledgerControlRun, error)
	GetControlException(ctx context.Context, controlExceptionID string) (*domain.ControlException, error)
	GetControlExceptionByRun(ctx context.Context, controlRunID string) (*domain.ControlException, error)
	AssignException(ctx context.Context, controlExceptionID, assignedToPrincipalID, actorID, correlationID string) (*domain.ControlException, error)
	RecordResolution(ctx context.Context, controlExceptionID, resolutionNote, actorID, correlationID string) (*domain.ControlException, error)
	ListOpenExceptions(ctx context.Context, legalEntityID string) ([]domain.ControlException, error)
	// HasUnresolvedException answers whether the given control (by its
	// latest run) carries an OPEN or ASSIGNED exception right now.
	HasUnresolvedException(ctx context.Context, legalEntityID, subledger, bookID string) (bool, error)
	CertifyControlRun(ctx context.Context, controlRunID, certificationStatus, note, principalID, actorID, correlationID string) (*domain.SubledgerControlRun, error)

	// ACC-07 (Accruals) — see internal/domain's AccrualSchedule doc comment
	// for the authority boundary these methods implement.
	//
	// The four creates that mint a new aggregate with no natural key
	// (accrual, prepayment, allocation rule, revaluation run) claim the
	// caller's Idempotency-Key in command_idempotency in the same
	// transaction; replay=true means *arg now holds what the key created.
	CreateAccrualSchedule(ctx context.Context, sch *domain.AccrualSchedule, idempotencyKey, requestHash string) (replay bool, err error)
	GetAccrualSchedule(ctx context.Context, scheduleID string) (*domain.AccrualSchedule, error)
	ListAccrualSchedules(ctx context.Context, legalEntityID string) ([]domain.AccrualSchedule, error)
	// Submit/Approve/Cancel/Amend claim the caller's Idempotency-Key the same
	// way the four creates do (SPEC_DEVIATIONS A11): replay=true means *sch
	// now holds the schedule as it stands, not necessarily the state this
	// call itself would have produced.
	SubmitAccrualSchedule(ctx context.Context, sch *domain.AccrualSchedule, principalID, idempotencyKey, requestHash string, at time.Time) (replay bool, err error)
	ApproveAccrualSchedule(ctx context.Context, sch *domain.AccrualSchedule, principalID, idempotencyKey, requestHash string, at time.Time) (replay bool, err error)
	ActivateAccrualSchedule(ctx context.Context, scheduleID string) error
	CompleteAccrualSchedule(ctx context.Context, scheduleID string) error
	CancelAccrualSchedule(ctx context.Context, sch *domain.AccrualSchedule, principalID, idempotencyKey, requestHash string, at time.Time) (replay bool, err error)
	CreateRecognitionInstance(ctx context.Context, inst *domain.RecognitionInstance) (created bool, err error)
	ListRecognitionInstances(ctx context.Context, scheduleID string) ([]domain.RecognitionInstance, error)
	GetRecognitionInstanceByPeriod(ctx context.Context, scheduleID, fiscalPeriod string) (*domain.RecognitionInstance, error)
	GetRecognitionReversalByInstance(ctx context.Context, recognitionInstanceID string) (*domain.RecognitionReversal, error)
	CreateRecognitionReversal(ctx context.Context, rev *domain.RecognitionReversal) (created bool, err error)

	// ACC-08 (Prepayments & Deferrals) — economically the mirror of ACC-07,
	// see domain.PrepaymentSchedule's doc comment.
	CreatePrepaymentSchedule(ctx context.Context, sch *domain.PrepaymentSchedule, idempotencyKey, requestHash string) (replay bool, err error)
	GetPrepaymentSchedule(ctx context.Context, scheduleID string) (*domain.PrepaymentSchedule, error)
	ListPrepaymentSchedules(ctx context.Context, legalEntityID string) ([]domain.PrepaymentSchedule, error)
	// Approve/Modify/Terminate claim the caller's Idempotency-Key the same
	// way the ACC-07 accrual lifecycle does (SPEC_DEVIATIONS A11).
	ApprovePrepaymentSchedule(ctx context.Context, sch *domain.PrepaymentSchedule, principalID, idempotencyKey, requestHash string, at time.Time) (replay bool, err error)
	ActivatePrepaymentSchedule(ctx context.Context, scheduleID string) error
	CompletePrepaymentSchedule(ctx context.Context, scheduleID, principalID string) error
	TerminatePrepaymentSchedule(ctx context.Context, sch *domain.PrepaymentSchedule, principalID, reason, treatment, idempotencyKey, requestHash string, at time.Time) (replay bool, err error)
	CreatePrepaymentRecognition(ctx context.Context, inst *domain.PrepaymentRecognitionInstance) (created bool, err error)
	ListPrepaymentRecognitions(ctx context.Context, scheduleID string) ([]domain.PrepaymentRecognitionInstance, error)

	// ACC-07 AmendFutureSchedule / ACC-08 ModifyFutureSchedule (tracker PC-06): a requested change of a schedule's terms waits
	// for an independent approver; kind is domain.ScheduleKindAccrual or domain.ScheduleKindPrepayment.
	RequestScheduleAmendment(ctx context.Context, a *domain.ScheduleAmendment, idempotencyKey, requestHash string) (replay bool, err error)
	ApproveScheduleAmendment(ctx context.Context, kind, scheduleID, amendmentID, principalID, note string, now time.Time, a *domain.ScheduleAmendment, idempotencyKey, requestHash string) (replay bool, err error)
	RejectScheduleAmendment(ctx context.Context, kind, scheduleID, amendmentID, principalID, reason string, now time.Time, a *domain.ScheduleAmendment, idempotencyKey, requestHash string) (replay bool, err error)
	ListScheduleAmendments(ctx context.Context, kind, scheduleID string) ([]domain.ScheduleAmendment, error)
	ScheduleRecognitionBlocker(ctx context.Context, kind, scheduleID, fiscalPeriod string) error
	// ScheduleSpreadBasis is the approved re-spread a schedule at scheduleVersion recognizes by; nil for the even spread (PC-06a).
	ScheduleSpreadBasis(ctx context.Context, kind, scheduleID string, scheduleVersion int) (*domain.SpreadBasis, error)

	// Close gate modes by legal entity and book (tracker PC-05b, ZS-FIN-CTO-002 D4).
	RequestCloseGateMode(ctx context.Context, m *domain.GateModeSetting, idempotencyKey, requestHash string) (replay bool, err error)
	ApproveCloseGateMode(ctx context.Context, modeID, principalID, note string, now time.Time, m *domain.GateModeSetting, idempotencyKey, requestHash string) (replay bool, err error)
	RejectCloseGateMode(ctx context.Context, modeID, principalID, reason string, now time.Time, m *domain.GateModeSetting, idempotencyKey, requestHash string) (replay bool, err error)
	GetCloseGateMode(ctx context.Context, modeID string) (*domain.GateModeSetting, error)
	ListCloseGateModes(ctx context.Context, legalEntityID string) ([]domain.GateModeSetting, error)
	ApprovedCloseGateModes(ctx context.Context, legalEntityID, gate string) ([]domain.GateModeSetting, error)

	// ACC-09 (Allocation Engine) — see domain.AllocationRule/AllocationRun's
	// doc comments for the authority boundary these implement.
	CreateAllocationRule(ctx context.Context, rule *domain.AllocationRule, idempotencyKey, requestHash string) (replay bool, err error)
	GetCurrentAllocationRule(ctx context.Context, ruleID string) (*domain.AllocationRule, error)
	GetAllocationRuleVersion(ctx context.Context, ruleVersionID string) (*domain.AllocationRule, error)
	ListAllocationRules(ctx context.Context, legalEntityID string) ([]domain.AllocationRule, error)
	// Approve/Supersede claim the caller's Idempotency-Key (SPEC_DEVIATIONS
	// A11): see internal/store's doc comments on each for why Approve is a
	// transition claim but Supersede is a create claim.
	ApproveAllocationRule(ctx context.Context, rule *domain.AllocationRule, principalID, idempotencyKey, requestHash string, at time.Time) (replay bool, err error)
	// SupersedeAllocationRule is ACC-09's own SupersedeAllocationRule
	// command — see its own doc comment in internal/store.
	SupersedeAllocationRule(ctx context.Context, ruleID string, newVersion *domain.AllocationRule, supersededAt time.Time, idempotencyKey, requestHash string) (replay bool, err error)
	ActivateAllocationRule(ctx context.Context, ruleVersionID, correlationID, actorID string) error
	CreateAllocationRun(ctx context.Context, run *domain.AllocationRun) error
	GetAllocationRunByRuleAndPeriod(ctx context.Context, ruleID, fiscalPeriod string) (*domain.AllocationRun, error)
	GetAllocationRun(ctx context.Context, runID string) (*domain.AllocationRun, error)
	MarkAllocationRunCalculated(ctx context.Context, runID string, sourceAmount float64, at time.Time, correlationID, actorID string) error
	// MarkAllocationRunPosted also enqueues ACC-09's AllocationPosted event
	// (SPEC_DEVIATIONS A12) in the same transaction.
	MarkAllocationRunPosted(ctx context.Context, run *domain.AllocationRun, journalID string, at time.Time, correlationID, actorID string) error
	MarkAllocationRunFailed(ctx context.Context, runID, reason, correlationID, actorID string) error
	CreateAllocationResultLines(ctx context.Context, runID string, lines []domain.AllocationResultLine) error
	ListAllocationExceptions(ctx context.Context, legalEntityID string) ([]domain.AllocationRun, error)

	// ACC-10 (Foreign Currency Revaluation) — see domain.FXRevaluationRun's
	// doc comment for the authority boundary these implement.
	CreateFXRevaluationRun(ctx context.Context, run *domain.FXRevaluationRun, idempotencyKey, requestHash string) (replay bool, err error)
	// CreateFXReversalRun creates the one reversal a posted run may have;
	// replay=true when it already existed (*run then holds it).
	CreateFXReversalRun(ctx context.Context, run *domain.FXRevaluationRun) (replay bool, err error)
	GetFXRevaluationRun(ctx context.Context, runID string) (*domain.FXRevaluationRun, error)
	ListFXRevaluationRuns(ctx context.Context, legalEntityID, fiscalPeriod string) ([]domain.FXRevaluationRun, error)
	// ApproveFXRevaluationRun claims the caller's Idempotency-Key
	// (SPEC_DEVIATIONS A11); PostRevaluation's own already-POSTED check
	// (not a claim) covers Post, as the doc comment there explains.
	ApproveFXRevaluationRun(ctx context.Context, run *domain.FXRevaluationRun, principalID, idempotencyKey, requestHash string, at time.Time) (replay bool, err error)
	// MarkFXRevaluationPosted also enqueues ACC-10's RevaluationPosted event
	// (SPEC_DEVIATIONS A12) in the same transaction.
	MarkFXRevaluationPosted(ctx context.Context, runID, legalEntityID, journalID, principalID string, at time.Time, correlationID string) error

	// ACC-17's migration-batch write side (CreateMigrationBatch,
	// ApproveMigrationBatch, CertifyMigrationBatch, etc.) was retired here —
	// see SPEC_DEVIATIONS.md A9. The real migration posting path is now
	// general-ledger-svc's own kernel (internal/kernel/migration.go), driven
	// by migration-integrity-svc.

	// ACC-16 (Signed Financial Snapshot) — see domain.FinancialSnapshot's
	// doc comment for the authority boundary these implement. Every snapshot is minted
	// under a claimed key (ID-01, PC-03h); the store's unclaimed CreateFinancialSnapshot
	// is not reachable from the API.
	// Tracker ID-01: the claimed snapshot creates and their pre-computation replay lookup.
	CreateFinancialSnapshotClaimed(ctx context.Context, snap *domain.FinancialSnapshot, fromTrialBalance bool, idempotencyKey, requestHash string) (bool, error)
	ReplayFinancialSnapshot(ctx context.Context, fromTrialBalance bool, idempotencyKey, requestHash string) (*domain.FinancialSnapshot, error)
	GetFinancialSnapshot(ctx context.Context, snapshotID string) (*domain.FinancialSnapshot, error)
	SealFinancialSnapshot(ctx context.Context, snapshotID, contentHash, signature, signingKeyID, principalID string, at time.Time) error
	CertifyFinancialSnapshot(ctx context.Context, snapshotID, principalID, reason string, at time.Time) error
	// SupersedeFinancialSnapshotClaimed creates the replacement and supersedes the prior in one claimed transaction
	// (tracker PC-03h).
	SupersedeFinancialSnapshotClaimed(ctx context.Context, priorID string, next *domain.FinancialSnapshot, principalID, idempotencyKey, requestHash string, at time.Time) (bool, error)
	ListSnapshotSupersession(ctx context.Context, legalEntityID, purpose string) ([]domain.FinancialSnapshot, error)
	// RecordSnapshotIntegrityFailure enqueues SnapshotIntegrityFailed to the
	// outbox; it never changes the snapshot row itself.
	RecordSnapshotIntegrityFailure(ctx context.Context, f *domain.SnapshotIntegrityFailure, correlationID, actorID string) error

	// ACC-18 (Source-to-Report Traceability) — see domain.LineageEdge's
	// doc comment for the authority boundary these implement.
	RecordLineageEdge(ctx context.Context, edge *domain.LineageEdge) error
	ListLineageEdgesTo(ctx context.Context, toType, toID string) ([]domain.LineageEdge, error)
	// ListLineageEdgesToAsOf/CreateTracePathVerification/
	// CreateQuarantinedLineageGap/ListQuarantinedLineageGaps back
	// GetLineageAsOf/VerifyTracePath/QuarantineBrokenLineage — see their
	// own doc comments in internal/store.
	ListLineageEdgesToAsOf(ctx context.Context, toType, toID string, asOf time.Time) ([]domain.LineageEdge, error)
	CreateTracePathVerification(ctx context.Context, v *domain.TracePathVerification) error
	// Tracker ID-01: the claimed variant VerifyTracePath uses.
	CreateTracePathVerificationClaimed(ctx context.Context, v *domain.TracePathVerification, idempotencyKey, requestHash string) (bool, error)
	CreateQuarantinedLineageGap(ctx context.Context, g *domain.QuarantinedLineageGap) error
	ListQuarantinedLineageGaps(ctx context.Context, legalEntityID string) ([]domain.QuarantinedLineageGap, error)
	ListPostedJournalRefs(ctx context.Context, legalEntityID string) ([]domain.PostedJournalRef, error)
	// ListPostedJournalLineage is the set-based completeness read: every
	// posted journal ref with whether its edge exists and whether its gap was
	// quarantined, in one query.
	ListPostedJournalLineage(ctx context.Context, legalEntityID string) ([]domain.PostedJournalLineage, error)
	GetLineageProjectionStatus(ctx context.Context, legalEntityID string) (*domain.LineageProjectionStatus, error)
	UpsertLineageProjectionStatus(ctx context.Context, legalEntityID, status string, degradedReason *string, at *time.Time) error
	// CompleteLineageRebuild records a rebuild's final status with its gap-detected and rebuilt events (tracker PC-03g).
	CompleteLineageRebuild(ctx context.Context, res *domain.LineageRebuildResult, principalID string) error
}

type AuthZClient interface {
	CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error
}

// EvidenceChecker is the evidence-requirements contract the handler depends
// on. A nil checker leaves the gate unwired (tests); production always wires
// it in main.
type EvidenceChecker interface {
	EvaluateSufficient(ctx context.Context, tenantID, legalEntityID, domainCode, actionType, correlationID, principalID string, evidenceRefs []string) error
}

type Clients interface {
	GetUnpostedJournalsCount(ctx context.Context, tenantID, legalEntityID, fiscalPeriod string) (int, error)
	CompileTrialBalance(ctx context.Context, tenantID, legalEntityID, fiscalPeriod, principalID string) (map[string]float64, error)
	CompileTrialBalanceDecimal(ctx context.Context, tenantID, legalEntityID, fiscalPeriod, principalID string) (*clients.TrialBalanceForSnapshot, error)
	// CompileValidatedTrialBalance compiles and validates (ACC-15) the trial balance a close certifies.
	CompileValidatedTrialBalance(ctx context.Context, tenantID, legalEntityID, fiscalPeriod, principalID string) (map[string]float64, error)
	ListChartOfAccounts(ctx context.Context, tenantID, principalID string) ([]clients.ChartOfAccountsEntry, error)
	// The AP/AR counts take the period bounds: an unsettled invoice only blocks
	// the period it belongs to. Without them a single outstanding invoice
	// anywhere blocked every period forever.
	GetPostingBacklog(ctx context.Context, tenantID, principalID, legalEntityID string, cutoff time.Time) (domain.PostingBacklog, error)
	ListBankAccounts(ctx context.Context, tenantID, principalID, legalEntityID string) ([]domain.BankAccountRef, error)
	GetBankReconciliationStatus(ctx context.Context, tenantID, principalID, legalEntityID string, start, end time.Time) ([]domain.BankAccountReconStatus, error)
	// CheckARInvoiceExists/CheckAPInvoiceExists/GetPostedJournal, ACC-17's own
	// closure of "Open AR included both in history and opening state" and its
	// source-to-target reconciliation read, were retired with ACC-17's
	// migration-batch write side — see SPEC_DEVIATIONS.md A9.
	UploadCloseEvidence(ctx context.Context, tenantID, legalEntityID, periodName string, trialBalance map[string]float64, principalID string) (string, error)
	// GetControlAccountCode resolves an ACC-06 caller-declared mapping key to
	// the real chart-registered account code it currently names, via GL's
	// ACC-02 mapping endpoint.
	GetControlAccountCode(ctx context.Context, tenantID, mappingKey string) (string, error)
	GetAPSubledgerTotal(ctx context.Context, tenantID, legalEntityID string) (float64, error)
	GetARSubledgerTotal(ctx context.Context, tenantID, legalEntityID string) (float64, error)
	// GetAssetNetBookValueTotal is ACC-06's third subledger source — see
	// its doc comment in internal/clients for why bookID is required.
	GetAssetNetBookValueTotal(ctx context.Context, tenantID, legalEntityID, bookID string) (float64, error)
	// GetAssetDepreciationCompleteness is ACC-06's DEPRECIATION_COMPLETENESS
	// source — see its doc comment in internal/clients.
	GetAssetDepreciationCompleteness(ctx context.Context, tenantID, legalEntityID, fiscalPeriod string) (covered, eligible int, err error)
	// GetInventoryNegativeOnHandCount is ACC-06's INVENTORY_QUANTITY
	// source — see its doc comment in internal/clients.
	GetInventoryNegativeOnHandCount(ctx context.Context, tenantID, legalEntityID string) (int, error)
	// GetCloseGate is financial-control-svc's period-end close gate — see its
	// doc comment in internal/clients. Only consulted when the gate is enforced.
	GetCloseGate(ctx context.Context, tenantID, principalID, legalEntityID, periodID string) (*domain.CloseGateResponse, error)
	// Tracker PC-05a: the ZS-CONTROL engine's AP and AR runs — see internal/clients/pc05a_engine.go.
	EngineControlDefinitionID(ctx context.Context, tenantID, principalID, controlCode string) (string, error)
	FindCurrentEngineRun(ctx context.Context, tenantID, principalID, defID, legalEntityID, periodID string) (*domain.EngineRun, error)
	GetEngineRun(ctx context.Context, tenantID, principalID, runID string) (*domain.EngineRun, error)
	GetEnginePopulations(ctx context.Context, tenantID, principalID, runID string) ([]domain.EnginePopulation, error)
	// GetInventoryValueTotal is ACC-06's INVENTORY_VALUE source — see its
	// doc comment in internal/clients.
	GetInventoryValueTotal(ctx context.Context, tenantID, legalEntityID string) (float64, error)
	// GetProjectPostedRevenueTotal is ACC-06's PROJECT_REVENUE source —
	// see its doc comment in internal/clients.
	GetProjectPostedRevenueTotal(ctx context.Context, tenantID, legalEntityID, fiscalPeriod string) (float64, error)
	// GetInventoryUnapprovedVarianceCount is ACC-06's STOCK_COUNT source
	// — see its doc comment in internal/clients.
	GetInventoryUnapprovedVarianceCount(ctx context.Context, tenantID, legalEntityID, fiscalPeriod string) (int, error)
	// PostAccrualRecognitionJournal is ACC-07's only path to the ledger —
	// see its doc comment in internal/clients for why.
	PostAccrualRecognitionJournal(ctx context.Context, tenantID, legalEntityID, fiscalPeriod, correlationID, principalID, description, debitAccountCode, creditAccountCode string, amount float64, meta domain.GLJournalMeta) (journalID string, err error)
	// ReverseGLJournal is ACC-07's own closure of "Auto-reversal
	// duplicates" — see its doc comment in internal/clients.
	ReverseGLJournal(ctx context.Context, tenantID, principalID, legalEntityID, journalID, reason, correlationID string) (reversingJournalID string, err error)
	// PostAllocationJournal backs ACC-09 — see its doc comment in
	// internal/clients. Account status/type checks for ACC-09/10 read
	// ListChartOfAccounts once per command (see chartIndex).
	PostAllocationJournal(ctx context.Context, tenantID, legalEntityID, fiscalPeriod, correlationID, principalID, description, sourceAccountCode string, sourceAmount float64, debitLines []domain.AllocationJournalLine, meta domain.GLJournalMeta) (journalID string, err error)
	// PostMultiLineJournal backs ACC-10 — see its doc comment in
	// internal/clients.
	PostMultiLineJournal(ctx context.Context, tenantID, legalEntityID, fiscalPeriod, correlationID, principalID, description string, lines []domain.JournalLineInput, meta domain.GLJournalMeta) (journalID string, err error)
}

const (
	actionCloseConfig = "PERIOD_CLOSE_CONFIG"
	// actionCloseExclusionApprove takes a bank account out of the close's
	// reconciliation requirement. Separate from PERIOD_CLOSE_CONFIG because
	// it removes cash from a control rather than adding one: the person who
	// configures checklists is not automatically trusted to waive them.
	actionCloseExclusionApprove = "PERIOD_CLOSE_EXCLUSION_APPROVE"
	actionCloseView             = "PERIOD_CLOSE_VIEW"
	actionCloseInitiate         = "PERIOD_CLOSE_INITIATE"
	// actionPeriodReopen is deliberately its own action, not reused from
	// actionCloseInitiate — ACC-14 invariant #6 requires reopen be
	// "explicit, scoped, approved," and a locked book being reopened is a
	// materially more sensitive event than closing one on schedule. Keeping
	// it a separate action lets this be granted to a narrower, more senior
	// group than ordinary close initiation.
	actionPeriodReopen = "PERIOD_REOPEN"
	// actionCloseApprove hard-closes and recloses: the spec's
	// period.close.approve, distinct from preparing the close
	// (period.close.manage = PERIOD_CLOSE_INITIATE).
	actionCloseApprove = "PERIOD_CLOSE_APPROVE"
	// actionPeriodReopenApprove approves a reopen request someone else made
	// (period.reopen.approve). PERIOD_REOPEN is period.reopen.request.
	actionPeriodReopenApprove = "PERIOD_REOPEN_APPROVE"

	// actionSubledgerControlRun is ACC-06's own action, distinct from
	// actionCloseInitiate — running a control reconciliation is not part of
	// initiating a close (readiness can call this any time, not just at
	// lock), and granting it separately lets an org authorize reconciliation
	// work to a wider group than period-lock itself.
	actionSubledgerControlRun  = "SUBLEDGER_CONTROL_RUN"
	actionSubledgerControlView = "SUBLEDGER_CONTROL_VIEW"
	// ACC-06 governance actions (migration 000025). actionSubledgerControlResolve
	// covers AssignException and RecordResolution — both are the same
	// "work this exception" authority. actionSubledgerControlCertify is
	// separate and more sensitive (maker-checker, ErrControlSelfCertification),
	// covering both CertifyControl and RejectControl — the two ways a
	// certifier can close out a period's control.
	actionSubledgerControlResolve = "SUBLEDGER_CONTROL_RESOLVE"
	actionSubledgerControlCertify = "SUBLEDGER_CONTROL_CERTIFY"

	// ACC-07 (Accruals) actions. Create/Submit are one authority (the
	// preparer); Approve is deliberately separate (segregation of duties —
	// the same principal creating a schedule and approving it is exactly
	// what an approval step exists to prevent). Recognition and
	// amend/cancel are their own actions too: running a recognition posts
	// a real ledger entry and amending/cancelling changes a schedule's
	// future, both materially different acts from viewing or approving one.
	actionAccrualCreate    = "ACCRUAL_CREATE"
	actionAccrualApprove   = "ACCRUAL_APPROVE"
	actionAccrualRecognize = "ACCRUAL_RECOGNIZE"
	actionAccrualAmend     = "ACCRUAL_AMEND"
	actionAccrualCancel    = "ACCRUAL_CANCEL"
	actionAccrualView      = "ACCRUAL_VIEW"
	// actionAccrualReverse is deliberately its own action, not reused from
	// actionAccrualRecognize — reversing a posted recognition is a
	// materially more sensitive act than posting one in the first place
	// (it un-does an already-evidenced accounting fact), the same
	// reasoning actionPeriodReopen already applies to reopening a locked
	// period versus closing one.
	actionAccrualReverse = "ACCRUAL_RECOGNITION_REVERSE"

	// ACC-08 (Prepayments & Deferrals) actions — same segregation-of-duties
	// posture as ACC-07's: approve is its own action, separate from create.
	actionPrepaymentCreate    = "PREPAYMENT_CREATE"
	actionPrepaymentApprove   = "PREPAYMENT_APPROVE"
	actionPrepaymentRecognize = "PREPAYMENT_RECOGNIZE"
	actionPrepaymentModify    = "PREPAYMENT_MODIFY"
	actionPrepaymentTerminate = "PREPAYMENT_TERMINATE"
	actionPrepaymentView      = "PREPAYMENT_VIEW"

	// ACC-09 (Allocation Engine) actions — same segregation-of-duties
	// posture: approving a rule is its own action, separate from creating
	// one, and executing/reprocessing (both post real ledger entries) are
	// separate again from viewing.
	actionAllocationRuleCreate    = "ALLOCATION_RULE_CREATE"
	actionAllocationRuleApprove   = "ALLOCATION_RULE_APPROVE"
	actionAllocationRuleSupersede = "ALLOCATION_RULE_SUPERSEDE"
	actionAllocationExecute       = "ALLOCATION_EXECUTE"
	actionAllocationView          = "ALLOCATION_VIEW"

	// ACC-10 (FX Revaluation) actions — same segregation-of-duties posture:
	// approve and post are each their own action, and both are more
	// sensitive than starting or viewing a run.
	actionFXRevaluationStart   = "FX_REVALUATION_START"
	actionFXRevaluationApprove = "FX_REVALUATION_APPROVE"
	actionFXRevaluationPost    = "FX_REVALUATION_POST"
	actionFXRevaluationView    = "FX_REVALUATION_VIEW"

	// ACC-17's migration-batch actions (MIGRATION_BATCH_CREATE/VALIDATE/
	// APPROVE/COMMIT/CERTIFY/VIEW) were retired along with its handlers —
	// see SPEC_DEVIATIONS.md A9.

	// ACC-16 (Signed Financial Snapshot) actions. Seal, Certify and
	// Supersede are each their own action — the same escalating
	// segregation-of-duties posture as every other stateful ACC pipeline
	// this pass has built.
	actionSnapshotCreate    = "SNAPSHOT_CREATE"
	actionSnapshotSeal      = "SNAPSHOT_SEAL"
	actionSnapshotCertify   = "SNAPSHOT_CERTIFY"
	actionSnapshotSupersede = "SNAPSHOT_SUPERSEDE"
	actionSnapshotView      = "SNAPSHOT_VIEW"
	actionSnapshotVerify    = "SNAPSHOT_VERIFY"

	// ACC-18 (Source-to-Report Traceability) actions. Rebuilding the
	// projection is a heavier operation than reading it, so it gets its
	// own action rather than reusing the view grant.
	actionLineageView       = "LINEAGE_VIEW"
	actionLineageRebuild    = "LINEAGE_REBUILD"
	actionLineageVerifyPath = "LINEAGE_VERIFY_PATH"
	// actionLineageQuarantine is deliberately its own action, distinct
	// from actionLineageRebuild — accepting a gap as permanently known
	// (rather than fixing it) is a materially more sensitive decision
	// than an ordinary rebuild, and it changes what
	// VerifyLineageCompleteness reports from that point on.
	actionLineageQuarantine = "LINEAGE_QUARANTINE"
)

type Handler struct {
	store    Store
	authz    AuthZClient
	clients  Clients
	evidence EvidenceChecker
	// signer signs close evidence and ACC-16 snapshots (see signEvidence); nil refuses to sign. legacyKid names the key
	// that signed evidence recorded without a key id (before migration 000026).
	signer    EvidenceSigner
	legacyKid string
	log       *zap.Logger
	// enforceCloseGate makes period close depend on financial-control-svc's
	// close gate. Off by default; see SetCloseGateEnforced.
	enforceCloseGate bool
	// subledgerGateOff disables the ACC-06 subledger-agreement close
	// blocker. Named for the exception so the zero value enforces: a handler
	// built without an explicit choice must not close on unchecked
	// subledgers. See SetSubledgerControlGateEnforced.
	subledgerGateOff bool
	// bankReconGateOff disables the bank reconciliation blocker; the zero
	// value enforces, for the same reason as subledgerGateOff.
	bankReconGateOff bool
	// bankReconCutoffDays — see config.BankReconCutoffDays. Zero means the
	// statement must be dated on the period's last day itself.
	bankReconCutoffDays int

	// REF-05 cutover phase 1 (see period_mirror.go). All nil/empty by default,
	// which means: no mirroring, and the workflow-ref endpoint refuses everyone.
	// The accounting kernel (general-ledger-svc): its close evidence as a readiness input and its period seal. Both are off unless
	// SetKernelClose turns them on, and a nil kernel never consults anything.
	kernel             KernelClose
	kernelGate         bool
	kernelSeal         bool
	kernelRequire      []string
	mirror             PeriodMirror
	// grants: ACC-14 reperform grants for BNK-05 (SetReperformGrants); nil = off.
	grants ReperformGrantStore
	workflowRefs       WorkflowRefReader
	workflowRefCallers map[string]struct{}

	// gateModes (tracker PC-05b, SetCloseGateModes): the close reads each gate's mode per legal entity from
	// close_gate_modes. nil keeps the deployment-wide settings alone (behaviour before PC-05b).
	gateModes *gateModeSettings

	// treasuryGate (tracker TR-05c4, SetTreasuryTransferGate): treasury's close blockers as the TREASURY_TRANSFER gate.
	// nil: the gate does not exist (behaviour before TR-05c4).
	treasuryGate *treasuryGateSettings
}

// KernelClose is what the period close asks of the accounting kernel.
type KernelClose interface {
	GetKernelCloseEvidence(ctx context.Context, tenantID, principalID, legalEntityID, fiscalPeriod string, require []string) (*domain.KernelCloseEvidence, error)
	// idempotencyKey names the one command: a resend of it with the same key changes nothing in the kernel (tracker ID-14).
	ApplyKernelPeriodSeal(ctx context.Context, tenantID, principalID, legalEntityID, fiscalPeriod, action, authorityRef, reason, idempotencyKey string) (changed bool, err error)
}

// SetKernelClose wires the accounting kernel into the close. gate makes the kernel's close evidence a readiness input (open
// reconciliation cases, failed postings, unrevalued foreign items and journals in the review queue then block a close); seal makes
// a close seal the period in the kernel, so no posting can reach the period after its watermark, and a reopen lift the seal under
// the reopen's own authority. require names the reconciliations that must have been run. Both default to off.
func (h *Handler) SetKernelClose(k KernelClose, gate, seal bool, require []string) *Handler {
	h.kernel, h.kernelGate, h.kernelSeal, h.kernelRequire = k, gate, seal, require
	return h
}

// SetCloseGateEnforced turns the financial-control-svc close-gate dependency
// on or off. Off (the zero value) never calls the service and adds no issue.
func (h *Handler) SetCloseGateEnforced(enforce bool) *Handler {
	h.enforceCloseGate = enforce
	return h
}

// SetSubledgerControlGateEnforced turns the ACC-06 subledger-agreement
// blocker on (the default) or off. Off exists only for an environment whose
// AR/AP control-account mappings are not configured yet, where no control run
// could ever pass; it is reported loudly at startup.
func (h *Handler) SetSubledgerControlGateEnforced(enforce bool) *Handler {
	h.subledgerGateOff = !enforce
	return h
}

// SetBankReconciliationGate turns the bank reconciliation blocker on (the
// default) or off and sets the statement cut-off in days before period end.
func (h *Handler) SetBankReconciliationGate(enforce bool, cutoffDays int) *Handler {
	h.bankReconGateOff = !enforce
	h.bankReconCutoffDays = cutoffDays
	return h
}

// defaultBankReconCutoffDays matches config's default for a handler built
// without SetBankReconciliationGate (tests, and any future constructor).
const defaultBankReconCutoffDays = 4

func New(store Store, authz AuthZClient, clients Clients, signingKey []byte, log *zap.Logger) *Handler {
	return &Handler{
		store:               store,
		authz:               authz,
		clients:             clients,
		signer:              legacyHMACSigner(signingKey),
		legacyKid:           LegacySigningKid,
		log:                 log,
		bankReconCutoffDays: defaultBankReconCutoffDays,
	}
}

// WithEvidenceGate wires the evidence-requirements gate into period close.
// Without it the gate is not consulted.
func (h *Handler) WithEvidenceGate(c EvidenceChecker) *Handler {
	h.evidence = c
	return h
}

// checkEvidence refuses a close when required evidence is missing or the
// evidence service cannot answer.
func (h *Handler) checkEvidence(w http.ResponseWriter, r *http.Request, tenantID, legalEntityID, principalID, actionType string) bool {
	if h.evidence == nil {
		return true
	}
	refs := evidenceRefsFromHeader(r.Header.Get("X-Evidence-Refs"))
	err := h.evidence.EvaluateSufficient(r.Context(), tenantID, legalEntityID,
		"FINANCE", actionType, r.Header.Get("X-Correlation-ID"), principalID, refs)
	switch {
	case err == nil:
		return true
	case errors.Is(err, evidencereq.ErrEvidenceMissing):
		writeError(w, http.StatusUnprocessableEntity, "evidence_missing", "required evidence is missing")
	default:
		h.log.Error("evidence gate unavailable — failing closed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "evidence_service_unavailable", "")
	}
	return false
}

func evidenceRefsFromHeader(raw string) []string {
	var refs []string
	for _, ref := range strings.Split(raw, ",") {
		if ref = strings.TrimSpace(ref); ref != "" {
			refs = append(refs, ref)
		}
	}
	return refs
}

func RegisterRoutes(r chi.Router, h *Handler) {
	registerReperformGrantRoutes(r, h)
	r.Route("/v1/close/reopen-requests", func(r chi.Router) {
		r.Post("/{request_id}/approve", h.ApproveReopen)
		r.Post("/{request_id}/reject", h.RejectReopen)
	})
	r.Route("/v1/close/gate-modes", func(r chi.Router) {
		r.Get("/", h.ListCloseGateModes)
		r.Post("/", h.RequestCloseGateMode)
		r.Get("/effective", h.GetEffectiveCloseGateModes)
		r.Post("/{mode_id}/approve", h.ApproveCloseGateMode)
		r.Post("/{mode_id}/reject", h.RejectCloseGateMode)
	})
	r.Route("/v1/close/requirements", func(r chi.Router) {
		r.Get("/", h.GetCloseChecklist)
		r.Post("/", h.AddCloseRequirement)
		r.Post("/{id}/remove", h.RemoveCloseRequirement)
	})
	r.Get("/v1/close/workflow-refs/{ref}", h.GetWorkflowRef)
	r.Route("/v1/close/periods", func(r chi.Router) {
		r.Post("/", h.CreateFiscalPeriod)
		r.Get("/", h.ListFiscalPeriods)
		r.Get("/status", h.GetPeriodStatus)
		r.Get("/{id}/readiness", h.GetPeriodReadiness)
		r.Get("/{id}/evidence", h.GetPeriodEvidence)
		r.Post("/{id}/soft-close", h.StartSoftClose)
		r.Post("/{id}/close-review", h.EnterCloseReview)
		r.Post("/{id}/hard-close", h.HardClosePeriod)
		// /lock predates the state machine; it is hard close and, like it,
		// requires CLOSE_REVIEW.
		r.Post("/{id}/lock", h.HardClosePeriod)
		r.Post("/{id}/reclose", h.ReclosePeriod)
		r.Post("/{id}/reopen-requests", h.RequestReopen)
		r.Post("/{id}/reperform-grants", h.IssueReperformGrant)
		r.Post("/{id}/reopen", h.RetiredReopen)
		r.Get("/{id}/history", h.GetCloseHistory)
		r.Get("/{id}/available-actions", h.GetAvailableCloseActions)
		r.Post("/{id}:mirror-to-period-service", h.MirrorPeriodToPeriodService)
	})
	r.Get("/v1/subledger-control/blocking", h.GetCloseBlockingControls)
	r.Route("/v1/subledger-control/runs", func(r chi.Router) {
		r.Post("/", h.RunSubledgerControl)
		r.Get("/", h.ListSubledgerControlRuns)
		r.Get("/{id}", h.GetControlRun)
		r.Get("/{id}/variance", h.ExplainVariance)
		r.Post("/{id}/certify", h.CertifyControl)
		r.Post("/{id}/reject", h.RejectControl)
		r.Post("/{id}/reperform", h.ReperformControl)
	})
	r.Route("/v1/subledger-control/exceptions", func(r chi.Router) {
		r.Get("/", h.ListOpenExceptions)
		r.Get("/{id}", h.GetControlException)
		r.Post("/{id}/assign", h.AssignException)
		r.Post("/{id}/resolve", h.RecordResolution)
	})
	r.Route("/v1/accruals", func(r chi.Router) {
		r.Post("/", h.CreateAccrual)
		r.Get("/", h.ListAccruals)
		r.Get("/{id}", h.GetAccrual)
		r.Post("/{id}/submit", h.SubmitAccrual)
		r.Post("/{id}/approve", h.ApproveAccrual)
		r.Post("/{id}/amend", h.AmendFutureSchedule)
		r.Get("/{id}/amendments", h.ListAccrualAmendments)
		r.Post("/{id}/amendments/{amendment_id}/approve", h.ApproveAccrualAmendment)
		r.Post("/{id}/amendments/{amendment_id}/reject", h.RejectAccrualAmendment)
		r.Post("/{id}/cancel", h.CancelFutureAccrual)
		r.Post("/{id}/recognize", h.RunAccrualRecognition)
		r.Get("/{id}/recognitions", h.ListRecognitions)
		r.Post("/{id}/recognitions/{fiscal_period}/reverse", h.ReverseAccrualRecognition)
	})
	r.Route("/v1/prepayments", func(r chi.Router) {
		r.Post("/", h.CreatePrepayment)
		r.Get("/", h.ListPrepayments)
		r.Get("/{id}", h.GetPrepayment)
		r.Get("/{id}/remaining-balance", h.GetPrepaymentRemainingBalance)
		r.Post("/{id}/approve", h.ApprovePrepayment)
		r.Post("/{id}/modify", h.ModifyPrepayment)
		r.Get("/{id}/amendments", h.ListPrepaymentAmendments)
		r.Post("/{id}/amendments/{amendment_id}/approve", h.ApprovePrepaymentAmendment)
		r.Post("/{id}/amendments/{amendment_id}/reject", h.RejectPrepaymentAmendment)
		r.Post("/{id}/recognize", h.RunPrepaymentRecognition)
		r.Post("/{id}/terminate", h.TerminatePrepayment)
		r.Get("/{id}/recognitions", h.ListPrepaymentRecognitions)
	})
	r.Route("/v1/allocation-rules", func(r chi.Router) {
		r.Post("/", h.CreateAllocationRule)
		r.Get("/", h.ListAllocationRules)
		r.Get("/{id}", h.GetAllocationRule)
		r.Post("/{id}/approve", h.ApproveAllocationRule)
		r.Post("/{id}/supersede", h.SupersedeAllocationRule)
	})
	r.Route("/v1/allocation-runs", func(r chi.Router) {
		r.Post("/", h.ExecuteAllocation)
		r.Get("/exceptions", h.ListAllocationExceptions)
		r.Get("/{id}", h.GetAllocationRun)
		r.Post("/{id}/reprocess", h.ReprocessAllocationRun)
	})
	r.Route("/v1/fx-revaluations", func(r chi.Router) {
		r.Post("/", h.StartRevaluation)
		r.Post("/reverse", h.ReversePriorRevaluation)
		r.Get("/", h.ListFXRevaluations)
		r.Get("/{id}", h.GetFXRevaluation)
		r.Post("/{id}/approve", h.ApproveRevaluation)
		r.Post("/{id}/post", h.PostRevaluation)
	})
	r.Route("/v1/financial-snapshots", func(r chi.Router) {
		r.Post("/", h.CreateFinancialSnapshot)
		r.Post("/from-trial-balance", h.CreateFinancialSnapshotFromTrialBalance)
		r.Get("/supersession", h.ListSnapshotSupersession)
		r.Get("/{id}", h.GetFinancialSnapshotHandler)
		// The spec lists VerifySnapshotIntegrity as "GET/POST"; it is a
		// read either way, so both verbs reach the same handler.
		r.Get("/{id}/verify", h.VerifySnapshotIntegrity)
		r.Post("/{id}/verify", h.VerifySnapshotIntegrity)
		r.Post("/{id}/seal", h.SealSnapshot)
		r.Post("/{id}/certify", h.CertifySnapshot)
		r.Post("/{id}/supersede", h.SupersedeSnapshot)
	})
	r.Route("/v1/lineage", func(r chi.Router) {
		r.Get("/journals/{id}/source", h.TraceJournalToSource)
		r.Get("/journals/{id}/source/as-of", h.GetLineageAsOf)
		r.Get("/verify", h.VerifyLineageCompleteness)
		r.Get("/status", h.GetLineageProjectionStatusHandler)
		r.Post("/rebuild", h.RebuildLineageProjection)
		r.Post("/verify-path", h.VerifyTracePath)
		r.Post("/quarantine", h.QuarantineBrokenLineage)
	})
}

// ── Close checklist (ACC-14) ───────────────────────────────────────────────────

// closeRequirementAction is the permission a requirement needs: adding a
// control is configuration, waiving a bank account is an approval.
func closeRequirementAction(kind string) string {
	if kind == domain.CloseRequirementBankAccountExclusion {
		return actionCloseExclusionApprove
	}
	return actionCloseConfig
}

// validateCloseRequirement checks a request's shape before it reaches the
// database (whose CHECK constraint enforces the same rules), so a caller gets
// a message naming the problem rather than a constraint name.
func validateCloseRequirement(req *domain.CloseRequirementRequest) (code, detail string) {
	req.Subledger = strings.ToUpper(strings.TrimSpace(req.Subledger))
	req.BookID = strings.TrimSpace(req.BookID)
	req.BankAccountID = strings.TrimSpace(req.BankAccountID)
	req.Reason = strings.TrimSpace(req.Reason)
	if strings.TrimSpace(req.LegalEntityID) == "" {
		return "missing_fields", "legal_entity_id is required"
	}
	switch req.Kind {
	case domain.CloseRequirementSubledgerControl:
		if req.BankAccountID != "" {
			return "invalid_requirement", "bank_account_id does not apply to a SUBLEDGER_CONTROL requirement"
		}
		for _, base := range domain.BaselineSubledgerControls {
			if req.Subledger == base {
				return "baseline_requirement", req.Subledger + " is required for every entity already and cannot be added or removed"
			}
		}
		known := false
		for _, opt := range domain.OptionalSubledgerControls {
			known = known || req.Subledger == opt
		}
		if !known {
			return "invalid_subledger", "subledger must be one of " + strings.Join(domain.OptionalSubledgerControls, ", ")
		}
		if req.Subledger == "ASSETS" && req.BookID == "" {
			return "missing_fields", "book_id is required for an ASSETS requirement: the control reconciles one asset book"
		}
		if req.Subledger != "ASSETS" && req.BookID != "" {
			return "invalid_requirement", "book_id applies only to ASSETS"
		}
	case domain.CloseRequirementBankAccountExclusion:
		if req.Subledger != "" || req.BookID != "" {
			return "invalid_requirement", "subledger and book_id do not apply to a BANK_ACCOUNT_EXCLUSION"
		}
		if req.BankAccountID == "" {
			return "missing_fields", "bank_account_id is required"
		}
		if req.Reason == "" {
			return "missing_fields", "reason is required: an excluded account is a waived control and must say why it is immaterial"
		}
	default:
		return "invalid_kind", "kind must be SUBLEDGER_CONTROL or BANK_ACCOUNT_EXCLUSION"
	}
	return "", ""
}

// ── GET /v1/close/requirements?legal_entity_id= ─────────────────────────────

func (h *Handler) GetCloseChecklist(w http.ResponseWriter, r *http.Request) {
	legalEntityID := strings.TrimSpace(r.URL.Query().Get("legal_entity_id"))
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionCloseView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	reqs, err := h.store.ListCloseRequirements(r.Context(), legalEntityID)
	if err != nil {
		h.writeStoreErr(w, err, "requirement_not_found")
		return
	}
	writeJSON(w, http.StatusOK, buildCloseChecklist(legalEntityID, reqs))
}

func buildCloseChecklist(legalEntityID string, reqs []domain.CloseRequirement) domain.CloseChecklist {
	out := domain.CloseChecklist{
		LegalEntityID:             legalEntityID,
		BaselineSubledgerControls: append([]string{}, domain.BaselineSubledgerControls...),
		RequiredSubledgerControls: []domain.CloseRequirement{},
		ExcludedBankAccounts:      []domain.CloseRequirement{},
	}
	for _, cr := range reqs {
		if cr.Kind == domain.CloseRequirementBankAccountExclusion {
			out.ExcludedBankAccounts = append(out.ExcludedBankAccounts, cr)
		} else {
			out.RequiredSubledgerControls = append(out.RequiredSubledgerControls, cr)
		}
	}
	return out
}

// ── POST /v1/close/requirements ─────────────────────────────────────────────

func (h *Handler) AddCloseRequirement(w http.ResponseWriter, r *http.Request) {
	var req domain.CloseRequirementRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if code, detail := validateCloseRequirement(&req); code != "" {
		writeError(w, http.StatusBadRequest, code, detail)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, closeRequirementAction(req.Kind)); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if req.Kind == domain.CloseRequirementBankAccountExclusion {
		accounts, err := h.clients.ListBankAccounts(r.Context(), tenantID, principalID, req.LegalEntityID)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "treasury_unavailable",
				"cannot confirm the bank account belongs to this entity: "+err.Error())
			return
		}
		known := false
		for _, a := range accounts {
			known = known || a.BankAccountID == req.BankAccountID
		}
		if !known {
			// An exclusion for an account that is not the entity's would
			// waive nothing today and silently waive whatever later reuses
			// the id; refuse it.
			writeError(w, http.StatusUnprocessableEntity, "unknown_bank_account", string(domain.ErrUnknownBankAccount))
			return
		}
	}
	cr := &domain.CloseRequirement{
		RequirementID: uuid.NewString(), TenantID: tenantID, LegalEntityID: req.LegalEntityID,
		Kind: req.Kind, Subledger: req.Subledger, BookID: req.BookID, BankAccountID: req.BankAccountID,
		Reason: req.Reason, CreatedAt: time.Now().UTC(), CreatedByPrincipalID: principalID,
	}
	created, err := h.store.CreateCloseRequirement(r.Context(), cr)
	if err != nil {
		h.writeStoreErr(w, err, "requirement_not_found")
		return
	}
	if !created {
		// Already on the checklist: a replay, answered with the existing item.
		writeJSON(w, http.StatusOK, cr)
		return
	}
	writeJSON(w, http.StatusCreated, cr)
}

// ── POST /v1/close/requirements/{id}/remove ─────────────────────────────────

func (h *Handler) RemoveCloseRequirement(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req domain.RemoveCloseRequirementRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "reason is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	existing, err := h.store.GetCloseRequirement(r.Context(), id)
	if errors.Is(err, domain.ErrCloseRequirementNotFound) {
		writeError(w, http.StatusNotFound, "requirement_not_found", "")
		return
	}
	if err != nil {
		h.writeStoreErr(w, err, "requirement_not_found")
		return
	}
	// Same permission as adding it: un-waiving an account restores a control
	// but is still a change to the waiver, and dropping a required control
	// weakens the close just as adding one strengthens it.
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, closeRequirementAction(existing.Kind)); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	// ACC-06's own negative path, "close role cannot waive unresolved
	// mandatory break": a PERIOD_CLOSE_CONFIG holder may not delete a
	// checklist-added control while its latest run is an unresolved
	// EXCEPTION. Removing the requirement would make the break disappear
	// from the close, which is exactly the waiver the spec forbids. The
	// baseline AR/AP controls are not checklist rows and are protected
	// separately by validation.
	if existing.Kind == domain.CloseRequirementSubledgerControl {
		unresolved, err := h.store.HasUnresolvedException(r.Context(), existing.LegalEntityID, existing.Subledger, existing.BookID)
		if err != nil {
			h.writeStoreErr(w, err, "requirement_not_found")
			return
		}
		if unresolved {
			writeError(w, http.StatusUnprocessableEntity, "control_has_unresolved_exception", string(domain.ErrControlHasUnresolvedException))
			return
		}
	}
	removed, err := h.store.RemoveCloseRequirement(r.Context(), id, principalID, strings.TrimSpace(req.Reason), time.Now().UTC())
	if errors.Is(err, domain.ErrCloseRequirementNotFound) {
		writeError(w, http.StatusConflict, "requirement_already_removed", "")
		return
	}
	if err != nil {
		h.writeStoreErr(w, err, "requirement_not_found")
		return
	}
	writeJSON(w, http.StatusOK, removed)
}

// ── POST /v1/close/periods ────────────────────────────────────────────────────────

func (h *Handler) CreateFiscalPeriod(w http.ResponseWriter, r *http.Request) {
	var req domain.PeriodCreateRequest
	if !decodeJSON(w, r, &req) {
		return
	}

	if req.LegalEntityID == "" || req.PeriodName == "" || req.PeriodStart.IsZero() || req.PeriodEnd.IsZero() {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id, period_name, period_start, period_end are required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionCloseConfig); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	if !req.PeriodEnd.After(req.PeriodStart) {
		// A period that ends before it begins contains nothing, so every
		// readiness check trivially passes and it locks clean — an empty close
		// over a window that cannot hold a transaction.
		writeError(w, http.StatusBadRequest, "invalid_period_range", "period_end must be after period_start")
		return
	}

	fp := &domain.FiscalPeriod{
		FiscalPeriodID: uuid.NewString(),
		TenantID:       tenantID,
		LegalEntityID:  req.LegalEntityID,
		PeriodName:     req.PeriodName,
		PeriodStart:    req.PeriodStart.UTC(),
		PeriodEnd:      req.PeriodEnd.UTC(),
		CloseStatus:    "OPEN",
	}

	created, err := h.store.CreateFiscalPeriod(r.Context(), fp)
	if err != nil {
		h.writeStoreErr(w, err, "period_not_found")
		return
	}
	if !created {
		// Replay of a prior request for the same (legal_entity_id, period_name)
		// — return the original period rather than erroring.
		writeJSON(w, http.StatusOK, fp)
		return
	}

	writeJSON(w, http.StatusCreated, fp)
}

// ── GET /v1/close/periods ─────────────────────────────────────────────────────────

func (h *Handler) ListFiscalPeriods(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	legalEntityID := q.Get("legal_entity_id")

	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id is required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	// Checked here and not left to the store. Every store method does reject an
	// empty tenant, but relying on that puts the boundary one layer further in
	// than the request it guards — and a handler that never states the
	// requirement will not have it when a future read reaches for a different
	// method. Fail closed at the edge.
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionCloseView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	list, err := h.store.ListFiscalPeriods(r.Context(), legalEntityID)
	if err != nil {
		h.writeStoreErr(w, err, "period_not_found")
		return
	}

	// A nil slice marshals to JSON null, which every caller then has to
	// special-case. An entity with no periods registered is an empty list.
	if list == nil {
		list = []domain.FiscalPeriod{}
	}
	writeJSON(w, http.StatusOK, list)
}

// ── GET /v1/close/periods/status ──────────────────────────────────────────────────

func (h *Handler) GetPeriodStatus(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	legalEntityID := q.Get("legal_entity_id")
	periodName := q.Get("period_name")

	if legalEntityID == "" || periodName == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id and period_name are required")
		return
	}

	// Deliberately not authorized: this is the endpoint general-ledger-svc calls
	// before every journal create, post and reverse, service to service and with
	// no end-user principal to check. It IS tenant isolated, and the scope is
	// required rather than optional — see below for why that matters more here
	// than anywhere else in this service.
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	fp, err := h.store.GetFiscalPeriodByName(r.Context(), legalEntityID, periodName)
	if errors.Is(err, domain.ErrFiscalPeriodNotFound) {
		// A period nobody registered is not open. It used to be answered OPEN, the one place in the estate that
		// failed open on a security-relevant question: a typo'd period, an old year or the wrong entity posted
		// freely. REF-05: posting reads authoritative state with no silent fallback; accounting-period-svc answers
		// an unknown period 404 PERIOD_NOT_FOUND. Here it is a distinct, explicit answer (200, so callers that
		// read it are not confused with a misrouted call): UNREGISTERED in every field. general-ledger-svc
		// refuses it as period_not_registered, and every caller that does not know the value fails closed.
		//
		// The tenant scope above stays mandatory: a missing or wrong scope makes any period look unregistered.
		writeJSON(w, http.StatusOK, domain.PeriodStatusView{
			PeriodName: periodName, CloseStatus: domain.PeriodUnregistered, PeriodState: domain.PeriodUnregistered,
			PostingPolicy: domain.PostingUnregistered,
		})
		return
	}
	if err != nil {
		h.writeStoreErr(w, err, "period_not_found")
		return
	}

	now := time.Now().UTC()
	writeJSON(w, http.StatusOK, domain.PeriodStatusView{
		FiscalPeriodID:  fp.FiscalPeriodID,
		PeriodName:      fp.PeriodName,
		CloseStatus:     fp.LegacyCloseStatus(now),
		PeriodState:     fp.CloseStatus,
		PostingPolicy:   fp.PostingPolicy(now),
		ReopenExpiresAt: fp.ReopenExpiresAt,
	})
}

// ── POST /v1/close/periods/{id}/lock ──────────────────────────────────────────────

// closeMode is the one difference between a hard close and a reclose.
type closeMode struct {
	from, to string
	// reperform: every control run and bank reconciliation the close relies
	// on must postdate the reopen (negative path #4, "Reclose without
	// reperformance") — the evidence of the original close does not count.
	reperform bool
}

var (
	hardCloseMode = closeMode{from: domain.PeriodCloseReview, to: domain.PeriodHardClosed}
	recloseMode   = closeMode{from: domain.PeriodAuthorizedReopen, to: domain.PeriodReclosed, reperform: true}
)

// HardClosePeriod — POST /v1/close/periods/{id}/hard-close (and /lock):
// CLOSE_REVIEW → HARD_CLOSED once every close gate passes, with signed
// evidence. PERIOD_CLOSE_APPROVE.
func (h *Handler) HardClosePeriod(w http.ResponseWriter, r *http.Request) {
	h.closeWithEvidence(w, r, hardCloseMode)
}

// ReclosePeriod — POST /v1/close/periods/{id}/reclose: AUTHORIZED_REOPEN →
// RECLOSED, with new evidence built only from controls and reconciliations
// performed after the reopen. PERIOD_CLOSE_APPROVE.
func (h *Handler) ReclosePeriod(w http.ResponseWriter, r *http.Request) {
	h.closeWithEvidence(w, r, recloseMode)
}

// certifierIndependent enforces ACC-14 §17 "close certifier independent from
// preparers" (SPEC_DEVIATIONS A6, tracker PC-02). The preparers are:
//   - for a hard close, who soft-closed and who entered close review
//     (REF-05 refuses a HARD_CLOSE by the soft-close requester too);
//   - for a reclose, who approved the current reopen and who requested it:
//     the requester asked for the corrections the reclose certifies.
//
// A preparer that is not on record is refused (409), not skipped: without it
// independence cannot be shown. It writes the refusal and reports false.
func (h *Handler) certifierIndependent(w http.ResponseWriter, r *http.Request, fiscalPeriodID, principalID string, mode closeMode) bool {
	preparers := make([]string, 0, 2)
	states := []string{mode.from}
	if !mode.reperform {
		states = append(states, domain.PeriodSoftClose)
	}
	for _, state := range states {
		p, err := h.store.GetLatestTransitionPrincipal(r.Context(), fiscalPeriodID, state)
		if err != nil {
			h.writeStoreErr(w, err, "period_not_found")
			return false
		}
		preparers = append(preparers, p)
	}
	if mode.reperform {
		requester, err := h.store.GetCurrentReopenRequester(r.Context(), fiscalPeriodID)
		if err != nil {
			h.writeStoreErr(w, err, "period_not_found")
			return false
		}
		preparers = append(preparers, requester)
	}
	for _, p := range preparers {
		if strings.TrimSpace(p) == "" {
			writeError(w, http.StatusConflict, "preparer_not_recorded", string(domain.ErrPreparerNotRecorded))
			return false
		}
	}
	for _, p := range preparers {
		if p == principalID {
			writeError(w, http.StatusForbidden, "certifier_not_independent", string(domain.ErrCertifierNotIndependent))
			return false
		}
	}
	return true
}

// certifierApprovedNoWaiver applies CTO directive ZS-FIN-CTO-002 C1(a) (tracker PC-02b): the close certifier differs
// from "anybody approving relied-upon exclusion or checklist removal". The waivers are the ones this close's reliance
// rests on: each bank account it does not require a reconciliation for because the checklist excludes it, and each
// subledger control it does not require because someone removed it and it was not required again. Fails closed: a
// waiver whose approver is not on record is 409 preparer_not_recorded. Runs before the kernel seal, like
// certifierIndependent.
func certifierApprovedNoWaiver(w http.ResponseWriter, reliance *domain.CloseReliance, principalID string) bool {
	type waiver struct{ requirementID, approver string }
	var waivers []waiver
	for _, x := range reliance.ExcludedBankAccounts {
		waivers = append(waivers, waiver{x.RequirementID, x.ApprovedByPrincipalID})
	}
	for _, x := range reliance.RemovedSubledgerControls {
		waivers = append(waivers, waiver{x.RequirementID, x.RemovedByPrincipalID})
	}
	for _, x := range waivers {
		if strings.TrimSpace(x.approver) == "" {
			writeError(w, http.StatusConflict, "preparer_not_recorded",
				fmt.Sprintf("%s: the approver of waiver %s is not on record", domain.ErrPreparerNotRecorded, x.requirementID))
			return false
		}
	}
	var own []string
	for _, x := range waivers {
		if x.approver == principalID {
			own = append(own, x.requirementID)
		}
	}
	if len(own) > 0 {
		writeError(w, http.StatusForbidden, "certifier_approved_waiver",
			fmt.Sprintf("%s (checklist requirements %s)", domain.ErrCertifierApprovedWaiver, strings.Join(own, ", ")))
		return false
	}
	return true
}

func (h *Handler) closeWithEvidence(w http.ResponseWriter, r *http.Request, mode closeMode) {
	id := chi.URLParam(r, "id")
	correlationID := r.Header.Get("X-Correlation-ID")
	if correlationID == "" {
		correlationID = uuid.NewString()
	}
	r.Header.Set("X-Correlation-ID", correlationID)

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	fp, err := h.store.GetFiscalPeriod(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, err, "period_not_found")
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, fp.LegalEntityID, actionCloseApprove); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	evidenceAction := "PERIOD_LOCK"
	if mode.reperform {
		evidenceAction = "PERIOD_RECLOSE"
	}
	if !h.checkEvidence(w, r, tenantID, fp.LegalEntityID, principalID, evidenceAction) {
		return
	}

	if fp.CloseStatus != mode.from {
		if fp.CloseStatus == mode.to {
			writeError(w, http.StatusUnprocessableEntity, "period_already_locked", string(domain.ErrPeriodAlreadyLocked))
			return
		}
		writeError(w, http.StatusConflict, "invalid_period_transition",
			fmt.Sprintf("%s; the period is %s and this command needs %s", domain.ErrInvalidPeriodTransition, fp.CloseStatus, mode.from))
		return
	}

	if !h.certifierIndependent(w, r, fp.FiscalPeriodID, principalID, mode) {
		return
	}

	var notBefore *time.Time
	if mode.reperform {
		notBefore = fp.ReopenedAt
	}

	// Step 1: Run Readiness Checks (FAIL CLOSED on any dependency query error)
	blockingIssues, reliance, err := h.checkReadiness(r.Context(), tenantID, principalID, fp, notBefore)
	if err != nil {
		h.writeReadinessErr(w, err)
		return
	}
	if !certifierApprovedNoWaiver(w, reliance, principalID) {
		return
	}

	if len(blockingIssues) > 0 {
		h.log.Warn("period close blocked by outstanding items", zap.String("period_id", id), zap.Strings("reasons", blockingIssues))
		writeJSON(w, http.StatusUnprocessableEntity, domain.ReadinessCheckResponse{
			IsReady:        false,
			BlockingIssues: blockingIssues,
		})
		return
	}

	// Seal the period in the accounting kernel before anything is compiled from it: from here no posting can reach the period, so the
	// trial balance taken next is of a ledger that can no longer move under it. A seal that cannot be taken stops the close (fail
	// closed). If a later step fails, the seal this request took is lifted again, under an authority that says why.
	//
	// The seal and its lifting are keyed by this attempt, not by the correlation ID: a caller that retries a failed close under the
	// same correlation must seal again, and a key bound to the correlation would only replay the earlier attempt's outcome (a RESEAL
	// replayed after that attempt's own seal was lifted answers REOPENED, and the retry could never close).
	//
	// The seal also stays once the period authority (REF-05) has accepted the close, even if a later local step fails: the
	// authority then says the period is closed, and lifting the seal would leave GL open to postings for a period its
	// authority has closed (tracker PC-01). A retry of the same command completes the close locally.
	sealedHere, closed, authorityClosed := false, false, false
	attempt := uuid.NewString()
	if h.kernel != nil && h.kernelSeal {
		action := "SEAL"
		if mode.reperform {
			action = "RESEAL"
		}
		changed, err := h.kernel.ApplyKernelPeriodSeal(r.Context(), tenantID, principalID, fp.LegalEntityID, fp.PeriodName, action, "", "", "period-close:"+attempt+":"+action)
		if err != nil {
			h.log.Error("failed to seal the period in the accounting kernel", zap.String("period_id", id), zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "close_failed", "cannot seal the period in the accounting kernel: "+err.Error())
			return
		}
		sealedHere = changed
	}
	defer func() {
		if sealedHere && !closed && authorityClosed {
			h.log.Error("the period authority closed the period but the local close did not complete: the kernel seal stays, retry the close to finish it",
				zap.String("period_id", id))
			return
		}
		if sealedHere && !closed {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := h.kernel.ApplyKernelPeriodSeal(ctx, tenantID, principalID, fp.LegalEntityID, fp.PeriodName, "REOPEN", "close-aborted:"+correlationID, "the close did not complete", "close-aborted:"+attempt); err != nil {
				h.log.Error("the close failed and the kernel seal it took could not be lifted: the period is sealed in the kernel but not closed here",
					zap.String("period_id", id), zap.Error(err))
			}
		}
	}()

	// Step 2: Compile Trial Balance & Generate Evidence (FAIL CLOSED on error)
	// The trial balance a close certifies is validated against the ledger first (ACC-15 negative path 4).
	balances, err := h.clients.CompileValidatedTrialBalance(r.Context(), tenantID, fp.LegalEntityID, fp.PeriodName, principalID)
	if errors.Is(err, domain.ErrGLAccessDenied) {
		writeError(w, http.StatusForbidden, "ledger_access_denied", "cannot compile trial balance: "+err.Error())
		return
	}
	if errors.Is(err, domain.ErrTrialBalanceMismatch) {
		writeError(w, http.StatusUnprocessableEntity, "trial_balance_mismatch", err.Error())
		return
	}
	if err != nil {
		h.log.Error("failed to compile trial balance", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "close_failed", "cannot compile trial balance: "+err.Error())
		return
	}

	// Upload evidence to Document Vault (exposes file UUID)
	docID, err := h.clients.UploadCloseEvidence(r.Context(), tenantID, fp.LegalEntityID, fp.PeriodName, balances, principalID)
	if err != nil {
		h.log.Error("failed to upload close evidence document", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "close_failed", "failed to record close evidence in vault")
		return
	}

	// Calculate verification hash & cryptographic signature
	keys := make([]string, 0, len(balances))
	for k := range balances {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var buf bytes.Buffer
	for _, k := range keys {
		// Two decimal places, not %f's six. The balances are money summed from
		// NUMERIC(18,2) ledger lines, so anything past the second place is
		// float64 noise — and hashing that noise makes the "verification hash"
		// depend on artefacts of binary floating point rather than on the
		// balance an accountant would read.
		buf.WriteString(fmt.Sprintf("%s:%.2f;", k, balances[k]))
	}

	hashBytes := sha256.Sum256(buf.Bytes())
	trialBalanceHash := hex.EncodeToString(hashBytes[:])
	signature, signingKid, err := h.signEvidence(r.Context(), hashBytes[:])
	if err != nil {
		h.log.Error("the close evidence could not be signed; the period is not closed", zap.String("period_id", id), zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "signing_key_unavailable", "the close evidence could not be signed: "+err.Error())
		return
	}

	now := time.Now().UTC()

	// REF-05 phase 3: the period authority decides first. A refusal returns before anything is written
	// here, and the deferred block lifts any kernel seal this request took. A local failure after REF-05
	// accepted is repaired by retrying the same command: REF-05 then reports the step already in place.
	if h.periodAuthority() {
		if err := h.authorityLock(r.Context(), tenantID, correlationID, principalID, fp, docID, blockingIssues); err != nil {
			h.log.Warn("period authority did not accept the close", zap.String("period_id", id), zap.Error(err))
			writeAuthorityErr(w, err)
			return
		}
		authorityClosed = true
	}

	// Update DB record lock state. The transition re-checks the state under a
	// row lock, so a concurrent transition between the check above and here
	// is refused rather than overwritten.
	lockedAt, evidenceDoc := now, docID
	// The period.closed/period.reclosed event is enqueued in CreateCloseEvidence
	// in the same transaction as the evidence row.
	if current, err := h.store.ApplyPeriodTransition(r.Context(), id, []string{mode.from}, domain.PeriodUpdate{
		To: mode.to, PrincipalID: principalID, At: now, LockedAt: &lockedAt, EvidenceDocID: &evidenceDoc,
		ClearReopen: mode.reperform,
	}, "", "", correlationID, principalID); err != nil {
		if errors.Is(err, domain.ErrInvalidPeriodTransition) && current != nil && current.CloseStatus != mode.to {
			// Moved by someone else between the check above and now: refused,
			// not reported as this command's success.
			h.writeTransitionErr(w, err, current, mode.from)
			return
		}
		if errors.Is(err, domain.ErrInvalidPeriodTransition) && current != nil {
			// Replay of a prior request that already succeeded (e.g. a client
			// timeout on a close call that actually completed server-side) —
			// return the current closed state rather than misreporting this
			// as a store outage.
			closed = true
			writeJSON(w, http.StatusOK, domain.PeriodLockResponse{
				FiscalPeriodID:     current.FiscalPeriodID,
				PeriodName:         current.PeriodName,
				CloseStatus:        current.CloseStatus,
				CloseLockedAt:      derefTime(current.CloseLockedAt),
				EvidenceDocumentID: derefString(current.EvidenceDocumentID),
			})
			return
		}
		h.log.Error("failed to lock fiscal period", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	closed = true // the period is closed here now, so the kernel seal stays

	// Insert close evidence.
	//
	// A failure here used to be logged and swallowed, on the reasoning that the
	// period was already locked. But the evidence row IS the close: the trial
	// balance hash and its signature are the only record of what the books said
	// at the moment they were sealed, and the response below returns a
	// verification_hash that would, in that case, exist nowhere but in this
	// reply. Reporting success would be vouching for evidence that was never
	// written. The period stays locked — it is, and pretending otherwise would
	// be a second lie — and the caller is told plainly that the evidence is
	// missing, which is a condition someone has to act on.
	evidence := &domain.CloseEvidence{
		EvidenceID:       uuid.NewString(),
		TenantID:         tenantID,
		FiscalPeriodID:   id,
		TrialBalanceHash: trialBalanceHash,
		Signature:        signature,
		SigningKeyID:     signingKid,
		GeneratedAt:      now,
	}
	// What the close relied on, pinned to it and signed (ZS-CONTROL-001 §22).
	manifest, err := json.Marshal(reliance)
	if err != nil {
		h.log.Error("period locked but the reliance manifest could not be rendered", zap.String("period_id", id), zap.Error(err))
		writeError(w, http.StatusInternalServerError, "evidence_not_recorded",
			string(domain.ErrEvidenceNotRecorded)+" — the period IS locked, but what it relied on could not be recorded. Do not treat this close as evidenced.")
		return
	}
	manifestHash := sha256.Sum256(manifest)
	evidence.RelianceManifest = string(manifest)
	evidence.RelianceHash = hex.EncodeToString(manifestHash[:])
	relianceSig, relianceKid, err := h.signEvidence(r.Context(), manifestHash[:])
	if err != nil || relianceKid != signingKid {
		h.log.Error("period locked but the reliance manifest could not be signed", zap.String("period_id", id), zap.Error(err),
			zap.String("evidence_kid", signingKid), zap.String("reliance_kid", relianceKid))
		writeError(w, http.StatusInternalServerError, "evidence_not_recorded",
			string(domain.ErrEvidenceNotRecorded)+" — the period IS locked, but what it relied on could not be signed. Do not treat this close as evidenced.")
		return
	}
	evidence.RelianceSignature = relianceSig
	if err := h.store.CreateCloseEvidence(r.Context(), evidence, correlationID, principalID, fp.PeriodName, fp.LegalEntityID); err != nil {
		h.log.Error("period locked but close evidence could not be recorded",
			zap.String("period_id", id), zap.Error(err))
		writeError(w, http.StatusInternalServerError, "evidence_not_recorded",
			string(domain.ErrEvidenceNotRecorded)+
				" — the period IS locked and the trial balance document was uploaded to the vault ("+docID+
				"), but the signed hash was not persisted. Do not treat this close as evidenced.")
		return
	}

	// period.closed/period.reclosed is enqueued inside CreateCloseEvidence's
	// own transaction (the transactional outbox) rather than published here
	// after the fact — see pg_store.go's CreateCloseEvidence doc comment.
	//
	// REF-05 phase 1: best-effort mirror. Runs only when PERIOD_SERVICE_MIRROR=on,
	// is bounded by a short deadline, and can neither fail nor change this response.
	h.mirrorLock(r.Context(), tenantID, correlationID, principalID, fp, docID, blockingIssues)

	writeJSON(w, http.StatusOK, domain.PeriodLockResponse{
		FiscalPeriodID:     id,
		PeriodName:         fp.PeriodName,
		CloseStatus:        mode.to,
		CloseLockedAt:      now,
		EvidenceDocumentID: docID,
		VerificationHash:   trialBalanceHash,
	})
}

// RetiredReopen — POST /v1/close/periods/{id}/reopen. This used to reopen a
// locked period in one step, for one person, permanently: the spec's
// negative path #3, "Reopen without approval". A closed period now reopens
// by request and independent approval, for a bounded time. 410 so a caller
// learns where to go rather than retrying.
func (h *Handler) RetiredReopen(w http.ResponseWriter, r *http.Request) {
	writeError(w, http.StatusGone, "reopen_requires_approval", string(domain.ErrReopenRetired))
}

// ── POST /v1/subledger-control/runs ───────────────────────────────────────────────
//
// ACC-06 (Subledger Control): a genuine balance comparison between a
// subledger's own total and its GL control account — not an existence-count
// of open items, which is all this service's readiness checks ever were
// (see master-register-findings-2026-08-27.md's audit of this gap). The
// control account is never hardcoded or guessed: it is resolved fresh, on
// every run, from the caller-declared ACC-02 mapping key, so a re-mapped
// account is picked up automatically and a mapping that was never set
// fails loudly instead of reconciling against nothing.
//
// matchToleranceAmount absorbs float64 summation noise across many
// invoice/journal rows, same reasoning as LockPeriod's %.2f hash
// formatting: a one-cent rounding artefact is not a real discrepancy, and
// treating it as one would make every run an EXCEPTION.
const matchToleranceAmount = 0.01

func (h *Handler) RunSubledgerControl(w http.ResponseWriter, r *http.Request) {
	correlationID := r.Header.Get("X-Correlation-ID")
	if correlationID == "" {
		correlationID = uuid.NewString()
	}

	var req domain.RunSubledgerControlRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.LegalEntityID == "" || req.FiscalPeriod == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id and fiscal_period are required")
		return
	}
	if req.Subledger != "AP" && req.Subledger != "AR" && req.Subledger != "ASSETS" && req.Subledger != "DEPRECIATION_COMPLETENESS" && req.Subledger != "INVENTORY_QUANTITY" && req.Subledger != "INVENTORY_VALUE" && req.Subledger != "PROJECT_REVENUE" && req.Subledger != "STOCK_COUNT" {
		writeError(w, http.StatusBadRequest, "invalid_subledger", string(domain.ErrInvalidSubledger))
		return
	}
	if req.Subledger == "ASSETS" && req.BookID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", string(domain.ErrBookIDRequiredForAssets))
		return
	}
	// DEPRECIATION_COMPLETENESS and INVENTORY_QUANTITY are integrity
	// checks, not GL balance comparisons (see writeup below) — neither
	// ever resolves a control account or compiles a trial balance, so no
	// mapping key applies to either.
	engineCode, fromEngine, ok := engineProjectionRequested(w, req)
	if !ok {
		return
	}
	isCompletenessType := req.Subledger == "DEPRECIATION_COMPLETENESS" || req.Subledger == "INVENTORY_QUANTITY" || req.Subledger == "STOCK_COUNT"
	if !isCompletenessType && !fromEngine && req.ControlAccountMappingKey == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "control_account_mapping_key is required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionSubledgerControlRun); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	// Tracker ID-01 (A11): a retry with the same Idempotency-Key and request returns the run the first attempt recorded, before
	// anything is recomputed, so it neither appends a second run nor depends on the ledger/subledger services answering again.
	idemKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	idemFP := requestFingerprint(req)
	if prior, err := h.store.ReplayControlRun(r.Context(), idemKey, idemFP); err != nil {
		if !writeClaimErr(w, err) {
			h.log.Error("RunSubledgerControl: claim lookup failed", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		}
		return
	} else if prior != nil {
		writeCreateResult(w, true, prior)
		return
	}
	// Tracker PC-05a (ZS-FIN-CTO-002 D1/D2): AP and AR mirror the engine's run; ACC-06 measures nothing itself.
	if fromEngine {
		h.recordEngineProjection(w, r, idemKey, idemFP, correlationID, principalID, tenantID, engineCode, req)
		return
	}

	// Tracker PC-04 (A1): a control whose latest run broke is not run again on its own; the break must be resolved and the
	// control reperformed (POST /{id}/reperform). Checked before measuring so a refused start neither calls the subledger and
	// ledger services nor compiles a trial balance; the store checks again under the control's lock.
	if err := h.store.ControlStartBlocker(r.Context(), req.LegalEntityID, req.FiscalPeriod, req.Subledger, assetBook(req)); err != nil {
		if !h.writeControlGovernanceErr(w, err) {
			h.log.Error("RunSubledgerControl: start check failed", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		}
		return
	}
	controlAccountCode, subledgerTotal, glBalance, ok := h.measureControl(w, r, tenantID, principalID, req, "")
	if !ok {
		return
	}
	h.recordAndRespondControlRun(w, r, idemKey, idemFP, correlationID, principalID, tenantID, req, "", controlAccountCode, subledgerTotal, glBalance)
}

// measureControl takes one measurement of req's control: the subledger side, the ledger side and the control account
// compared. On failure it has written the response and ok is false. frozenCode, when set, is the control account to compare
// instead of resolving req's mapping key (a reperformance).
func (h *Handler) measureControl(w http.ResponseWriter, r *http.Request, tenantID, principalID string, req domain.RunSubledgerControlRequest, frozenCode string) (controlAccountCode string, subledgerTotal, glBalance float64, ok bool) {
	// DEPRECIATION_COMPLETENESS repurposes this run's own generic
	// "actual total vs expected total, MATCHED/EXCEPTION" shape for a
	// coverage check rather than a GL balance tie-out — the AST/INV/PRJ
	// domain spec's own §9 "Depreciation completeness" assertion has no
	// GL side at all (it is entirely subledger-internal: did every
	// eligible schedule actually get depreciated this period?).
	// subledger_total_amount holds the real, live COVERED count;
	// gl_control_balance_amount holds the real, live ELIGIBLE count —
	// neither is a GL balance, and control_account_code is a fixed
	// sentinel rather than a resolved account, stated honestly rather
	// than forcing a GL call this assertion has no use for.
	if req.Subledger == "DEPRECIATION_COMPLETENESS" {
		covered, eligible, err := h.clients.GetAssetDepreciationCompleteness(r.Context(), tenantID, req.LegalEntityID, req.FiscalPeriod)
		if err != nil {
			h.writeSubledgerControlErr(w, err, "asset-management-svc")
			return "", 0, 0, false
		}
		return "N/A (completeness check — no GL account)", float64(covered), float64(eligible), true
	}

	// INVENTORY_QUANTITY is the AST/INV/PRJ domain spec's own §9
	// "Inventory quantity" assertion: an integrity check (is any
	// item/location's own derived on-hand negative?), not a balance
	// comparison — same non-GL shape as DEPRECIATION_COMPLETENESS above.
	// subledger_total_amount holds the real, live count of negative
	// on-hand combinations found (the ACTUAL violation count);
	// gl_control_balance_amount is always 0 (the EXPECTED violation
	// count — this invariant should never be violated at all). A
	// non-zero actual count is therefore always an EXCEPTION by
	// construction, the same MATCHED/EXCEPTION threshold logic every
	// other subledger type already uses.
	if req.Subledger == "INVENTORY_QUANTITY" {
		negativeCount, err := h.clients.GetInventoryNegativeOnHandCount(r.Context(), tenantID, req.LegalEntityID)
		if err != nil {
			h.writeSubledgerControlErr(w, err, "inventory-management-svc")
			return "", 0, 0, false
		}
		return "N/A (integrity check — no GL account)", float64(negativeCount), 0, true
	}

	// STOCK_COUNT is the AST/INV/PRJ domain spec's own §9 "Stock count"
	// assertion — an integrity check (does any counted line carry a
	// real, observed variance that was never approved?), same non-GL
	// shape as INVENTORY_QUANTITY/DEPRECIATION_COMPLETENESS.
	if req.Subledger == "STOCK_COUNT" {
		unapprovedCount, err := h.clients.GetInventoryUnapprovedVarianceCount(r.Context(), tenantID, req.LegalEntityID, req.FiscalPeriod)
		if err != nil {
			h.writeSubledgerControlErr(w, err, "inventory-management-svc")
			return "", 0, 0, false
		}
		return "N/A (integrity check — no GL account)", float64(unapprovedCount), 0, true
	}

	// A reperformance measures the control account its prior run measured (frozenCode), so a mapping changed since then
	// cannot make the reperformance compare a different account and call that the same control.
	controlAccountCode, err := frozenCode, error(nil)
	if controlAccountCode == "" {
		controlAccountCode, err = h.clients.GetControlAccountCode(r.Context(), tenantID, req.ControlAccountMappingKey)
		if err != nil {
			h.writeSubledgerControlErr(w, err, "general-ledger-svc")
			return "", 0, 0, false
		}
	}

	switch req.Subledger {
	case "AP":
		subledgerTotal, err = h.clients.GetAPSubledgerTotal(r.Context(), tenantID, req.LegalEntityID)
		if err != nil {
			h.writeSubledgerControlErr(w, err, "accounts-payable-svc")
			return "", 0, 0, false
		}
	case "AR":
		subledgerTotal, err = h.clients.GetARSubledgerTotal(r.Context(), tenantID, req.LegalEntityID)
		if err != nil {
			h.writeSubledgerControlErr(w, err, "accounts-receivable-svc")
			return "", 0, 0, false
		}
	case "ASSETS":
		subledgerTotal, err = h.clients.GetAssetNetBookValueTotal(r.Context(), tenantID, req.LegalEntityID, req.BookID)
		if err != nil {
			h.writeSubledgerControlErr(w, err, "asset-management-svc")
			return "", 0, 0, false
		}
	case "INVENTORY_VALUE":
		subledgerTotal, err = h.clients.GetInventoryValueTotal(r.Context(), tenantID, req.LegalEntityID)
		if err != nil {
			h.writeSubledgerControlErr(w, err, "inventory-management-svc")
			return "", 0, 0, false
		}
	case "PROJECT_REVENUE":
		subledgerTotal, err = h.clients.GetProjectPostedRevenueTotal(r.Context(), tenantID, req.LegalEntityID, req.FiscalPeriod)
		if err != nil {
			h.writeSubledgerControlErr(w, err, "project-accounting-svc")
			return "", 0, 0, false
		}
	}

	balances, err := h.clients.CompileTrialBalance(r.Context(), tenantID, req.LegalEntityID, req.FiscalPeriod, principalID)
	if err != nil {
		h.writeSubledgerControlErr(w, err, "general-ledger-svc")
		return "", 0, 0, false
	}
	glBalance, found := balances[controlAccountCode]
	if !found {
		writeError(w, http.StatusUnprocessableEntity, "control_account_balance_not_found", string(domain.ErrControlAccountBalanceNotFound))
		return "", 0, 0, false
	}

	return controlAccountCode, subledgerTotal, glBalance, true
}

// recordAndRespondControlRun is the shared tail every subledger type
// reaches: diff, threshold, persist (append-only evidence), publish an
// exception if one occurred, respond. Factored out once
// DEPRECIATION_COMPLETENESS needed to reach this same tail without the
// GL-comparison steps above it. priorID, when set, records the run as
// that run's reperformance (tracker PC-04).
func (h *Handler) recordAndRespondControlRun(w http.ResponseWriter, r *http.Request, idemKey, idemFP, correlationID, principalID, tenantID string, req domain.RunSubledgerControlRequest, priorID, controlAccountCode string, subledgerTotal, glBalance float64) {
	difference := subledgerTotal - glBalance
	status := "MATCHED"
	if difference > matchToleranceAmount || difference < -matchToleranceAmount {
		status = "EXCEPTION"
	}

	run := &domain.SubledgerControlRun{
		ControlRunID:           uuid.NewString(),
		TenantID:               tenantID,
		LegalEntityID:          req.LegalEntityID,
		FiscalPeriod:           req.FiscalPeriod,
		Subledger:              req.Subledger,
		BookID:                 assetBook(req),
		ControlAccountCode:     controlAccountCode,
		SubledgerTotalAmount:   subledgerTotal,
		GLControlBalanceAmount: glBalance,
		DifferenceAmount:       difference,
		Status:                 status,
		RunAt:                  time.Now().UTC(),
		RunByPrincipalID:       principalID,
		// Tracker PC-05 D3: every measurement above reads live totals or counts, never an asserted cut-off population.
		PopulationAssertion: domain.PopulationNotAsserted,
	}

	var replay bool
	var err error
	if priorID == "" {
		replay, err = h.store.CreateControlRunClaimed(r.Context(), run, correlationID, principalID, idemKey, idemFP)
	} else {
		replay, err = h.store.ReperformControlRunClaimed(r.Context(), priorID, run, correlationID, principalID, idemKey, idemFP)
	}
	if err != nil {
		if writeClaimErr(w, err) || h.writeControlGovernanceErr(w, err) {
			return
		}
		h.log.Error("failed to record subledger control run", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}

	writeCreateResult(w, replay, run)
}

// ── POST /v1/subledger-control/runs/{id}/reperform ───────────────────────────────

// ReperformControl is ACC-06's ReperformControl command (tracker PC-04, SPEC_DEVIATIONS A1/B40): it measures run {id}'s control
// again and records the result as {id}'s reperformance, the only way past a break once it is resolved. {id} must be its control's
// latest run, not certified, not already reperformed, and its exception, if it broke, RESOLVED. The new run measures the same
// control account {id} measured. Idempotency-Key is required: a retry returns the first reperformance (200) instead of a second.
func (h *Handler) ReperformControl(w http.ResponseWriter, r *http.Request) {
	correlationID := r.Header.Get("X-Correlation-ID")
	if correlationID == "" {
		correlationID = uuid.NewString()
	}
	priorID := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	prior, err := h.store.GetControlRun(r.Context(), priorID)
	if err != nil {
		if !h.writeControlGovernanceErr(w, err) {
			h.log.Error("ReperformControl: store unavailable", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		}
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, prior.LegalEntityID, actionSubledgerControlRun); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	// Tracker PC-05a: the engine reperforms its own runs (the store refuses it too).
	if prior.Engine != nil {
		h.writeControlGovernanceErr(w, domain.ErrControlEngineOwnsLifecycle)
		return
	}
	idemKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	idemFP := requestFingerprint(struct {
		Command      string `json:"command"`
		ControlRunID string `json:"control_run_id"`
	}{"ReperformControl", priorID})
	if first, err := h.store.ReplayControlReperformance(r.Context(), idemKey, idemFP); err != nil {
		if !writeClaimErr(w, err) {
			h.log.Error("ReperformControl: claim lookup failed", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		}
		return
	} else if first != nil {
		writeCreateResult(w, true, first)
		return
	}
	if err := h.store.ControlReperformBlocker(r.Context(), priorID); err != nil {
		if !h.writeControlGovernanceErr(w, err) {
			h.log.Error("ReperformControl: reperform check failed", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		}
		return
	}
	req := domain.RunSubledgerControlRequest{
		LegalEntityID: prior.LegalEntityID,
		FiscalPeriod:  prior.FiscalPeriod,
		Subledger:     prior.Subledger,
		BookID:        prior.BookID,
	}
	controlAccountCode, subledgerTotal, glBalance, ok := h.measureControl(w, r, tenantID, principalID, req, prior.ControlAccountCode)
	if !ok {
		return
	}
	h.recordAndRespondControlRun(w, r, idemKey, idemFP, correlationID, principalID, tenantID, req, priorID, controlAccountCode, subledgerTotal, glBalance)
}

// ── GET /v1/subledger-control/runs ────────────────────────────────────────────────

func (h *Handler) ListSubledgerControlRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	legalEntityID := q.Get("legal_entity_id")
	fiscalPeriod := q.Get("fiscal_period")
	if legalEntityID == "" || fiscalPeriod == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id and fiscal_period are required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionSubledgerControlView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	list, err := h.store.ListControlRuns(r.Context(), legalEntityID, fiscalPeriod)
	if err != nil {
		h.log.Error("ListSubledgerControlRuns: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if list == nil {
		list = []domain.SubledgerControlRun{}
	}
	writeJSON(w, http.StatusOK, list)
}

// ── ACC-06 governance (migration 000025) ────────────────────────────────────

func (h *Handler) writeControlGovernanceErr(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, domain.ErrNoControlRunForScope):
		writeError(w, http.StatusNotFound, "control_run_not_found", "")
	case errors.Is(err, domain.ErrControlExceptionNotFound):
		writeError(w, http.StatusNotFound, "control_exception_not_found", "")
	case errors.Is(err, domain.ErrControlExceptionNotOpenOrAssigned):
		writeError(w, http.StatusConflict, "control_exception_not_open_or_assigned", err.Error())
	case errors.Is(err, domain.ErrControlHasUnresolvedException):
		writeError(w, http.StatusUnprocessableEntity, "control_has_unresolved_exception", err.Error())
	case errors.Is(err, domain.ErrControlSelfCertification):
		writeError(w, http.StatusForbidden, "control_self_certification", err.Error())
	case errors.Is(err, domain.ErrControlAlreadyCertified):
		writeError(w, http.StatusConflict, "control_already_certified", err.Error())
	case errors.Is(err, domain.ErrControlExceptionNotCertifiable):
		writeError(w, http.StatusConflict, "exception_requires_reperformance", err.Error())
	case errors.Is(err, domain.ErrControlRequiresReperformance):
		writeError(w, http.StatusConflict, "control_requires_reperformance", err.Error())
	case errors.Is(err, domain.ErrControlAlreadyReperformed):
		writeError(w, http.StatusConflict, "control_already_reperformed", err.Error())
	case errors.Is(err, domain.ErrControlRunNotLatest):
		writeError(w, http.StatusConflict, "control_run_not_latest", err.Error())
	case errors.Is(err, domain.ErrControlPopulationNotAsserted):
		writeError(w, http.StatusConflict, "population_not_asserted", err.Error())
	case errors.Is(err, domain.ErrControlEngineOwnsLifecycle):
		writeError(w, http.StatusConflict, "engine_owns_control_lifecycle", err.Error())
	default:
		return false
	}
	return true
}

// GetControlRun answers ACC-06's own GetControlRun query.
func (h *Handler) GetControlRun(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	run, err := h.store.GetControlRun(r.Context(), id)
	if err != nil {
		if h.writeControlGovernanceErr(w, err) {
			return
		}
		h.log.Error("GetControlRun: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionSubledgerControlView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

// GetControlException answers a single exception's own resolution-workflow
// state.
func (h *Handler) GetControlException(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	exc, err := h.store.GetControlException(r.Context(), id)
	if err != nil {
		if h.writeControlGovernanceErr(w, err) {
			return
		}
		h.log.Error("GetControlException: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, exc.LegalEntityID, actionSubledgerControlView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, exc)
}

// ListOpenExceptions answers ACC-06's own ListOpenExceptions query: every
// outstanding (OPEN or ASSIGNED) exception for a legal entity.
func (h *Handler) ListOpenExceptions(w http.ResponseWriter, r *http.Request) {
	legalEntityID := r.URL.Query().Get("legal_entity_id")
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionSubledgerControlView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	list, err := h.store.ListOpenExceptions(r.Context(), legalEntityID)
	if err != nil {
		h.log.Error("ListOpenExceptions: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if list == nil {
		list = []domain.ControlException{}
	}
	writeJSON(w, http.StatusOK, list)
}

// GetCloseBlockingControls answers ACC-06's own GetCloseBlockingControls
// query: every required SUBLEDGER_CONTROL (the AR/AP baseline plus the
// entity's checklist-added controls) whose latest run is currently blocking.
//
// It deliberately reuses controlFindings, the same classification the close
// readiness check runs (requiredControlIssues is now a thin formatter over
// it), so this read can never disagree with what actually blocks a close.
// legal_entity_id is mandatory; fiscal_period is optional. With a period, the
// latest run is that period's and the reopen-reperformance rule applies; with
// no period, the latest run for the control across all periods is used.
func (h *Handler) GetCloseBlockingControls(w http.ResponseWriter, r *http.Request) {
	legalEntityID := strings.TrimSpace(r.URL.Query().Get("legal_entity_id"))
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id is required")
		return
	}
	fiscalPeriod := strings.TrimSpace(r.URL.Query().Get("fiscal_period"))
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionSubledgerControlView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	checklist, err := h.store.ListCloseRequirements(r.Context(), legalEntityID)
	if err != nil {
		h.writeStoreErr(w, err, "requirement_not_found")
		return
	}

	var notBefore *time.Time
	if fiscalPeriod != "" {
		fp, err := h.store.GetFiscalPeriodByName(r.Context(), legalEntityID, fiscalPeriod)
		if err != nil {
			h.writeStoreErr(w, err, "period_not_found")
			return
		}
		if fp.CloseStatus == domain.PeriodAuthorizedReopen {
			notBefore = fp.ReopenedAt
		}
	}

	required := requiredControls(checklist)
	runs := make([]domain.SubledgerControlRun, 0, len(required))
	for _, key := range required {
		run, err := h.store.GetLatestControlRun(r.Context(), legalEntityID, fiscalPeriod, key.Subledger, key.BookID)
		if errors.Is(err, domain.ErrNoControlRunForScope) {
			continue
		}
		if err != nil {
			h.log.Error("GetCloseBlockingControls: store unavailable", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
			return
		}
		runs = append(runs, *run)
	}

	requirementByKey := map[controlKey]domain.CloseRequirement{}
	for _, cr := range checklist {
		if cr.Kind == domain.CloseRequirementSubledgerControl {
			requirementByKey[controlKey{Subledger: cr.Subledger, BookID: cr.BookID}] = cr
		}
	}
	baseline := map[string]bool{}
	for _, ledger := range domain.BaselineSubledgerControls {
		baseline[ledger] = true
	}

	out := []domain.CloseBlockingControl{}
	for _, finding := range controlFindings(required, runs, fiscalPeriod, notBefore) {
		if finding.Kind == controlFindingMatched {
			// Tracker PC-05a: a control mirroring an engine run blocks unless the engine confirms it now.
			if finding.Run.Engine == nil {
				continue
			}
			issue, _ := h.engineRelianceIssue(r.Context(), svcmiddleware.TenantFromContext(r.Context()), principalID, *finding.Run)
			if issue == "" {
				continue
			}
			finding.Issue = issue
			out = append(out, domain.CloseBlockingControl{LegalEntityID: legalEntityID, Subledger: finding.Key.Subledger, BookID: finding.Key.BookID,
				Baseline: baseline[finding.Key.Subledger] && requirementByKey[finding.Key].RequirementID == "", RequirementID: requirementByKey[finding.Key].RequirementID,
				Issue: issue, LatestRun: finding.Run, BlockingReason: domain.CloseBlockingReasonEngineNotReliable})
			continue
		}
		item := domain.CloseBlockingControl{
			LegalEntityID: legalEntityID,
			Subledger:     finding.Key.Subledger,
			BookID:        finding.Key.BookID,
			Baseline:      baseline[finding.Key.Subledger],
			Issue:         finding.Issue,
			LatestRun:     finding.Run,
		}
		if cr, ok := requirementByKey[finding.Key]; ok {
			item.RequirementID = cr.RequirementID
			item.Baseline = false
		}
		switch finding.Kind {
		case controlFindingMissing:
			item.BlockingReason = domain.CloseBlockingReasonNoRun
		case controlFindingStale:
			item.BlockingReason = domain.CloseBlockingReasonNotReperformed
		case controlFindingNotAsserted:
			item.BlockingReason = domain.CloseBlockingReasonPopulationNotAsserted
		case controlFindingException:
			exc, err := h.store.GetControlExceptionByRun(r.Context(), finding.Run.ControlRunID)
			if err != nil && !errors.Is(err, domain.ErrControlExceptionNotFound) {
				h.log.Error("GetCloseBlockingControls: store unavailable", zap.Error(err))
				writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
				return
			}
			// Only an unresolved exception is still blocking; a RESOLVED
			// one has a recorded owner and approval, which is the point of
			// the governance layer.
			if exc != nil && exc.Status == domain.ControlExceptionStatusResolved {
				continue
			}
			item.BlockingReason = domain.CloseBlockingReasonUnresolvedException
			item.ControlException = exc
		}
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, out)
}

// ExplainVariance answers ACC-06's own ExplainVariance query: the run and its
// arithmetic, plus the exception's full resolution trail when the run landed
// EXCEPTION. It is an assembly of GetControlRun and GetControlExceptionByRun,
// not a second calculation — the numbers come from the immutable run.
func (h *Handler) ExplainVariance(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	run, err := h.store.GetControlRun(r.Context(), id)
	if err != nil {
		if h.writeControlGovernanceErr(w, err) {
			return
		}
		h.log.Error("ExplainVariance: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionSubledgerControlView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	explanation := domain.VarianceExplanation{
		ControlRun: run,
		DifferenceBreakdown: domain.VarianceBreakdown{
			SubledgerTotalAmount:   run.SubledgerTotalAmount,
			GLControlBalanceAmount: run.GLControlBalanceAmount,
			DifferenceAmount:       run.DifferenceAmount,
			ToleranceAmount:        matchToleranceAmount,
			WithinTolerance:        run.DifferenceAmount <= matchToleranceAmount && run.DifferenceAmount >= -matchToleranceAmount,
		},
	}
	exc, err := h.store.GetControlExceptionByRun(r.Context(), run.ControlRunID)
	if err != nil && !errors.Is(err, domain.ErrControlExceptionNotFound) {
		h.log.Error("ExplainVariance: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	explanation.ControlException = exc
	writeJSON(w, http.StatusOK, explanation)
}

// AssignException gives an EXCEPTION run's resolution workflow a real
// owner — ACC-06's own "no resolution, owner or approval is recorded" gap.
func (h *Handler) AssignException(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req domain.AssignExceptionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.AssignedToPrincipalID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "assigned_to_principal_id is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	exc, err := h.store.GetControlException(r.Context(), id)
	if err != nil {
		if h.writeControlGovernanceErr(w, err) {
			return
		}
		h.log.Error("AssignException: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, exc.LegalEntityID, actionSubledgerControlResolve); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	updated, err := h.store.AssignException(r.Context(), id, req.AssignedToPrincipalID, principalID, r.Header.Get("X-Correlation-ID"))
	if err != nil {
		if h.writeControlGovernanceErr(w, err) {
			return
		}
		h.log.Error("AssignException: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// RecordResolution advances an exception to RESOLVED with a mandatory
// resolution note — the real evidence ACC-06 requires instead of "resolved
// by re-running until it matches."
func (h *Handler) RecordResolution(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req domain.RecordResolutionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.ResolutionNote) == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", string(domain.ErrResolutionNoteRequired))
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	exc, err := h.store.GetControlException(r.Context(), id)
	if err != nil {
		if h.writeControlGovernanceErr(w, err) {
			return
		}
		h.log.Error("RecordResolution: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, exc.LegalEntityID, actionSubledgerControlResolve); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	updated, err := h.store.RecordResolution(r.Context(), id, strings.TrimSpace(req.ResolutionNote), principalID, r.Header.Get("X-Correlation-ID"))
	if err != nil {
		if h.writeControlGovernanceErr(w, err) {
			return
		}
		h.log.Error("RecordResolution: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// certifyOrReject is CertifyControl and RejectControl's shared
// implementation: both advance ONE specific run (named by the URL's {id},
// not resolved from a scope) to CERTIFIED or FAILED.
func (h *Handler) certifyOrReject(w http.ResponseWriter, r *http.Request, controlRunID, note, certificationStatus string) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	run, err := h.store.GetControlRun(r.Context(), controlRunID)
	if err != nil {
		if h.writeControlGovernanceErr(w, err) {
			return
		}
		h.log.Error("certifyOrReject: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionSubledgerControlCertify); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	// Tracker PC-05a: an engine-mirrored run is certified or rejected in the engine (the store refuses it too).
	if run.Engine != nil {
		h.writeControlGovernanceErr(w, domain.ErrControlEngineOwnsLifecycle)
		return
	}
	updated, err := h.store.CertifyControlRun(r.Context(), controlRunID, certificationStatus, note, principalID, principalID, r.Header.Get("X-Correlation-ID"))
	if err != nil {
		if h.writeControlGovernanceErr(w, err) {
			return
		}
		h.log.Error("certifyOrReject: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// CertifyControl is ACC-06's own CertifyControl command: it requires no
// OPEN/ASSIGNED exception on this run (negative path "Certify with
// unresolved material break") and maker-checker (the certifier must differ
// from who ran it, and from who resolved its exception).
func (h *Handler) CertifyControl(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req domain.CertifyControlRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	h.certifyOrReject(w, r, id, req.Note, domain.ControlCertificationCertified)
}

// RejectControl is ACC-06's own RejectControl command — the state model's
// other terminal outcome ("...or Failed"): an explicit acknowledgment the
// control did not pass this period, with a reason, rather than silence.
func (h *Handler) RejectControl(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req domain.RejectControlRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "reason is required")
		return
	}
	h.certifyOrReject(w, r, id, req.Reason, domain.ControlCertificationFailed)
}

// writeSubledgerControlErr maps an upstream dependency failure encountered
// while running ACC-06 to the status it actually means — a mapping that was
// never set is the caller's setup being wrong (422), a truncated page or a
// dependency outage is 503, neither of which should be conflated with each
// other or logged as if they were the same fault.
func (h *Handler) writeSubledgerControlErr(w http.ResponseWriter, err error, dependency string) {
	if errors.Is(err, domain.ErrControlAccountMappingNotFound) {
		writeError(w, http.StatusUnprocessableEntity, "control_account_mapping_not_found", string(domain.ErrControlAccountMappingNotFound))
		return
	}
	if errors.Is(err, domain.ErrSubledgerPageTruncated) {
		writeError(w, http.StatusServiceUnavailable, "subledger_page_truncated", string(domain.ErrSubledgerPageTruncated))
		return
	}
	if errors.Is(err, domain.ErrLedgerPageTruncated) {
		writeError(w, http.StatusServiceUnavailable, "ledger_page_truncated", string(domain.ErrLedgerPageTruncated))
		return
	}
	h.log.Error("subledger control run: dependency unavailable", zap.String("dependency", dependency), zap.Error(err))
	writeError(w, http.StatusServiceUnavailable, "dependency_unavailable", dependency+": "+err.Error())
}

// ── ACC-07 (Accruals) ──────────────────────────────────────────────────────────────
//
// "owns AccrualSchedule, basis/evidence, recognition instances and reversal
// plan. Must never own: Direct ledger writes" — recognition always posts
// through general-ledger-svc's own journal lifecycle (see
// PostAccrualRecognitionJournal), never a table this service writes to
// itself.
//
// periodMonthLayout/periodIndex/periodAt implement the schedule's period
// arithmetic against this platform's monthly fiscal_period convention
// ("YYYY-MM", the same format FiscalPeriod.PeriodName already uses).
const periodMonthLayout = "2006-01"

// requireCurrencyCode refuses a create that does not name the currency its
// journals will be booked in. ACC-03 makes currency a caller-supplied journal
// input and general-ledger-svc refuses a journal without one (A13).
func requireCurrencyCode(w http.ResponseWriter, code string) bool {
	if code == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "currency_code is required")
		return false
	}
	if !domain.ValidCurrencyCode(code) {
		writeError(w, http.StatusBadRequest, "invalid_currency_code", string(domain.ErrInvalidCurrencyCode))
		return false
	}
	return true
}

// glJournalMeta is the ACC-03 context for a journal posted into fiscalPeriod:
// general-ledger-svc refuses a journal without journal_type, transaction and
// posting dates, and currency (A13). Every journal this service posts is a
// period-end consequence (recognition, allocation, revaluation, opening
// balance), so both dates are the period's last day: the registered period's
// period_end when fp is known, else the last day of a YYYY-MM name. A period
// that is neither is refused, never guessed. A record written before
// migration 000022 has no currency and cannot post until one is set.
func glJournalMeta(fp *domain.FiscalPeriod, fiscalPeriod, currencyCode, journalType, journalPurpose string) (domain.GLJournalMeta, error) {
	if currencyCode == "" {
		return domain.GLJournalMeta{}, domain.ErrCurrencyCodeMissing
	}
	var end time.Time
	if fp != nil {
		e := fp.PeriodEnd.UTC()
		end = time.Date(e.Year(), e.Month(), e.Day(), 0, 0, 0, 0, time.UTC)
	} else {
		start, err := time.Parse(periodMonthLayout, fiscalPeriod)
		if err != nil {
			return domain.GLJournalMeta{}, domain.ErrPostingDateUnresolvable
		}
		end = start.AddDate(0, 1, -1)
	}
	return domain.GLJournalMeta{JournalType: journalType, JournalPurpose: journalPurpose, TransactionDate: end, PostingDate: end, CurrencyCode: currencyCode}, nil
}

// closeJournalMeta is glJournalMeta plus the ACC-14 context for one of the
// designated close journals. The designation is always carried so GL can
// persist it as the journal-level fact CLOSE_REVIEW checks. During SOFT_CLOSE
// this helper also satisfies GL's separate soft-close override mechanism with
// a non-empty reason; it does not treat the designation as an override.
// CLOSE_REVIEW needs no override — GL admits the journal on its designation
// and its own GL_CLOSE_REVIEW_POSTING authorization check. A hard-closed
// period never reaches this helper: CloseJournalsAllowed has already refused
// it in the calling handler.
func closeJournalMeta(fp *domain.FiscalPeriod, fiscalPeriod, currencyCode, journalType, journalPurpose, designation string) (domain.GLJournalMeta, error) {
	meta, err := glJournalMeta(fp, fiscalPeriod, currencyCode, journalType, journalPurpose)
	if err != nil {
		return meta, err
	}
	meta.CloseJournalDesignation = designation
	if fp != nil && fp.PostingPolicy(time.Now().UTC()) == domain.PostingRestricted {
		meta.OverrideSoftClose = true
		meta.SoftCloseOverrideReason = fmt.Sprintf(
			"designated close journal %s for fiscal period %s", designation, fiscalPeriod)
	}
	return meta, nil
}

// loadGLJournalMeta is glJournalMeta for a path that has not already read
// the period from the register.
func (h *Handler) loadGLJournalMeta(ctx context.Context, legalEntityID, fiscalPeriod, currencyCode, journalType, journalPurpose string) (domain.GLJournalMeta, error) {
	if currencyCode == "" {
		return domain.GLJournalMeta{}, domain.ErrCurrencyCodeMissing
	}
	fp, err := h.store.GetFiscalPeriodByName(ctx, legalEntityID, fiscalPeriod)
	if err != nil && !errors.Is(err, domain.ErrFiscalPeriodNotFound) {
		return domain.GLJournalMeta{}, err
	}
	return glJournalMeta(fp, fiscalPeriod, currencyCode, journalType, journalPurpose)
}

// writeJournalMetaErr renders a glJournalMeta refusal. Both are the record's
// own state, not a GL outage, so neither is a 503.
func (h *Handler) writeJournalMetaErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrCurrencyCodeMissing):
		writeError(w, http.StatusUnprocessableEntity, "currency_code_missing", err.Error())
	case errors.Is(err, domain.ErrPostingDateUnresolvable):
		writeError(w, http.StatusUnprocessableEntity, "posting_date_unresolvable", err.Error())
	default:
		h.log.Error("failed to read the fiscal period for a journal's posting date", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
	}
}

// periodIndex returns how many months target is after start (0 for start
// itself). A negative or unparseable result is out of range.
func periodIndex(start, target string) (int, error) {
	s, err := time.Parse(periodMonthLayout, start)
	if err != nil {
		return 0, err
	}
	t, err := time.Parse(periodMonthLayout, target)
	if err != nil {
		return 0, err
	}
	months := (t.Year()-s.Year())*12 + int(t.Month()) - int(s.Month())
	return months, nil
}

func (h *Handler) CreateAccrual(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateAccrualRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.LegalEntityID == "" || req.Description == "" || req.PolicyVersion == "" ||
		req.StartFiscalPeriod == "" || req.DebitAccountCode == "" || req.CreditAccountCode == "" {
		writeError(w, http.StatusBadRequest, "missing_fields",
			"legal_entity_id, description, policy_version, start_fiscal_period, debit_account_code and credit_account_code are required")
		return
	}
	if !requireCurrencyCode(w, req.CurrencyCode) {
		return
	}
	if req.TotalAmount <= 0 || req.PeriodCount < 1 {
		writeError(w, http.StatusBadRequest, "invalid_amount", string(domain.ErrInvalidAccrualAmount))
		return
	}
	if _, err := time.Parse(periodMonthLayout, req.StartFiscalPeriod); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_field", "start_fiscal_period must be YYYY-MM")
		return
	}

	idempotencyKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionAccrualCreate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	sch := &domain.AccrualSchedule{
		ScheduleID:           uuid.NewString(),
		TenantID:             tenantID,
		LegalEntityID:        req.LegalEntityID,
		Description:          req.Description,
		PolicyVersion:        req.PolicyVersion,
		TotalAmount:          req.TotalAmount,
		StartFiscalPeriod:    req.StartFiscalPeriod,
		PeriodCount:          req.PeriodCount,
		DebitAccountCode:     req.DebitAccountCode,
		CreditAccountCode:    req.CreditAccountCode,
		CurrencyCode:         req.CurrencyCode,
		Status:               domain.AccrualStatusDraft,
		CreatedAt:            time.Now().UTC(),
		CreatedByPrincipalID: principalID,
	}
	replay, err := h.store.CreateAccrualSchedule(correlated(r, ""), sch, idempotencyKey, requestFingerprint(req))
	if err != nil {
		if writeClaimErr(w, err) {
			return
		}
		h.log.Error("failed to create accrual schedule", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	writeCreateResult(w, replay, sch)
}

func (h *Handler) GetAccrual(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	sch, err := h.store.GetAccrualSchedule(r.Context(), id)
	if err != nil {
		h.writeAccrualStoreErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, sch.LegalEntityID, actionAccrualView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sch)
}

func (h *Handler) ListAccruals(w http.ResponseWriter, r *http.Request) {
	legalEntityID := r.URL.Query().Get("legal_entity_id")
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionAccrualView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	list, err := h.store.ListAccrualSchedules(r.Context(), legalEntityID)
	if err != nil {
		h.log.Error("ListAccruals: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if list == nil {
		list = []domain.AccrualSchedule{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *Handler) SubmitAccrual(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	idempotencyKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	sch, err := h.store.GetAccrualSchedule(r.Context(), id)
	if err != nil {
		h.writeAccrualStoreErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, sch.LegalEntityID, actionAccrualCreate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	now := time.Now().UTC()
	requestHash := requestFingerprint(struct{ ScheduleID string }{id})
	if _, err := h.store.SubmitAccrualSchedule(r.Context(), sch, principalID, idempotencyKey, requestHash, now); err != nil {
		h.writeAccrualStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sch)
}

// ApproveAccrual is deliberately its own action (actionAccrualApprove) and
// its own endpoint. A separate permission is not segregation of duties on its
// own — one principal can hold both grants — so the approver must also be
// neither the schedule's creator nor its submitter (ACC-07: "Requester/
// preparer separation"). Checked here for a clear answer; migration 000021's
// sod_accrual_approver_independent makes the row refuse it too.
func (h *Handler) ApproveAccrual(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	idempotencyKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	sch, err := h.store.GetAccrualSchedule(r.Context(), id)
	if err != nil {
		h.writeAccrualStoreErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, sch.LegalEntityID, actionAccrualApprove); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if sch.CreatedByPrincipalID == principalID || derefString(sch.SubmittedByPrincipalID) == principalID {
		writeSelfApproval(w)
		return
	}
	now := time.Now().UTC()
	requestHash := requestFingerprint(struct{ ScheduleID string }{id})
	if _, err := h.store.ApproveAccrualSchedule(correlated(r, ""), sch, principalID, idempotencyKey, requestHash, now); err != nil {
		h.writeAccrualStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sch)
}

func (h *Handler) CancelFutureAccrual(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	idempotencyKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	sch, err := h.store.GetAccrualSchedule(r.Context(), id)
	if err != nil {
		h.writeAccrualStoreErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, sch.LegalEntityID, actionAccrualCancel); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	// The COMPLETED/CANCELLED refusal is enforced by the store's own fixed
	// guard now, not here: sch.Status is this GET's snapshot, so checking it
	// here would reject a legitimate replay of an already-cancelled schedule
	// (its status having since become CANCELLED) before the Idempotency-Key
	// claim lookup ever runs.
	now := time.Now().UTC()
	requestHash := requestFingerprint(struct{ ScheduleID string }{id})
	if _, err := h.store.CancelAccrualSchedule(withIfMatch(r), sch, principalID, idempotencyKey, requestHash, now); err != nil {
		h.writeAccrualStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sch)
}

// RunAccrualRecognition posts one period's recognition journal through
// general-ledger-svc and records the permanent evidence row. Idempotent on
// replay (PostAccrualRecognitionJournal's correlation_id and
// CreateRecognitionInstance's UNIQUE constraint both key on
// schedule_id+fiscal_period), and refuses a period this service's own
// fiscal_periods register shows as LOCKED — the spec's own negative-path
// requirement that a hard-closed period reject an accrual posting.
func (h *Handler) RunAccrualRecognition(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req domain.RunAccrualRecognitionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.FiscalPeriod == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "fiscal_period is required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	sch, err := h.store.GetAccrualSchedule(r.Context(), id)
	if err != nil {
		h.writeAccrualStoreErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, sch.LegalEntityID, actionAccrualRecognize); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if sch.Status != domain.AccrualStatusApproved && sch.Status != domain.AccrualStatusActive {
		writeError(w, http.StatusUnprocessableEntity, "invalid_transition", string(domain.ErrInvalidAccrualTransition))
		return
	}

	index, err := periodIndex(sch.StartFiscalPeriod, req.FiscalPeriod)
	if err != nil || index < 0 || index >= sch.PeriodCount {
		writeError(w, http.StatusUnprocessableEntity, "period_out_of_range", string(domain.ErrRecognitionPeriodOutOfRange))
		return
	}
	// Not while an amendment awaits a decision, nor after a period was recognized under replaced terms (tracker PC-06).
	if err := h.store.ScheduleRecognitionBlocker(r.Context(), domain.ScheduleKindAccrual, id, req.FiscalPeriod); err != nil {
		h.writeScheduleAmendmentErr(w, err, h.writeAccrualStoreErr)
		return
	}

	// A period nobody registered with financial-close-svc is treated as
	// OPEN — same doctrine as GetPeriodStatus, since this service does not
	// own the calendar. Only a period explicitly recorded LOCKED blocks
	// the posting.
	fp, err := h.store.GetFiscalPeriodByName(r.Context(), sch.LegalEntityID, req.FiscalPeriod)
	if err != nil && !errors.Is(err, domain.ErrFiscalPeriodNotFound) {
		h.log.Error("RunAccrualRecognition: failed to check period status", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	// Accrual recognition is a designated close journal: allowed through soft
	// close and close review, refused once hard closed.
	if fp != nil && !fp.CloseJournalsAllowed(time.Now().UTC()) {
		writeError(w, http.StatusUnprocessableEntity, "period_locked", string(domain.ErrRecognitionPeriodLocked))
		return
	}
	meta, err := closeJournalMeta(fp, req.FiscalPeriod, sch.CurrencyCode, domain.GLJournalTypeAccrual,
		domain.GLJournalPurposeAccrual, domain.GLCloseJournalAccrualRecognition)
	if err != nil {
		h.writeJournalMetaErr(w, err)
		return
	}

	amount, completeAt, err := h.recognitionAmount(r.Context(), domain.ScheduleKindAccrual, id, sch.ScheduleVersion, sch.PeriodCount,
		req.FiscalPeriod, func() float64 { return recognitionAmountFor(sch, index) }, h.recordedAccrualAmount(r.Context(), id, req.FiscalPeriod))
	if err != nil {
		h.writeRecognitionAmountErr(w, err, string(domain.ErrRecognitionPeriodOutOfRange))
		return
	}
	correlationID := sch.ScheduleID + ":" + req.FiscalPeriod
	description := sch.Description + " — recognition " + req.FiscalPeriod

	journalID, err := h.clients.PostAccrualRecognitionJournal(r.Context(), tenantID, sch.LegalEntityID, req.FiscalPeriod,
		correlationID, principalID, description, sch.DebitAccountCode, sch.CreditAccountCode, amount, meta)
	if err != nil {
		h.log.Error("RunAccrualRecognition: journal posting failed", zap.String("schedule_id", id), zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "journal_posting_failed", err.Error())
		return
	}

	inst := &domain.RecognitionInstance{
		RecognitionInstanceID:   uuid.NewString(),
		ScheduleID:              id,
		FiscalPeriod:            req.FiscalPeriod,
		RecognizedAmount:        amount,
		JournalID:               journalID,
		RecognizedAt:            time.Now().UTC(),
		RecognizedByPrincipalID: principalID,
		ScheduleVersion:         sch.ScheduleVersion,
	}
	created, err := h.store.CreateRecognitionInstance(correlated(r, correlationID), inst)
	if err != nil {
		h.log.Error("accrual recognized on the ledger but the evidence row could not be recorded",
			zap.String("schedule_id", id), zap.String("journal_id", journalID), zap.Error(err))
		writeError(w, http.StatusInternalServerError, "recognition_not_recorded",
			"the recognition journal IS posted to general-ledger-svc ("+journalID+"), but its evidence row was not persisted.")
		return
	}

	h.recordLineageEdge(r.Context(), sch.LegalEntityID, "accrual_recognition", inst.RecognitionInstanceID, "journal", journalID)

	if err := h.store.ActivateAccrualSchedule(r.Context(), id); err != nil {
		h.log.Error("failed to activate accrual schedule after first recognition", zap.String("schedule_id", id), zap.Error(err))
	}
	if all, err := h.store.ListRecognitionInstances(r.Context(), id); err == nil && len(all) >= completeAt {
		if err := h.store.CompleteAccrualSchedule(r.Context(), id); err != nil {
			h.log.Error("failed to mark accrual schedule COMPLETED", zap.String("schedule_id", id), zap.Error(err))
		}
	}

	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	writeJSON(w, status, inst)
}

// recognitionAmountFor computes the installment amount for periodIndex,
// with the LAST period absorbing whatever rounding remainder the equal
// split leaves — same reasoning as LockPeriod's %.2f hashing: money is
// NUMERIC(18,2), and an installment scheme that doesn't sum exactly to
// total_amount is wrong, not merely imprecise.
func recognitionAmountFor(sch *domain.AccrualSchedule, periodIndex int) float64 {
	base := roundCents(sch.TotalAmount / float64(sch.PeriodCount))
	if periodIndex == sch.PeriodCount-1 {
		return roundCents(sch.TotalAmount - base*float64(sch.PeriodCount-1))
	}
	return base
}

func roundCents(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}

func (h *Handler) ListRecognitions(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	sch, err := h.store.GetAccrualSchedule(r.Context(), id)
	if err != nil {
		h.writeAccrualStoreErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, sch.LegalEntityID, actionAccrualView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	list, err := h.store.ListRecognitionInstances(r.Context(), id)
	if err != nil {
		h.log.Error("ListRecognitions: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if list == nil {
		list = []domain.RecognitionInstance{}
	}
	writeJSON(w, http.StatusOK, list)
}

// ReverseAccrualRecognition closes the spec's own "Auto-reversal
// duplicates" negative path: reverses one already-recognized period's
// journal via general-ledger-svc's real ReverseJournal, and is idempotent
// — a retried or replayed reverse call for the same recognition instance
// returns the SAME reversal, never a second reversing journal.
//
// Checked in this order deliberately: the existing-reversal lookup runs
// BEFORE calling general-ledger-svc, so a replay never even issues a
// second GL call; CreateRecognitionReversal's own UNIQUE constraint (see
// migration 000012) is the second, database-enforced line of defense
// against a race between two concurrent reverse requests for the same
// instance.
func (h *Handler) ReverseAccrualRecognition(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	fiscalPeriod := chi.URLParam(r, "fiscal_period")

	var req domain.ReverseAccrualRecognitionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Reason == "" {
		writeError(w, http.StatusBadRequest, "missing_field", domain.ErrReversalReasonRequired.Error())
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	sch, err := h.store.GetAccrualSchedule(r.Context(), id)
	if err != nil {
		h.writeAccrualStoreErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, sch.LegalEntityID, actionAccrualReverse); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	inst, err := h.store.GetRecognitionInstanceByPeriod(r.Context(), id, fiscalPeriod)
	if errors.Is(err, domain.ErrRecognitionInstanceNotFound) {
		writeError(w, http.StatusNotFound, "recognition_instance_not_found", err.Error())
		return
	}
	if err != nil {
		h.log.Error("ReverseAccrualRecognition: failed to fetch recognition instance", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}

	// Idempotency: return the existing reversal rather than calling
	// general-ledger-svc a second time.
	if existing, err := h.store.GetRecognitionReversalByInstance(r.Context(), inst.RecognitionInstanceID); err != nil {
		h.log.Error("ReverseAccrualRecognition: failed to check for an existing reversal", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	} else if existing != nil {
		writeJSON(w, http.StatusOK, existing)
		return
	}

	// Distinct from the recognition's own correlation_id (schedule_id +
	// fiscal_period) — reversing is a different idempotent operation from
	// recognizing, and general-ledger-svc's ReverseJournal keys its own
	// replay detection on whatever correlation_id this call sends.
	reverseCorrelationID := "reverse:" + inst.RecognitionInstanceID
	reversingJournalID, err := h.clients.ReverseGLJournal(r.Context(), tenantID, principalID, sch.LegalEntityID, inst.JournalID, req.Reason, reverseCorrelationID)
	if err != nil {
		h.log.Error("ReverseAccrualRecognition: journal reversal failed", zap.String("schedule_id", id), zap.String("journal_id", inst.JournalID), zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "journal_reversal_failed", err.Error())
		return
	}

	rev := &domain.RecognitionReversal{
		RecognitionReversalID: uuid.NewString(),
		ScheduleID:            id,
		RecognitionInstanceID: inst.RecognitionInstanceID,
		ReversingJournalID:    reversingJournalID,
		Reason:                req.Reason,
		ReversedAt:            time.Now().UTC(),
		ReversedByPrincipalID: principalID,
	}
	created, err := h.store.CreateRecognitionReversal(correlated(r, reverseCorrelationID), rev)
	if err != nil {
		h.log.Error("accrual recognition reversed on the ledger but the evidence row could not be recorded",
			zap.String("schedule_id", id), zap.String("reversing_journal_id", reversingJournalID), zap.Error(err))
		writeError(w, http.StatusInternalServerError, "reversal_not_recorded",
			"the reversing journal IS posted to general-ledger-svc ("+reversingJournalID+"), but its evidence row was not persisted.")
		return
	}

	h.recordLineageEdge(r.Context(), sch.LegalEntityID, "accrual_recognition_reversal", rev.RecognitionReversalID, "journal", reversingJournalID)

	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	writeJSON(w, status, rev)
}

// writeAccrualStoreErr maps an accrual store failure to the status it
// actually means — not-found is 404, an invalid lifecycle transition is
// 422 (the caller's request is wrong for the schedule's current state, not
// a store outage), everything else is 503.
func (h *Handler) writeAccrualStoreErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrStaleVersion):
		writeError(w, http.StatusPreconditionFailed, "stale_version", string(domain.ErrStaleVersion))
	case errors.Is(err, domain.ErrExpectedVersionRequired):
		writeError(w, http.StatusPreconditionRequired, "expected_version_required", string(domain.ErrExpectedVersionRequired))
	case errors.Is(err, domain.ErrAccrualNotFound):
		writeError(w, http.StatusNotFound, "accrual_not_found", "")
	case errors.Is(err, domain.ErrInvalidAccrualTransition):
		writeError(w, http.StatusUnprocessableEntity, "invalid_transition", string(domain.ErrInvalidAccrualTransition))
	case errors.Is(err, domain.ErrSelfApproval):
		writeSelfApproval(w)
	case errors.Is(err, domain.ErrIdentityMissing), errors.Is(err, domain.ErrTenantScopeMissing):
		writeError(w, http.StatusUnauthorized, "tenant_scope_missing", string(domain.ErrTenantScopeMissing))
	case errors.Is(err, domain.ErrIdempotencyKeyConflict):
		writeError(w, http.StatusConflict, "idempotency_key_conflict", err.Error())
	default:
		h.log.Error("accrual store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
	}
}

// ── ACC-08 (Prepayments & Deferrals) ─────────────────────────────────────────────
//
// "owns RecognitionSchedule, remaining balance, period recognition
// instances and schedule versions. Must never own: Direct ledger writes."
// Economically the mirror of ACC-07: recognizes an already-paid prepaid
// asset into expense over time. Recognition reuses the same
// PostAccrualRecognitionJournal client call as ACC-07 — it is a generic
// "post one balanced two-line journal" primitive, not something specific
// to accruals, so a second, materially identical client method would only
// have duplicated it.

func (h *Handler) CreatePrepayment(w http.ResponseWriter, r *http.Request) {
	var req domain.CreatePrepaymentRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.LegalEntityID == "" || req.Description == "" || req.StartFiscalPeriod == "" ||
		req.DebitAccountCode == "" || req.CreditAccountCode == "" {
		writeError(w, http.StatusBadRequest, "missing_fields",
			"legal_entity_id, description, start_fiscal_period, debit_account_code and credit_account_code are required")
		return
	}
	if !requireCurrencyCode(w, req.CurrencyCode) {
		return
	}
	if req.TotalAmount <= 0 || req.PeriodCount < 1 {
		writeError(w, http.StatusBadRequest, "invalid_amount", string(domain.ErrInvalidPrepaymentAmount))
		return
	}
	if _, err := time.Parse(periodMonthLayout, req.StartFiscalPeriod); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_field", "start_fiscal_period must be YYYY-MM")
		return
	}

	idempotencyKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionPrepaymentCreate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	sch := &domain.PrepaymentSchedule{
		ScheduleID:           uuid.NewString(),
		TenantID:             tenantID,
		LegalEntityID:        req.LegalEntityID,
		Description:          req.Description,
		TotalAmount:          req.TotalAmount,
		StartFiscalPeriod:    req.StartFiscalPeriod,
		PeriodCount:          req.PeriodCount,
		DebitAccountCode:     req.DebitAccountCode,
		CreditAccountCode:    req.CreditAccountCode,
		CurrencyCode:         req.CurrencyCode,
		Status:               domain.PrepaymentStatusDraft,
		CreatedAt:            time.Now().UTC(),
		CreatedByPrincipalID: principalID,
	}
	replay, err := h.store.CreatePrepaymentSchedule(correlated(r, ""), sch, idempotencyKey, requestFingerprint(req))
	if err != nil {
		if writeClaimErr(w, err) {
			return
		}
		h.log.Error("failed to create prepayment schedule", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	writeCreateResult(w, replay, sch)
}

func (h *Handler) GetPrepayment(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	sch, err := h.store.GetPrepaymentSchedule(r.Context(), id)
	if err != nil {
		h.writePrepaymentStoreErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, sch.LegalEntityID, actionPrepaymentView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sch)
}

func (h *Handler) ListPrepayments(w http.ResponseWriter, r *http.Request) {
	legalEntityID := r.URL.Query().Get("legal_entity_id")
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionPrepaymentView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	list, err := h.store.ListPrepaymentSchedules(r.Context(), legalEntityID)
	if err != nil {
		h.log.Error("ListPrepayments: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if list == nil {
		list = []domain.PrepaymentSchedule{}
	}
	writeJSON(w, http.StatusOK, list)
}

// ApprovePrepayment — ACC-08 "Material manual schedule changes require
// independent approval": the approver may not be the schedule's creator
// (also migration 000021's sod_prepayment_approver_independent).
func (h *Handler) ApprovePrepayment(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	idempotencyKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	sch, err := h.store.GetPrepaymentSchedule(r.Context(), id)
	if err != nil {
		h.writePrepaymentStoreErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, sch.LegalEntityID, actionPrepaymentApprove); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if sch.CreatedByPrincipalID == principalID {
		writeSelfApproval(w)
		return
	}
	now := time.Now().UTC()
	requestHash := requestFingerprint(struct{ ScheduleID string }{id})
	if _, err := h.store.ApprovePrepaymentSchedule(r.Context(), sch, principalID, idempotencyKey, requestHash, now); err != nil {
		h.writePrepaymentStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sch)
}

// RunPrepaymentRecognition mirrors ACC-07's RunAccrualRecognition. See
// that handler's doc comment for the shared idempotency and
// hard-closed-period reasoning — identical here.
func (h *Handler) RunPrepaymentRecognition(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req domain.RunPrepaymentRecognitionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.FiscalPeriod == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "fiscal_period is required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	sch, err := h.store.GetPrepaymentSchedule(r.Context(), id)
	if err != nil {
		h.writePrepaymentStoreErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, sch.LegalEntityID, actionPrepaymentRecognize); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if sch.Status != domain.PrepaymentStatusApproved && sch.Status != domain.PrepaymentStatusActive {
		writeError(w, http.StatusUnprocessableEntity, "invalid_transition", string(domain.ErrInvalidPrepaymentTransition))
		return
	}

	index, err := periodIndex(sch.StartFiscalPeriod, req.FiscalPeriod)
	if err != nil || index < 0 || index >= sch.PeriodCount {
		writeError(w, http.StatusUnprocessableEntity, "period_out_of_range", string(domain.ErrPrepaymentPeriodOutOfRange))
		return
	}
	// Not while an amendment awaits a decision, nor after a period was recognized under replaced terms (tracker PC-06).
	if err := h.store.ScheduleRecognitionBlocker(r.Context(), domain.ScheduleKindPrepayment, id, req.FiscalPeriod); err != nil {
		h.writeScheduleAmendmentErr(w, err, h.writePrepaymentStoreErr)
		return
	}

	fp, err := h.store.GetFiscalPeriodByName(r.Context(), sch.LegalEntityID, req.FiscalPeriod)
	if err != nil && !errors.Is(err, domain.ErrFiscalPeriodNotFound) {
		h.log.Error("RunPrepaymentRecognition: failed to check period status", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if fp != nil && !fp.CloseJournalsAllowed(time.Now().UTC()) {
		writeError(w, http.StatusUnprocessableEntity, "period_locked", string(domain.ErrPrepaymentPeriodLocked))
		return
	}
	meta, err := closeJournalMeta(fp, req.FiscalPeriod, sch.CurrencyCode, domain.GLJournalTypeAccrual,
		domain.GLJournalPurposePrepayment, domain.GLCloseJournalPrepaymentRecognition)
	if err != nil {
		h.writeJournalMetaErr(w, err)
		return
	}

	amount, completeAt, err := h.recognitionAmount(r.Context(), domain.ScheduleKindPrepayment, id, sch.ScheduleVersion, sch.PeriodCount,
		req.FiscalPeriod, func() float64 { return prepaymentRecognitionAmountFor(sch, index) }, h.recordedPrepaymentAmount(r.Context(), id, req.FiscalPeriod))
	if err != nil {
		h.writeRecognitionAmountErr(w, err, string(domain.ErrPrepaymentPeriodOutOfRange))
		return
	}
	correlationID := sch.ScheduleID + ":" + req.FiscalPeriod
	description := sch.Description + " — recognition " + req.FiscalPeriod

	journalID, err := h.clients.PostAccrualRecognitionJournal(r.Context(), tenantID, sch.LegalEntityID, req.FiscalPeriod,
		correlationID, principalID, description, sch.DebitAccountCode, sch.CreditAccountCode, amount, meta)
	if err != nil {
		h.log.Error("RunPrepaymentRecognition: journal posting failed", zap.String("schedule_id", id), zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "journal_posting_failed", err.Error())
		return
	}

	inst := &domain.PrepaymentRecognitionInstance{
		RecognitionInstanceID:   uuid.NewString(),
		ScheduleID:              id,
		FiscalPeriod:            req.FiscalPeriod,
		RecognizedAmount:        amount,
		JournalID:               journalID,
		RecognizedAt:            time.Now().UTC(),
		RecognizedByPrincipalID: principalID,
		ScheduleVersion:         sch.ScheduleVersion,
	}
	recognizeCtx := correlated(r, correlationID)
	created, err := h.store.CreatePrepaymentRecognition(recognizeCtx, inst)
	if err != nil {
		h.log.Error("prepayment recognized on the ledger but the evidence row could not be recorded",
			zap.String("schedule_id", id), zap.String("journal_id", journalID), zap.Error(err))
		writeError(w, http.StatusInternalServerError, "recognition_not_recorded",
			"the recognition journal IS posted to general-ledger-svc ("+journalID+"), but its evidence row was not persisted.")
		return
	}

	h.recordLineageEdge(r.Context(), sch.LegalEntityID, "prepayment_recognition", inst.RecognitionInstanceID, "journal", journalID)

	if err := h.store.ActivatePrepaymentSchedule(r.Context(), id); err != nil {
		h.log.Error("failed to activate prepayment schedule after first recognition", zap.String("schedule_id", id), zap.Error(err))
	}
	if all, err := h.store.ListPrepaymentRecognitions(r.Context(), id); err == nil && len(all) >= completeAt {
		if err := h.store.CompletePrepaymentSchedule(recognizeCtx, id, principalID); err != nil {
			h.log.Error("failed to mark prepayment schedule COMPLETED", zap.String("schedule_id", id), zap.Error(err))
		}
	}

	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	writeJSON(w, status, inst)
}

// prepaymentRecognitionAmountFor mirrors ACC-07's recognitionAmountFor —
// same rounding-residual policy (last period absorbs it), which is this
// service's explicit answer to the spec's own negative path, "Rounding
// creates unallocated residual."
func prepaymentRecognitionAmountFor(sch *domain.PrepaymentSchedule, periodIdx int) float64 {
	base := roundCents(sch.TotalAmount / float64(sch.PeriodCount))
	if periodIdx == sch.PeriodCount-1 {
		return roundCents(sch.TotalAmount - base*float64(sch.PeriodCount-1))
	}
	return base
}

func (h *Handler) ListPrepaymentRecognitions(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	sch, err := h.store.GetPrepaymentSchedule(r.Context(), id)
	if err != nil {
		h.writePrepaymentStoreErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, sch.LegalEntityID, actionPrepaymentView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	list, err := h.store.ListPrepaymentRecognitions(r.Context(), id)
	if err != nil {
		h.log.Error("ListPrepaymentRecognitions: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if list == nil {
		list = []domain.PrepaymentRecognitionInstance{}
	}
	writeJSON(w, http.StatusOK, list)
}

// GetPrepaymentRemainingBalance answers ACC-08's own GetRemainingBalance
// query — total_amount less whatever has actually been recognized so far,
// computed from the permanent recognition-instance evidence rather than
// tracked as a separately-mutable counter that could drift from it.
func (h *Handler) GetPrepaymentRemainingBalance(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	sch, err := h.store.GetPrepaymentSchedule(r.Context(), id)
	if err != nil {
		h.writePrepaymentStoreErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, sch.LegalEntityID, actionPrepaymentView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	recognized, err := h.store.ListPrepaymentRecognitions(r.Context(), id)
	if err != nil {
		h.log.Error("GetPrepaymentRemainingBalance: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	var recognizedTotal float64
	for _, inst := range recognized {
		recognizedTotal += inst.RecognizedAmount
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"schedule_id":       sch.ScheduleID,
		"total_amount":      sch.TotalAmount,
		"recognized_total":  recognizedTotal,
		"remaining_balance": roundCents(sch.TotalAmount - recognizedTotal),
	})
}

// TerminatePrepayment implements ACC-08's TerminateSchedule command. The
// spec's own negative path — "Terminate without final balance treatment"
// — is enforced as real validation: final_balance_treatment is required
// and must be one of the two named values, never defaulted.
//
// RECOGNIZE_REMAINING posts one final settlement journal for whatever
// balance is left, recorded under the fixed TerminationPseudoPeriod key so
// it can never collide with — or be confused with — an ordinary periodic
// recognition, and so a replayed terminate call is idempotent for free via
// the same UNIQUE(schedule_id, fiscal_period) constraint every other
// recognition instance relies on. WRITE_OFF posts nothing: the remaining
// balance is recorded as permanently unrecognized, by explicit choice, not
// silence.
func (h *Handler) TerminatePrepayment(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	idempotencyKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	var req domain.TerminatePrepaymentRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Reason == "" {
		writeError(w, http.StatusBadRequest, "reason_required", "reason is required to terminate a prepayment schedule")
		return
	}
	if req.FinalBalanceTreatment != domain.TerminationTreatmentWriteOff && req.FinalBalanceTreatment != domain.TerminationTreatmentRecognizeRemaining {
		writeError(w, http.StatusBadRequest, "final_balance_treatment_required", string(domain.ErrFinalBalanceTreatmentRequired))
		return
	}
	if req.FinalBalanceTreatment == domain.TerminationTreatmentRecognizeRemaining && req.FiscalPeriod == "" {
		writeError(w, http.StatusBadRequest, "fiscal_period_required", string(domain.ErrTerminationFiscalPeriodRequired))
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	sch, err := h.store.GetPrepaymentSchedule(r.Context(), id)
	if err != nil {
		h.writePrepaymentStoreErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, sch.LegalEntityID, actionPrepaymentTerminate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	// The COMPLETED/TERMINATED refusal is enforced by the store's own fixed
	// guard now, not here: sch.Status is this GET's snapshot, so checking it
	// here would reject a legitimate replay of an already-terminated schedule
	// before the Idempotency-Key claim lookup ever runs (the same ordering
	// bug CancelFutureAccrual had). A replay's RECOGNIZE_REMAINING branch
	// below still runs, harmlessly: general-ledger-svc dedups on the
	// schedule:period correlation id, and CreatePrepaymentRecognition dedups
	// on its own (schedule_id, fiscal_period) constraint, so re-running it
	// re-reads the existing journal/evidence rather than duplicating them.
	// The settlement journal, its evidence row and the termination share one correlation id: the caller's, else the
	// settlement's business key, so a retried terminate carries the same id.
	settlementCorrelationID := id + ":" + domain.TerminationPseudoPeriod
	if req.FinalBalanceTreatment == domain.TerminationTreatmentRecognizeRemaining {
		recognized, err := h.store.ListPrepaymentRecognitions(r.Context(), id)
		if err != nil {
			h.log.Error("TerminatePrepayment: failed to compute remaining balance", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
			return
		}
		var recognizedTotal float64
		for _, inst := range recognized {
			if inst.FiscalPeriod == domain.TerminationPseudoPeriod {
				continue
			}
			recognizedTotal += inst.RecognizedAmount
		}
		remaining := roundCents(sch.TotalAmount - recognizedTotal)
		if remaining > 0 {
			fp, err := h.store.GetFiscalPeriodByName(r.Context(), sch.LegalEntityID, req.FiscalPeriod)
			if err != nil && !errors.Is(err, domain.ErrFiscalPeriodNotFound) {
				h.log.Error("TerminatePrepayment: failed to check period status", zap.Error(err))
				writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
				return
			}
			if fp != nil && !fp.CloseJournalsAllowed(time.Now().UTC()) {
				writeError(w, http.StatusUnprocessableEntity, "period_locked", string(domain.ErrPrepaymentPeriodLocked))
				return
			}
			meta, err := closeJournalMeta(fp, req.FiscalPeriod, sch.CurrencyCode, domain.GLJournalTypeAccrual,
				domain.GLJournalPurposePrepayment, domain.GLCloseJournalPrepaymentTermination)
			if err != nil {
				h.writeJournalMetaErr(w, err)
				return
			}

			journalID, err := h.clients.PostAccrualRecognitionJournal(r.Context(), tenantID, sch.LegalEntityID, req.FiscalPeriod,
				settlementCorrelationID, principalID,
				sch.Description+" — termination final settlement", sch.DebitAccountCode, sch.CreditAccountCode, remaining, meta)
			if err != nil {
				h.log.Error("TerminatePrepayment: final settlement journal posting failed", zap.String("schedule_id", id), zap.Error(err))
				writeError(w, http.StatusServiceUnavailable, "journal_posting_failed", err.Error())
				return
			}
			finalInst := &domain.PrepaymentRecognitionInstance{
				RecognitionInstanceID:   uuid.NewString(),
				ScheduleID:              id,
				FiscalPeriod:            domain.TerminationPseudoPeriod,
				RecognizedAmount:        remaining,
				JournalID:               journalID,
				RecognizedAt:            time.Now().UTC(),
				RecognizedByPrincipalID: principalID,
				ScheduleVersion:         sch.ScheduleVersion,
			}
			if _, err := h.store.CreatePrepaymentRecognition(correlated(r, settlementCorrelationID), finalInst); err != nil {
				h.log.Error("prepayment final settlement posted but the evidence row could not be recorded",
					zap.String("schedule_id", id), zap.String("journal_id", journalID), zap.Error(err))
				writeError(w, http.StatusInternalServerError, "recognition_not_recorded",
					"the final settlement journal IS posted to general-ledger-svc ("+journalID+"), but its evidence row was not persisted.")
				return
			}
			h.recordLineageEdge(r.Context(), sch.LegalEntityID, "prepayment_recognition", finalInst.RecognitionInstanceID, "journal", journalID)
		}
	}

	now := time.Now().UTC()
	requestHash := requestFingerprint(struct {
		ScheduleID string
		Req        domain.TerminatePrepaymentRequest
	}{id, req})
	if _, err := h.store.TerminatePrepaymentSchedule(correlatedFrom(withIfMatch(r), r, settlementCorrelationID), sch, principalID, req.Reason, req.FinalBalanceTreatment, idempotencyKey, requestHash, now); err != nil {
		h.writePrepaymentStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sch)
}

func (h *Handler) writePrepaymentStoreErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrStaleVersion):
		writeError(w, http.StatusPreconditionFailed, "stale_version", string(domain.ErrStaleVersion))
	case errors.Is(err, domain.ErrExpectedVersionRequired):
		writeError(w, http.StatusPreconditionRequired, "expected_version_required", string(domain.ErrExpectedVersionRequired))
	case errors.Is(err, domain.ErrPrepaymentNotFound):
		writeError(w, http.StatusNotFound, "prepayment_not_found", "")
	case errors.Is(err, domain.ErrInvalidPrepaymentTransition):
		writeError(w, http.StatusUnprocessableEntity, "invalid_transition", string(domain.ErrInvalidPrepaymentTransition))
	case errors.Is(err, domain.ErrSelfApproval):
		writeSelfApproval(w)
	case errors.Is(err, domain.ErrIdentityMissing), errors.Is(err, domain.ErrTenantScopeMissing):
		writeError(w, http.StatusUnauthorized, "tenant_scope_missing", string(domain.ErrTenantScopeMissing))
	case errors.Is(err, domain.ErrIdempotencyKeyConflict):
		writeError(w, http.StatusConflict, "idempotency_key_conflict", err.Error())
	default:
		h.log.Error("prepayment store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
	}
}

// ── ACC-09 (Allocation Engine) ────────────────────────────────────────────────────
//
// "owns Allocation rules/runs. Must never own: Source population or
// ledger truth." Enforced by never accepting a caller-declared source
// amount: ExecuteAllocation always READS the source account's balance
// from general-ledger-svc's own trial balance (ACC-15) at run time.

const allocationWeightTolerance = 0.01

func (h *Handler) CreateAllocationRule(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateAllocationRuleRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.LegalEntityID == "" || req.Name == "" || req.SourceAccountCode == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id, name and source_account_code are required")
		return
	}
	if !requireCurrencyCode(w, req.CurrencyCode) {
		return
	}
	if len(req.Drivers) == 0 {
		writeError(w, http.StatusBadRequest, "no_drivers", string(domain.ErrNoDriversDefined))
		return
	}

	idempotencyKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionAllocationRuleCreate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	ruleID := uuid.NewString()
	rule := &domain.AllocationRule{
		RuleVersionID:        ruleID,
		RuleID:               ruleID,
		Version:              1,
		TenantID:             tenantID,
		LegalEntityID:        req.LegalEntityID,
		Name:                 req.Name,
		SourceAccountCode:    req.SourceAccountCode,
		Drivers:              req.Drivers,
		CurrencyCode:         req.CurrencyCode,
		Status:               domain.AllocationRuleStatusDraft,
		CreatedAt:            time.Now().UTC(),
		CreatedByPrincipalID: principalID,
	}
	replay, err := h.store.CreateAllocationRule(r.Context(), rule, idempotencyKey, requestFingerprint(req))
	if err != nil {
		if writeClaimErr(w, err) {
			return
		}
		h.log.Error("failed to create allocation rule", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	writeCreateResult(w, replay, rule)
}

func (h *Handler) GetAllocationRule(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	rule, err := h.store.GetCurrentAllocationRule(r.Context(), id)
	if err != nil {
		h.writeAllocationErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, rule.LegalEntityID, actionAllocationView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rule)
}

func (h *Handler) ListAllocationRules(w http.ResponseWriter, r *http.Request) {
	legalEntityID := r.URL.Query().Get("legal_entity_id")
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionAllocationView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	list, err := h.store.ListAllocationRules(r.Context(), legalEntityID)
	if err != nil {
		h.log.Error("ListAllocationRules: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if list == nil {
		list = []domain.AllocationRule{}
	}
	writeJSON(w, http.StatusOK, list)
}

// ApproveAllocationRule enforces two of ACC-09's own negative paths as
// real, blocking validation: "Drivers do not sum/cover source" (weights
// must sum to exactly 100, within float rounding tolerance) and
// "Recipient dimension invalid" (every driver's recipient account must
// resolve to a real, ACTIVE chart-registered account via GL). Both are
// checked HERE, at approval, rather than at every execution — a rule that
// passed approval can never later fail on these grounds mid-run.
//
// ACC-09 "Rule author cannot approve material allocation": the approver may
// not be the version's creator (also migration 000021's
// sod_allocation_rule_approver_independent).
func (h *Handler) ApproveAllocationRule(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	idempotencyKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	rule, err := h.store.GetCurrentAllocationRule(r.Context(), id)
	if err != nil {
		h.writeAllocationErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, rule.LegalEntityID, actionAllocationRuleApprove); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if rule.CreatedByPrincipalID == principalID {
		writeSelfApproval(w)
		return
	}

	var totalWeight float64
	for _, d := range rule.Drivers {
		totalWeight += d.WeightPercentage
	}
	if totalWeight > 100+allocationWeightTolerance || totalWeight < 100-allocationWeightTolerance {
		writeError(w, http.StatusUnprocessableEntity, "drivers_do_not_sum_to_100", string(domain.ErrDriversDoNotSumTo100))
		return
	}

	chart, err := h.chartIndex(r.Context(), tenantID, principalID)
	if err != nil {
		h.log.Error("ApproveAllocationRule: failed to read the chart of accounts", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "dependency_unavailable", err.Error())
		return
	}
	for _, d := range rule.Drivers {
		acc, found := chart[d.RecipientAccountCode]
		if !found {
			writeError(w, http.StatusUnprocessableEntity, "recipient_account_invalid",
				string(domain.ErrRecipientAccountInvalid)+": "+d.RecipientAccountCode)
			return
		}
		if acc.Status != "ACTIVE" {
			writeError(w, http.StatusUnprocessableEntity, "recipient_account_invalid",
				string(domain.ErrRecipientAccountInvalid)+": "+d.RecipientAccountCode+" is not ACTIVE")
			return
		}
	}

	now := time.Now().UTC()
	requestHash := requestFingerprint(struct{ RuleVersionID string }{rule.RuleVersionID})
	if _, err := h.store.ApproveAllocationRule(r.Context(), rule, principalID, idempotencyKey, requestHash, now); err != nil {
		h.writeAllocationErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rule)
}

// SupersedeAllocationRule is ACC-09's own SupersedeAllocationRule command
// — closes the gap left by CreateAllocationRule always minting a brand
// new, unrelated rule_id: without this, nothing stopped two concurrently
// ACTIVE rules from existing for the same source_account_code, each
// eligible to post its own allocation run against the same source balance.
func (h *Handler) SupersedeAllocationRule(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	idempotencyKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	var req domain.SupersedeAllocationRuleRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Name == "" || req.SourceAccountCode == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "name and source_account_code are required")
		return
	}
	if req.CurrencyCode != "" && !domain.ValidCurrencyCode(req.CurrencyCode) {
		writeError(w, http.StatusBadRequest, "invalid_currency_code", string(domain.ErrInvalidCurrencyCode))
		return
	}
	if len(req.Drivers) == 0 {
		writeError(w, http.StatusBadRequest, "no_drivers", string(domain.ErrNoDriversDefined))
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	current, err := h.store.GetCurrentAllocationRule(r.Context(), id)
	if err != nil {
		h.writeAllocationErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, current.LegalEntityID, actionAllocationRuleSupersede); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	// The new version keeps the rule's currency. A rule written before
	// migration 000022 has none, and this is how it acquires one; a currency
	// the rule already has never changes.
	currency := current.CurrencyCode
	switch {
	case currency == "" && req.CurrencyCode == "":
		writeError(w, http.StatusBadRequest, "missing_fields", "currency_code is required: the current rule version has none")
		return
	case currency != "" && req.CurrencyCode != "" && req.CurrencyCode != currency:
		writeError(w, http.StatusUnprocessableEntity, "currency_code_immutable", string(domain.ErrCurrencyCodeImmutable))
		return
	case currency == "":
		currency = req.CurrencyCode
	}

	now := time.Now().UTC()
	newVersion := &domain.AllocationRule{
		RuleVersionID:        uuid.NewString(),
		LegalEntityID:        current.LegalEntityID,
		Name:                 req.Name,
		SourceAccountCode:    req.SourceAccountCode,
		Drivers:              req.Drivers,
		CurrencyCode:         currency,
		CreatedAt:            now,
		CreatedByPrincipalID: principalID,
	}
	requestHash := requestFingerprint(struct {
		RuleID string
		Req    domain.SupersedeAllocationRuleRequest
	}{id, req})
	replay, err := h.store.SupersedeAllocationRule(r.Context(), id, newVersion, now, idempotencyKey, requestHash)
	if err != nil {
		if writeClaimErr(w, err) {
			return
		}
		if errors.Is(err, domain.ErrNoCurrentRuleToSupersede) {
			writeError(w, http.StatusUnprocessableEntity, "no_current_rule_to_supersede", err.Error())
			return
		}
		h.log.Error("failed to supersede allocation rule", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if !replay {
		newVersion.RuleID = id
		newVersion.TenantID = current.TenantID
		newVersion.Status = domain.AllocationRuleStatusDraft
	}
	writeCreateResult(w, replay, newVersion)
}

// allocationAmountsFor computes each driver's share of sourceAmount,
// exactly as ACC-07/08's recognitionAmountFor: the LAST driver absorbs
// whatever rounding remainder the split leaves, so the shares always sum
// to exactly sourceAmount — this platform's standing answer to "Rounding
// creates unallocated residual."
func allocationAmountsFor(drivers []domain.AllocationDriver, sourceAmount float64) []domain.AllocationJournalLine {
	lines := make([]domain.AllocationJournalLine, len(drivers))
	var runningTotal float64
	for i, d := range drivers {
		if i == len(drivers)-1 {
			lines[i] = domain.AllocationJournalLine{AccountCode: d.RecipientAccountCode, Amount: roundCents(sourceAmount - runningTotal)}
			continue
		}
		amount := roundCents(sourceAmount * d.WeightPercentage / 100)
		lines[i] = domain.AllocationJournalLine{AccountCode: d.RecipientAccountCode, Amount: amount}
		runningTotal += amount
	}
	return lines
}

// ExecuteAllocation posts one allocation run. Idempotent on
// (rule_id, fiscal_period): a rule can produce at most one run per
// period, ever — the spec's own negative path, "Rerun duplicates
// posting," enforced by the migration's own UNIQUE constraint and checked
// here before any calculation happens.
func (h *Handler) ExecuteAllocation(w http.ResponseWriter, r *http.Request) {
	var req domain.ExecuteAllocationRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.RuleID == "" || req.FiscalPeriod == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "rule_id and fiscal_period are required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	rule, err := h.store.GetCurrentAllocationRule(r.Context(), req.RuleID)
	if err != nil {
		h.writeAllocationErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, rule.LegalEntityID, actionAllocationExecute); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if rule.Status != domain.AllocationRuleStatusApproved && rule.Status != domain.AllocationRuleStatusActive {
		writeError(w, http.StatusUnprocessableEntity, "invalid_transition", string(domain.ErrInvalidAllocationRuleTransition))
		return
	}
	// A7 (SPEC_DEVIATIONS): "run certifier separate from driver owner" —
	// applied unconditionally, the same interpretation B1 already made for
	// every other maker-checker gate in this service rather than building a
	// materiality ("high-risk pools") model the spec never defines.
	if rule.CreatedByPrincipalID == principalID {
		writeSelfApproval(w)
		return
	}

	existing, err := h.store.GetAllocationRunByRuleAndPeriod(r.Context(), req.RuleID, req.FiscalPeriod)
	if err == nil {
		if existing.Status == domain.AllocationRunStatusFailed {
			writeError(w, http.StatusUnprocessableEntity, "run_failed_use_reprocess",
				"a FAILED run already exists for this rule and period — use POST /v1/allocation-runs/"+existing.RunID+"/reprocess")
			return
		}
		full, err := h.store.GetAllocationRun(r.Context(), existing.RunID)
		if err != nil {
			h.log.Error("ExecuteAllocation: failed to load existing run", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, full)
		return
	}
	if !errors.Is(err, domain.ErrAllocationRunNotFound) {
		h.log.Error("ExecuteAllocation: failed to check for an existing run", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	// Resolved before the run is created, so a rule that cannot post never
	// leaves a CALCULATED run behind.
	meta, err := h.loadGLJournalMeta(r.Context(), rule.LegalEntityID, req.FiscalPeriod, rule.CurrencyCode, domain.GLJournalTypeReclass, domain.GLJournalPurposeAllocation)
	if err != nil {
		h.writeJournalMetaErr(w, err)
		return
	}

	balances, err := h.clients.CompileTrialBalance(r.Context(), tenantID, rule.LegalEntityID, req.FiscalPeriod, principalID)
	if err != nil {
		h.log.Error("ExecuteAllocation: failed to compile trial balance", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "dependency_unavailable", err.Error())
		return
	}
	sourceAmount, found := balances[rule.SourceAccountCode]
	if !found {
		writeError(w, http.StatusUnprocessableEntity, "source_balance_not_found", string(domain.ErrSourceBalanceNotFound))
		return
	}

	now := time.Now().UTC()
	// One correlation id for every event this execution publishes (calculated, posted or failed, rule activated).
	correlationID := correlationIDOf(r)
	run := &domain.AllocationRun{
		RunID:                uuid.NewString(),
		LegalEntityID:        rule.LegalEntityID,
		RuleID:               rule.RuleID,
		RuleVersionID:        rule.RuleVersionID,
		FiscalPeriod:         req.FiscalPeriod,
		SourceAccountCode:    rule.SourceAccountCode,
		SourceAmount:         sourceAmount,
		Status:               domain.AllocationRunStatusPlanned,
		CreatedAt:            now,
		CreatedByPrincipalID: principalID,
	}
	if err := h.store.CreateAllocationRun(r.Context(), run); err != nil {
		h.log.Error("failed to create allocation run", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}

	debitLines := allocationAmountsFor(rule.Drivers, sourceAmount)
	resultLines := make([]domain.AllocationResultLine, len(debitLines))
	for i, l := range debitLines {
		resultLines[i] = domain.AllocationResultLine{ResultLineID: uuid.NewString(), RunID: run.RunID, RecipientAccountCode: l.AccountCode, AllocatedAmount: l.Amount}
	}
	if err := h.store.CreateAllocationResultLines(r.Context(), run.RunID, resultLines); err != nil {
		h.log.Error("allocation run planned but result lines could not be recorded", zap.String("run_id", run.RunID), zap.Error(err))
		writeError(w, http.StatusInternalServerError, "result_lines_not_recorded", err.Error())
		return
	}
	if err := h.store.MarkAllocationRunCalculated(r.Context(), run.RunID, sourceAmount, now, correlationID, principalID); err != nil {
		h.log.Error("failed to mark allocation run CALCULATED", zap.String("run_id", run.RunID), zap.Error(err))
	}

	description := rule.Name + " — allocation " + req.FiscalPeriod
	journalID, err := h.clients.PostAllocationJournal(r.Context(), tenantID, rule.LegalEntityID, req.FiscalPeriod,
		run.RunID, principalID, description, rule.SourceAccountCode, sourceAmount, debitLines, meta)
	if err != nil {
		h.log.Error("ExecuteAllocation: journal posting failed", zap.String("run_id", run.RunID), zap.Error(err))
		if markErr := h.store.MarkAllocationRunFailed(r.Context(), run.RunID, err.Error(), correlationID, principalID); markErr != nil {
			h.log.Error("failed to mark allocation run FAILED", zap.String("run_id", run.RunID), zap.Error(markErr))
		}
		writeError(w, http.StatusServiceUnavailable, "journal_posting_failed", err.Error())
		return
	}
	if err := h.store.MarkAllocationRunPosted(r.Context(), run, journalID, time.Now().UTC(), correlationID, principalID); err != nil {
		h.log.Error("allocation journal posted but the run could not be marked POSTED",
			zap.String("run_id", run.RunID), zap.String("journal_id", journalID), zap.Error(err))
	}
	h.recordLineageEdge(r.Context(), rule.LegalEntityID, "allocation_run", run.RunID, "journal", journalID)
	if err := h.store.ActivateAllocationRule(r.Context(), rule.RuleVersionID, correlationID, principalID); err != nil {
		h.log.Error("failed to activate allocation rule after first execution", zap.String("rule_version_id", rule.RuleVersionID), zap.Error(err))
	}

	full, err := h.store.GetAllocationRun(r.Context(), run.RunID)
	if err != nil {
		h.log.Error("ExecuteAllocation: failed to reload posted run", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, full)
}

// ReprocessAllocationRun retries posting for a FAILED run ONLY — the
// spec's own negative path, "Rerun duplicates posting," means a run that
// already reached POSTED must never be reprocessed. It replays the
// EXACT result lines already calculated and recorded as permanent
// evidence rather than recomputing them, so a reprocess can never post a
// different amount than what was originally calculated.
func (h *Handler) ReprocessAllocationRun(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	run, err := h.store.GetAllocationRun(r.Context(), id)
	if err != nil {
		h.writeAllocationErr(w, err)
		return
	}
	rule, err := h.store.GetAllocationRuleVersion(r.Context(), run.RuleVersionID)
	if err != nil {
		h.writeAllocationErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, rule.LegalEntityID, actionAllocationExecute); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if run.Status != domain.AllocationRunStatusFailed {
		writeError(w, http.StatusUnprocessableEntity, "invalid_transition", string(domain.ErrInvalidAllocationRunTransition))
		return
	}
	meta, err := h.loadGLJournalMeta(r.Context(), rule.LegalEntityID, run.FiscalPeriod, rule.CurrencyCode, domain.GLJournalTypeReclass, domain.GLJournalPurposeAllocation)
	if err != nil {
		h.writeJournalMetaErr(w, err)
		return
	}

	correlationID := correlationIDOf(r)
	debitLines := make([]domain.AllocationJournalLine, len(run.ResultLines))
	for i, l := range run.ResultLines {
		debitLines[i] = domain.AllocationJournalLine{AccountCode: l.RecipientAccountCode, Amount: l.AllocatedAmount}
	}
	description := rule.Name + " — allocation " + run.FiscalPeriod
	journalID, err := h.clients.PostAllocationJournal(r.Context(), tenantID, rule.LegalEntityID, run.FiscalPeriod,
		run.RunID, principalID, description, rule.SourceAccountCode, run.SourceAmount, debitLines, meta)
	if err != nil {
		h.log.Error("ReprocessAllocationRun: journal posting failed again", zap.String("run_id", run.RunID), zap.Error(err))
		if markErr := h.store.MarkAllocationRunFailed(r.Context(), run.RunID, err.Error(), correlationID, principalID); markErr != nil {
			h.log.Error("failed to re-mark allocation run FAILED", zap.String("run_id", run.RunID), zap.Error(markErr))
		}
		writeError(w, http.StatusServiceUnavailable, "journal_posting_failed", err.Error())
		return
	}
	if err := h.store.MarkAllocationRunPosted(r.Context(), run, journalID, time.Now().UTC(), correlationID, principalID); err != nil {
		h.log.Error("allocation journal posted but the run could not be marked POSTED", zap.String("run_id", run.RunID), zap.Error(err))
	}
	h.recordLineageEdge(r.Context(), rule.LegalEntityID, "allocation_run", run.RunID, "journal", journalID)
	// A rule whose first execution failed becomes ACTIVE when its reprocess posts (tracker PC-03d); before, it stayed
	// APPROVED and never published AllocationRuleActivated. A no-op for a rule already ACTIVE.
	if err := h.store.ActivateAllocationRule(r.Context(), rule.RuleVersionID, correlationID, principalID); err != nil {
		h.log.Error("failed to activate allocation rule after reprocess", zap.String("rule_version_id", rule.RuleVersionID), zap.Error(err))
	}

	full, err := h.store.GetAllocationRun(r.Context(), run.RunID)
	if err != nil {
		h.log.Error("ReprocessAllocationRun: failed to reload posted run", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, full)
}

func (h *Handler) GetAllocationRun(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	run, err := h.store.GetAllocationRun(r.Context(), id)
	if err != nil {
		h.writeAllocationErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionAllocationView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func (h *Handler) ListAllocationExceptions(w http.ResponseWriter, r *http.Request) {
	legalEntityID := r.URL.Query().Get("legal_entity_id")
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionAllocationView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	list, err := h.store.ListAllocationExceptions(r.Context(), legalEntityID)
	if err != nil {
		h.log.Error("ListAllocationExceptions: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if list == nil {
		list = []domain.AllocationRun{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *Handler) writeAllocationErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrAllocationRuleNotFound):
		writeError(w, http.StatusNotFound, "allocation_rule_not_found", "")
	case errors.Is(err, domain.ErrAllocationRunNotFound):
		writeError(w, http.StatusNotFound, "allocation_run_not_found", "")
	case errors.Is(err, domain.ErrInvalidAllocationRuleTransition):
		writeError(w, http.StatusUnprocessableEntity, "invalid_transition", string(domain.ErrInvalidAllocationRuleTransition))
	case errors.Is(err, domain.ErrInvalidAllocationRunTransition):
		writeError(w, http.StatusUnprocessableEntity, "invalid_transition", string(domain.ErrInvalidAllocationRunTransition))
	case errors.Is(err, domain.ErrSelfApproval):
		writeSelfApproval(w)
	case errors.Is(err, domain.ErrIdentityMissing), errors.Is(err, domain.ErrTenantScopeMissing):
		writeError(w, http.StatusUnauthorized, "tenant_scope_missing", string(domain.ErrTenantScopeMissing))
	case errors.Is(err, domain.ErrIdempotencyKeyConflict):
		writeError(w, http.StatusConflict, "idempotency_key_conflict", err.Error())
	default:
		h.log.Error("allocation store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
	}
}

// ── ACC-10 (Foreign Currency Revaluation) ─────────────────────────────────────────
//
// "owns FX revaluation runs/item calculations. Must never own: FX
// reference master or ledger write bypass." Rates are always
// caller-declared per run (never a platform-wide master this service
// would own); book balances are always read from GL's own trial balance,
// never caller-declared — see domain.FXRevaluationItem's doc comment.

// buildRevaluationItems validates and computes every item for a NEW
// (non-reversal) run. Two of the spec's own negative paths are enforced
// here, before any run row exists: "Rate set missing one currency" and
// "Non-monetary item included."
func (h *Handler) buildRevaluationItems(ctx context.Context, tenantID, principalID, legalEntityID, fiscalPeriod string, items []domain.RevaluationItemInput, rateSet map[string]float64) ([]domain.FXRevaluationItem, error) {
	balances, err := h.clients.CompileTrialBalance(ctx, tenantID, legalEntityID, fiscalPeriod, principalID)
	if err != nil {
		return nil, err
	}
	chart, err := h.chartIndex(ctx, tenantID, principalID)
	if err != nil {
		return nil, err
	}

	out := make([]domain.FXRevaluationItem, len(items))
	for i, in := range items {
		rate, ok := rateSet[in.CurrencyCode]
		if !ok {
			return nil, domain.ErrRateMissingForCurrency
		}
		// An account the chart does not know is refused as non-monetary, as
		// the per-account lookup this replaced did: it cannot be shown to be
		// a monetary balance.
		accountType := chart[in.AccountCode].AccountType
		if accountType != domain.AccountTypeAsset && accountType != domain.AccountTypeLiability {
			return nil, domain.ErrNonMonetaryItemIncluded
		}
		bookAmount, found := balances[in.AccountCode]
		if !found {
			return nil, domain.ErrRevaluationBookBalanceNotFound
		}
		revalued := roundCents(in.ForeignAmount * rate)
		out[i] = domain.FXRevaluationItem{
			ItemID:           uuid.NewString(),
			AccountCode:      in.AccountCode,
			AccountType:      accountType,
			CurrencyCode:     in.CurrencyCode,
			ForeignAmount:    in.ForeignAmount,
			BookAmount:       bookAmount,
			ClosingRate:      rate,
			RevaluedAmount:   revalued,
			AdjustmentAmount: roundCents(revalued - bookAmount),
		}
	}
	return out, nil
}

func (h *Handler) StartRevaluation(w http.ResponseWriter, r *http.Request) {
	var req domain.StartRevaluationRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.LegalEntityID == "" || req.FiscalPeriod == "" || req.FXGainLossAccountCode == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id, fiscal_period and fx_gain_loss_account_code are required")
		return
	}
	if !requireCurrencyCode(w, req.CurrencyCode) {
		return
	}
	if len(req.Items) == 0 {
		writeError(w, http.StatusBadRequest, "no_items", string(domain.ErrNoRevaluationItems))
		return
	}

	idempotencyKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionFXRevaluationStart); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	items, err := h.buildRevaluationItems(r.Context(), tenantID, principalID, req.LegalEntityID, req.FiscalPeriod, req.Items, req.RateSet)
	if err != nil {
		h.writeFXRevaluationCalcErr(w, err)
		return
	}

	run := &domain.FXRevaluationRun{
		RunID:                 uuid.NewString(),
		LegalEntityID:         req.LegalEntityID,
		FiscalPeriod:          req.FiscalPeriod,
		FXGainLossAccountCode: req.FXGainLossAccountCode,
		CurrencyCode:          req.CurrencyCode,
		Status:                domain.FXRevaluationStatusReview,
		CreatedAt:             time.Now().UTC(),
		CreatedByPrincipalID:  principalID,
		Items:                 items,
	}
	replay, err := h.store.CreateFXRevaluationRun(correlated(r, ""), run, idempotencyKey, requestFingerprint(req))
	if err != nil {
		if writeClaimErr(w, err) {
			return
		}
		h.log.Error("failed to create FX revaluation run", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	writeCreateResult(w, replay, run)
}

// ReversePriorRevaluation implements "corrected/reversed via new run" —
// there is no in-place reversal of a POSTED run. The new run's items are
// the EXACT negation of the prior run's own recorded items (same
// account/currency/rate/book-amount lineage, AdjustmentAmount negated),
// never recomputed against current data — a reversal must undo exactly
// what was posted, not re-derive a different number.
//
// A prior run has at most one reversal (CreateFXReversalRun, migration
// 000021). A second call returns that reversal with 200 instead of creating
// another that could be approved and posted alongside it — the revaluation
// undone twice. The natural key (the prior run) is the idempotency key here,
// so no Idempotency-Key claim is needed.
func (h *Handler) ReversePriorRevaluation(w http.ResponseWriter, r *http.Request) {
	var req domain.ReversePriorRevaluationRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.PriorRunID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "prior_run_id is required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	prior, err := h.store.GetFXRevaluationRun(r.Context(), req.PriorRunID)
	if err != nil {
		h.writeFXRevaluationErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, prior.LegalEntityID, actionFXRevaluationStart); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if prior.Status != domain.FXRevaluationStatusPosted {
		writeError(w, http.StatusUnprocessableEntity, "prior_not_posted", string(domain.ErrPriorRevaluationNotPosted))
		return
	}

	items := make([]domain.FXRevaluationItem, len(prior.Items))
	for i, p := range prior.Items {
		items[i] = domain.FXRevaluationItem{
			ItemID:           uuid.NewString(),
			AccountCode:      p.AccountCode,
			AccountType:      p.AccountType,
			CurrencyCode:     p.CurrencyCode,
			ForeignAmount:    p.ForeignAmount,
			BookAmount:       p.BookAmount,
			ClosingRate:      p.ClosingRate,
			RevaluedAmount:   p.RevaluedAmount,
			AdjustmentAmount: -p.AdjustmentAmount,
		}
	}

	priorRunID := prior.RunID
	run := &domain.FXRevaluationRun{
		RunID:                 uuid.NewString(),
		LegalEntityID:         prior.LegalEntityID,
		FiscalPeriod:          prior.FiscalPeriod,
		FXGainLossAccountCode: prior.FXGainLossAccountCode,
		CurrencyCode:          prior.CurrencyCode,
		Status:                domain.FXRevaluationStatusReview,
		ReversalOfRunID:       &priorRunID,
		CreatedAt:             time.Now().UTC(),
		CreatedByPrincipalID:  principalID,
		Items:                 items,
	}
	replay, err := h.store.CreateFXReversalRun(correlated(r, ""), run)
	if err != nil {
		h.log.Error("failed to create reversal FX revaluation run", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	writeCreateResult(w, replay, run)
}

// ApproveRevaluation — the approver may not be the run's preparer (migration
// 000021's sod_fx_revaluation_approver_independent; see SPEC_DEVIATIONS B1
// for why ACC-10 gets the same rule as ACC-07/08/09).
func (h *Handler) ApproveRevaluation(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	idempotencyKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	run, err := h.store.GetFXRevaluationRun(r.Context(), id)
	if err != nil {
		h.writeFXRevaluationErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionFXRevaluationApprove); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if run.CreatedByPrincipalID == principalID {
		writeSelfApproval(w)
		return
	}
	now := time.Now().UTC()
	requestHash := requestFingerprint(struct{ RunID string }{id})
	if _, err := h.store.ApproveFXRevaluationRun(correlated(r, ""), run, principalID, idempotencyKey, requestHash, now); err != nil {
		h.writeFXRevaluationErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

// PostRevaluation is idempotent — the spec's own negative path,
// "Revaluation replay duplicates journal": a run already POSTED returns
// its existing state untouched rather than posting a second journal.
func (h *Handler) PostRevaluation(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	run, err := h.store.GetFXRevaluationRun(r.Context(), id)
	if err != nil {
		h.writeFXRevaluationErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionFXRevaluationPost); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if run.Status == domain.FXRevaluationStatusPosted {
		writeJSON(w, http.StatusOK, run)
		return
	}
	if run.Status != domain.FXRevaluationStatusApproved {
		writeError(w, http.StatusUnprocessableEntity, "invalid_transition", string(domain.ErrInvalidFXRevaluationTransition))
		return
	}

	lines, netGain := fxRevaluationJournalLines(run.Items, run.FXGainLossAccountCode)
	if len(lines) == 0 {
		// Every item's adjustment rounded to exactly zero — nothing to
		// post, but the run is still real evidence that a revaluation was
		// performed and found no material movement. Marked POSTED with no
		// journal rather than forced to invent one.
		now := time.Now().UTC()
		if err := h.store.MarkFXRevaluationPosted(r.Context(), id, run.LegalEntityID, "", principalID, now, correlationIDOf(r)); err != nil {
			h.writeFXRevaluationErr(w, err)
			return
		}
		run.Status, run.PostedAt, run.PostedByPrincipalID = domain.FXRevaluationStatusPosted, &now, &principalID
		writeJSON(w, http.StatusOK, run)
		return
	}

	meta, err := h.loadGLJournalMeta(r.Context(), run.LegalEntityID, run.FiscalPeriod, run.CurrencyCode, domain.GLJournalTypeAdjustment, domain.GLJournalPurposeRevaluation)
	if err != nil {
		h.writeJournalMetaErr(w, err)
		return
	}
	description := "FX revaluation " + run.FiscalPeriod
	if run.ReversalOfRunID != nil {
		description = "FX revaluation reversal of " + *run.ReversalOfRunID + " — " + run.FiscalPeriod
	}
	journalID, err := h.clients.PostMultiLineJournal(r.Context(), tenantID, run.LegalEntityID, run.FiscalPeriod, run.RunID, principalID, description, lines, meta)
	if err != nil {
		h.log.Error("PostRevaluation: journal posting failed", zap.String("run_id", id), zap.Float64("net_gain", netGain), zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "journal_posting_failed", err.Error())
		return
	}

	now := time.Now().UTC()
	if err := h.store.MarkFXRevaluationPosted(r.Context(), id, run.LegalEntityID, journalID, principalID, now, correlationIDOf(r)); err != nil {
		h.log.Error("FX revaluation journal posted but the run could not be marked POSTED",
			zap.String("run_id", id), zap.String("journal_id", journalID), zap.Error(err))
		writeError(w, http.StatusInternalServerError, "run_not_recorded",
			"the revaluation journal IS posted to general-ledger-svc ("+journalID+"), but the run could not be marked POSTED.")
		return
	}
	h.recordLineageEdge(r.Context(), run.LegalEntityID, "fx_revaluation_run", run.RunID, "journal", journalID)
	run.Status, run.JournalID, run.PostedAt, run.PostedByPrincipalID = domain.FXRevaluationStatusPosted, &journalID, &now, &principalID
	writeJSON(w, http.StatusOK, run)
}

// fxRevaluationJournalLines turns a run's items into a balanced,
// mixed-sign journal: each item moves its own monetary account by its
// AdjustmentAmount (direction depends on AccountType — a growing
// liability is a LOSS, a growing asset is a GAIN), and the run's single
// fxGainLossAccountCode absorbs the NET signed total. Items whose
// adjustment rounds to exactly zero are skipped — there is nothing to
// post for them.
func fxRevaluationJournalLines(items []domain.FXRevaluationItem, fxGainLossAccountCode string) (lines []domain.JournalLineInput, netGain float64) {
	for _, item := range items {
		if item.AdjustmentAmount == 0 {
			continue
		}
		var itemGain float64
		switch item.AccountType {
		case domain.AccountTypeAsset:
			itemGain = item.AdjustmentAmount
			if item.AdjustmentAmount >= 0 {
				lines = append(lines, domain.JournalLineInput{AccountCode: item.AccountCode, DebitAmount: item.AdjustmentAmount})
			} else {
				lines = append(lines, domain.JournalLineInput{AccountCode: item.AccountCode, CreditAmount: -item.AdjustmentAmount})
			}
		case domain.AccountTypeLiability:
			itemGain = -item.AdjustmentAmount
			if item.AdjustmentAmount >= 0 {
				lines = append(lines, domain.JournalLineInput{AccountCode: item.AccountCode, CreditAmount: item.AdjustmentAmount})
			} else {
				lines = append(lines, domain.JournalLineInput{AccountCode: item.AccountCode, DebitAmount: -item.AdjustmentAmount})
			}
		}
		netGain += itemGain
	}
	if len(lines) == 0 {
		return nil, 0
	}
	netGain = roundCents(netGain)
	if netGain >= 0 {
		lines = append(lines, domain.JournalLineInput{AccountCode: fxGainLossAccountCode, CreditAmount: netGain})
	} else {
		lines = append(lines, domain.JournalLineInput{AccountCode: fxGainLossAccountCode, DebitAmount: -netGain})
	}
	return lines, netGain
}

func (h *Handler) GetFXRevaluation(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	run, err := h.store.GetFXRevaluationRun(r.Context(), id)
	if err != nil {
		h.writeFXRevaluationErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionFXRevaluationView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func (h *Handler) ListFXRevaluations(w http.ResponseWriter, r *http.Request) {
	legalEntityID := r.URL.Query().Get("legal_entity_id")
	fiscalPeriod := r.URL.Query().Get("fiscal_period")
	if legalEntityID == "" || fiscalPeriod == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id and fiscal_period are required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionFXRevaluationView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	list, err := h.store.ListFXRevaluationRuns(r.Context(), legalEntityID, fiscalPeriod)
	if err != nil {
		h.log.Error("ListFXRevaluations: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if list == nil {
		list = []domain.FXRevaluationRun{}
	}
	writeJSON(w, http.StatusOK, list)
}

// writeFXRevaluationCalcErr maps an error from buildRevaluationItems —
// distinguishing the caller's own bad input (422) from a dependency
// outage (503).
func (h *Handler) writeFXRevaluationCalcErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrRateMissingForCurrency):
		writeError(w, http.StatusUnprocessableEntity, "rate_missing_for_currency", string(domain.ErrRateMissingForCurrency))
	case errors.Is(err, domain.ErrNonMonetaryItemIncluded):
		writeError(w, http.StatusUnprocessableEntity, "non_monetary_item_included", string(domain.ErrNonMonetaryItemIncluded))
	case errors.Is(err, domain.ErrRevaluationBookBalanceNotFound):
		writeError(w, http.StatusUnprocessableEntity, "book_balance_not_found", string(domain.ErrRevaluationBookBalanceNotFound))
	default:
		h.log.Error("FX revaluation calculation: dependency unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "dependency_unavailable", err.Error())
	}
}

func (h *Handler) writeFXRevaluationErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrFXRevaluationRunNotFound):
		writeError(w, http.StatusNotFound, "fx_revaluation_run_not_found", "")
	case errors.Is(err, domain.ErrInvalidFXRevaluationTransition):
		writeError(w, http.StatusUnprocessableEntity, "invalid_transition", string(domain.ErrInvalidFXRevaluationTransition))
	case errors.Is(err, domain.ErrSelfApproval):
		writeSelfApproval(w)
	case errors.Is(err, domain.ErrIdentityMissing), errors.Is(err, domain.ErrTenantScopeMissing):
		writeError(w, http.StatusUnauthorized, "tenant_scope_missing", string(domain.ErrTenantScopeMissing))
	case errors.Is(err, domain.ErrIdempotencyKeyConflict):
		writeError(w, http.StatusConflict, "idempotency_key_conflict", err.Error())
	default:
		h.log.Error("FX revaluation store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
	}
}

// ACC-17's migration-batch write side (CreateMigrationAccountingBatch,
// ApproveMigrationBatchHandler, CommitOpeningPosting, CertifyMigrationAccounting,
// GetMigrationBatchHandler, GetMigrationExceptions, etc.) was retired here —
// see SPEC_DEVIATIONS.md A9. The real migration posting path is now
// general-ledger-svc's own kernel (internal/kernel/migration.go), driven by
// migration-integrity-svc.

// ── ACC-16 (Signed Financial Snapshot) ────────────────────────────────────────────
//
// "owns Signed financial snapshots/manifests. Must never own: Mutable
// live balances." Content is fixed entirely at creation — there is no
// endpoint anywhere that updates it, sealed or not, so "alter snapshot
// content after seal" (the spec's own negative path) is satisfied
// structurally rather than by a runtime check.

func (h *Handler) CreateFinancialSnapshot(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateFinancialSnapshotRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.LegalEntityID == "" || req.Purpose == "" || req.Content == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id, purpose and content are required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionSnapshotCreate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	// Tracker ID-01 (A11): a retry under the same Idempotency-Key returns the first DRAFT, before anything is recompiled.
	idemKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	idemFP := requestFingerprint(req)
	if prior, err := h.store.ReplayFinancialSnapshot(r.Context(), false, idemKey, idemFP); err != nil {
		if !writeClaimErr(w, err) {
			writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		}
		return
	} else if prior != nil {
		writeCreateResult(w, true, prior)
		return
	}

	snap := &domain.FinancialSnapshot{
		SnapshotID:              uuid.NewString(),
		TenantID:                tenantID,
		LegalEntityID:           req.LegalEntityID,
		Purpose:                 req.Purpose,
		Content:                 req.Content,
		SourceReferences:        req.SourceReferences,
		HasUnresolvedExceptions: req.HasUnresolvedExceptions,
		Status:                  domain.SnapshotStatusDraft,
		CreatedAt:               time.Now().UTC(),
		CreatedByPrincipalID:    principalID,
	}
	replay, err := h.store.CreateFinancialSnapshotClaimed(correlated(r, ""), snap, false, idemKey, idemFP)
	if err != nil {
		if writeClaimErr(w, err) {
			return
		}
		h.log.Error("failed to create financial snapshot", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	writeCreateResult(w, replay, snap)
}

// CreateFinancialSnapshotFromTrialBalance is the ACC-15->ACC-16 glue command:
// it compiles the trial balance (ACC-15, via general-ledger-svc) and maps
// every line to its chart-of-accounts category itself, instead of requiring
// the caller to assemble the snapshot Content by hand. Fails closed if any
// trial-balance line's account code is missing from the chart of accounts —
// an unclassified balance must not silently end up in a signed snapshot.
func (h *Handler) CreateFinancialSnapshotFromTrialBalance(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateFinancialSnapshotFromTrialBalanceRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.LegalEntityID == "" || req.FiscalPeriod == "" || req.Purpose == "" || req.Currency == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id, fiscal_period, purpose and currency are required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionSnapshotCreate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	// Tracker ID-01 (A11): a retry under the same Idempotency-Key returns the first DRAFT, before anything is recompiled.
	idemKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	idemFP := requestFingerprint(req)
	if prior, err := h.store.ReplayFinancialSnapshot(r.Context(), true, idemKey, idemFP); err != nil {
		if !writeClaimErr(w, err) {
			writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		}
		return
	} else if prior != nil {
		writeCreateResult(w, true, prior)
		return
	}

	tb, err := h.clients.CompileTrialBalanceDecimal(r.Context(), tenantID, req.LegalEntityID, req.FiscalPeriod, principalID)
	if errors.Is(err, domain.ErrTrialBalanceMismatch) {
		writeError(w, http.StatusUnprocessableEntity, "trial_balance_mismatch", err.Error())
		return
	}
	if errors.Is(err, domain.ErrGLAccessDenied) {
		writeError(w, http.StatusForbidden, "ledger_access_denied", err.Error())
		return
	}
	if err != nil {
		h.log.Error("CreateFinancialSnapshotFromTrialBalance: failed to compile trial balance", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "dependency_unavailable", err.Error())
		return
	}
	accounts, err := h.clients.ListChartOfAccounts(r.Context(), tenantID, principalID)
	if err != nil {
		h.log.Error("CreateFinancialSnapshotFromTrialBalance: failed to list chart of accounts", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "dependency_unavailable", err.Error())
		return
	}
	byCode := make(map[string]clients.ChartOfAccountsEntry, len(accounts))
	for _, a := range accounts {
		byCode[a.AccountCode] = a
	}

	// Sorted for a deterministic Content byte sequence — the snapshot's hash
	// and signature are computed over this exact JSON, so unstable map
	// iteration order here would make SealSnapshot non-reproducible.
	codes := make([]string, 0, len(tb.Lines))
	for code := range tb.Lines {
		codes = append(codes, code)
	}
	sort.Strings(codes)

	content := domain.SnapshotContent{Currency: req.Currency}
	for _, code := range codes {
		acc, ok := byCode[code]
		if !ok {
			writeError(w, http.StatusUnprocessableEntity, "chart_of_accounts_entry_missing",
				fmt.Sprintf("account %s appears in the trial balance but has no chart-of-accounts entry", code))
			return
		}
		content.Accounts = append(content.Accounts, domain.SnapshotContentAccount{
			AccountCode: code,
			AccountName: acc.AccountName,
			Category:    acc.AccountType,
			Balance:     tb.Lines[code],
		})
	}

	contentBytes, err := json.Marshal(content)
	if err != nil {
		h.log.Error("CreateFinancialSnapshotFromTrialBalance: failed to marshal content", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to build snapshot content")
		return
	}

	snap := &domain.FinancialSnapshot{
		SnapshotID:    uuid.NewString(),
		TenantID:      tenantID,
		LegalEntityID: req.LegalEntityID,
		Purpose:       req.Purpose,
		Content:       string(contentBytes),
		SourceReferences: fmt.Sprintf("trial_balance_snapshot_id=%s;ledger_watermark=%d",
			tb.TrialBalanceSnapshotID, tb.LedgerWatermark),
		Status:               domain.SnapshotStatusDraft,
		CreatedAt:            time.Now().UTC(),
		CreatedByPrincipalID: principalID,
	}
	replay, err := h.store.CreateFinancialSnapshotClaimed(correlated(r, ""), snap, true, idemKey, idemFP)
	if err != nil {
		if writeClaimErr(w, err) {
			return
		}
		h.log.Error("failed to create financial snapshot", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	writeCreateResult(w, replay, snap)
}

// SealSnapshot computes the content hash and HMAC signature over the
// snapshot's own already-fixed Content + SourceReferences and freezes it
// — the spec's own negative path, "signing key invalid/revoked," is
// checked directly: a service that somehow reached this handler with no
// real signing key refuses to seal rather than producing a signature
// that verifies against nothing.
func (h *Handler) SealSnapshot(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	snap, err := h.store.GetFinancialSnapshot(r.Context(), id)
	if err != nil {
		h.writeSnapshotErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, snap.LegalEntityID, actionSnapshotSeal); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if h.signer == nil {
		writeError(w, http.StatusServiceUnavailable, "signing_key_unavailable", string(domain.ErrSigningKeyUnavailable))
		return
	}

	manifest := snap.Purpose + "|" + snap.Content + "|" + snap.SourceReferences
	hashBytes := sha256.Sum256([]byte(manifest))
	contentHash := hex.EncodeToString(hashBytes[:])
	signature, signingKid, err := h.signEvidence(r.Context(), hashBytes[:])
	if err != nil {
		h.log.Error("the snapshot could not be signed; it stays a draft", zap.String("snapshot_id", id), zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "signing_key_unavailable", "the snapshot could not be signed: "+err.Error())
		return
	}

	now := time.Now().UTC()
	if err := h.store.SealFinancialSnapshot(correlated(r, ""), id, contentHash, signature, signingKid, principalID, now); err != nil {
		h.writeSnapshotErr(w, err)
		return
	}
	snap.Status, snap.ContentHash, snap.Signature, snap.SealedAt = domain.SnapshotStatusSealed, &contentHash, &signature, &now
	snap.SigningKeyID = &signingKid
	writeJSON(w, http.StatusOK, snap)
}

// CertifySnapshot enforces the spec's own negative path, "Certify
// snapshot with unresolved prohibited exception": a snapshot created (or
// later found) with HasUnresolvedExceptions still true cannot be
// certified.
func (h *Handler) CertifySnapshot(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req domain.CertifySnapshotRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Reason == "" {
		writeError(w, http.StatusBadRequest, "reason_required", "reason is required to certify a financial snapshot")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	snap, err := h.store.GetFinancialSnapshot(r.Context(), id)
	if err != nil {
		h.writeSnapshotErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, snap.LegalEntityID, actionSnapshotCertify); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if snap.HasUnresolvedExceptions {
		writeError(w, http.StatusUnprocessableEntity, "unresolved_exception", string(domain.ErrCertifyWithUnresolvedException))
		return
	}

	now := time.Now().UTC()
	if err := h.store.CertifyFinancialSnapshot(correlated(r, ""), id, principalID, req.Reason, now); err != nil {
		h.writeSnapshotErr(w, err)
		return
	}
	snap.Status, snap.CertifiedAt, snap.CertifiedByPrincipalID, snap.CertificationReason = domain.SnapshotStatusCertified, &now, &principalID, &req.Reason
	writeJSON(w, http.StatusOK, snap)
}

// SupersedeSnapshot creates a brand-new DRAFT snapshot and, in the same
// transaction, marks the PRIOR snapshot SUPERSEDED pointing at it — the
// supersession chain is a linked list of otherwise-independent snapshots,
// never a destructive overwrite of the prior one's sealed content. It claims
// the caller's Idempotency-Key (tracker PC-03h): a retry returns the first
// replacement. Whether the prior can be superseded (SEALED or CERTIFIED) is
// decided by the store under a row lock, not here: a pre-check would turn
// the retry of a successful supersession into 422.
func (h *Handler) SupersedeSnapshot(w http.ResponseWriter, r *http.Request) {
	priorID := chi.URLParam(r, "id")
	var req domain.CreateFinancialSnapshotRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Purpose == "" || req.Content == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "purpose and content are required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	prior, err := h.store.GetFinancialSnapshot(r.Context(), priorID)
	if err != nil {
		h.writeSnapshotErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, prior.LegalEntityID, actionSnapshotSupersede); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	idemKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}

	next := &domain.FinancialSnapshot{
		SnapshotID:              uuid.NewString(),
		TenantID:                tenantID,
		LegalEntityID:           prior.LegalEntityID,
		Purpose:                 req.Purpose,
		Content:                 req.Content,
		SourceReferences:        req.SourceReferences,
		HasUnresolvedExceptions: req.HasUnresolvedExceptions,
		Status:                  domain.SnapshotStatusDraft,
		CreatedAt:               time.Now().UTC(),
		CreatedByPrincipalID:    principalID,
	}
	requestHash := requestFingerprint(struct {
		PriorID string
		Req     domain.CreateFinancialSnapshotRequest
	}{priorID, req})
	// One correlation id for the new snapshot's created and the prior's superseded (tracker PC-03f): the caller's,
	// else one minted here.
	replay, err := h.store.SupersedeFinancialSnapshotClaimed(correlated(r, uuid.NewString()), priorID, next, principalID, idemKey, requestHash, time.Now().UTC())
	if err != nil {
		if writeClaimErr(w, err) {
			return
		}
		h.writeSnapshotErr(w, err)
		return
	}
	writeCreateResult(w, replay, next)
}

func (h *Handler) GetFinancialSnapshotHandler(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	snap, err := h.store.GetFinancialSnapshot(r.Context(), id)
	if err != nil {
		h.writeSnapshotErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, snap.LegalEntityID, actionSnapshotView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

// VerifySnapshotIntegrity recomputes a sealed snapshot's content hash and
// HMAC signature exactly as SealSnapshot produced them and compares both
// against what is stored. Spec: "Hash/signature mismatch fails
// verification." A mismatch is reported as verified=false (200 — the
// check ran) AND recorded as a SnapshotIntegrityFailed outbox event, so
// the security signal does not depend on log retention or on the caller
// checking again. If that event cannot be recorded the request fails with
// 503 rather than returning a report whose signal was lost.
func (h *Handler) VerifySnapshotIntegrity(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	snap, err := h.store.GetFinancialSnapshot(r.Context(), id)
	if err != nil {
		h.writeSnapshotErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, snap.LegalEntityID, actionSnapshotVerify); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if snap.ContentHash == nil || snap.Signature == nil {
		writeError(w, http.StatusUnprocessableEntity, "snapshot_not_sealed", string(domain.ErrSnapshotNotSealed))
		return
	}
	// Without the real key every signature would "mismatch" — refuse
	// rather than raise a false integrity failure.
	if h.signer == nil {
		writeError(w, http.StatusServiceUnavailable, "signing_key_unavailable", "no signing key is available to verify this snapshot")
		return
	}
	kid := h.legacyKid
	if snap.SigningKeyID != nil && *snap.SigningKeyID != "" {
		kid = *snap.SigningKeyID
	}

	manifest := snap.Purpose + "|" + snap.Content + "|" + snap.SourceReferences
	hashBytes := sha256.Sum256([]byte(manifest))
	recomputedHash := hex.EncodeToString(hashBytes[:])
	// The signature is checked against the hash recomputed from the content: a content edit fails it even if the
	// stored hash was edited too.
	signatureMatched, keyKnown := h.signer.Verify(hashBytes[:], *snap.Signature, kid)
	if !keyKnown {
		// Without the key that signed it, a mismatch would be a false integrity failure: refuse instead.
		writeError(w, http.StatusServiceUnavailable, "signing_key_unavailable", "the key that signed this snapshot ("+kid+") is not configured")
		return
	}
	hashMatched := hmac.Equal([]byte(recomputedHash), []byte(*snap.ContentHash))
	result := domain.SnapshotIntegrityResult{
		Verified:   hashMatched && signatureMatched,
		SnapshotID: snap.SnapshotID,
		CheckedAt:  time.Now().UTC(),
		SigningKey: kid,
	}
	if result.Verified {
		writeJSON(w, http.StatusOK, result)
		return
	}
	// ACC-16 negative path "signing key invalid/revoked": the signature cannot be trusted, but the content was not
	// shown to be altered, so this is not recorded as an integrity failure.
	if rv, ok := h.signer.(interface{ Revoked(string) bool }); ok && rv.Revoked(kid) && hashMatched {
		result.KeyRevoked = true
		h.log.Warn("financial snapshot signed by a revoked key", zap.String("snapshot_id", snap.SnapshotID), zap.String("signing_key_id", kid))
		writeJSON(w, http.StatusOK, result)
		return
	}

	h.log.Error("financial snapshot integrity verification FAILED",
		zap.String("snapshot_id", snap.SnapshotID), zap.String("legal_entity_id", snap.LegalEntityID),
		zap.String("status", snap.Status), zap.Bool("hash_matched", hashMatched),
		zap.Bool("signature_matched", signatureMatched), zap.String("principal_id", principalID))

	correlationID := r.Header.Get("X-Correlation-ID")
	if correlationID == "" {
		correlationID = uuid.NewString()
	}
	if err := h.store.RecordSnapshotIntegrityFailure(r.Context(), &domain.SnapshotIntegrityFailure{
		SnapshotID:        snap.SnapshotID,
		LegalEntityID:     snap.LegalEntityID,
		Purpose:           snap.Purpose,
		SnapshotStatus:    snap.Status,
		StoredContentHash: *snap.ContentHash,
		RecomputedHash:    recomputedHash,
		HashMatched:       hashMatched,
		SignatureMatched:  signatureMatched,
		CheckedAt:         result.CheckedAt,
	}, correlationID, principalID); err != nil {
		h.log.Error("snapshot integrity failure could not be recorded", zap.String("snapshot_id", snap.SnapshotID), zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "integrity_failure_not_recorded",
			"snapshot integrity verification FAILED, but the failure event could not be recorded; retry")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) ListSnapshotSupersession(w http.ResponseWriter, r *http.Request) {
	legalEntityID := r.URL.Query().Get("legal_entity_id")
	purpose := r.URL.Query().Get("purpose")
	if legalEntityID == "" || purpose == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id and purpose are required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionSnapshotView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	list, err := h.store.ListSnapshotSupersession(r.Context(), legalEntityID, purpose)
	if err != nil {
		h.log.Error("ListSnapshotSupersession: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if list == nil {
		list = []domain.FinancialSnapshot{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *Handler) writeSnapshotErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrFinancialSnapshotNotFound):
		writeError(w, http.StatusNotFound, "financial_snapshot_not_found", "")
	case errors.Is(err, domain.ErrInvalidSnapshotTransition):
		writeError(w, http.StatusUnprocessableEntity, "invalid_transition", string(domain.ErrInvalidSnapshotTransition))
	case errors.Is(err, domain.ErrIdentityMissing), errors.Is(err, domain.ErrTenantScopeMissing):
		writeError(w, http.StatusUnauthorized, "tenant_scope_missing", string(domain.ErrTenantScopeMissing))
	default:
		h.log.Error("financial snapshot store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
	}
}

// ── ACC-18 (Source-to-Report Traceability) ────────────────────────────────────────
//
// "owns Lineage graph/index and verification results. Must never own:
// Underlying accounting/business facts." recordLineageEdge is called by
// every OTHER posting capability this pass built (ACC-07/08/09/10/17)
// immediately after a successful GL post — this is the only place an
// edge is ever written, and it is never inferred or guessed (the spec's
// own negative path, "Lineage service invents inferred source").

// recordLineageEdge is best-effort: the source capability's own posting
// already succeeded and must not be rolled back or fail because lineage
// bookkeeping had a problem. A failure here degrades the PROJECTION
// (visibly, via lineage_projection_status), never the original
// operation — the spec's own negative path, "Projection stale after
// adjustment," made a real, visible state instead of a silent gap.
func (h *Handler) recordLineageEdge(ctx context.Context, legalEntityID, fromType, fromID, toType, toID string) {
	edge := &domain.LineageEdge{
		EdgeID:        uuid.NewString(),
		LegalEntityID: legalEntityID,
		FromType:      fromType,
		FromID:        fromID,
		ToType:        toType,
		ToID:          toID,
		RecordedAt:    time.Now().UTC(),
	}
	if err := h.store.RecordLineageEdge(ctx, edge); err != nil {
		h.log.Error("failed to record lineage edge — marking projection DEGRADED",
			zap.String("legal_entity_id", legalEntityID), zap.String("from_type", fromType), zap.String("from_id", fromID), zap.Error(err))
		reason := "failed to record edge for " + fromType + ":" + fromID + ": " + err.Error()
		if upsertErr := h.store.UpsertLineageProjectionStatus(ctx, legalEntityID, domain.LineageProjectionDegraded, &reason, nil); upsertErr != nil {
			h.log.Error("failed to mark lineage projection DEGRADED", zap.Error(upsertErr))
		}
	}
}

// TraceJournalToSource answers ACC-18's own TraceJournalToSource query —
// every recorded edge pointing AT this journal. No edges is reported
// plainly as "no lineage recorded," never inferred from the journal_id's
// own shape or any other heuristic.
func (h *Handler) TraceJournalToSource(w http.ResponseWriter, r *http.Request) {
	journalID := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	edges, err := h.store.ListLineageEdgesTo(r.Context(), "journal", journalID)
	if err != nil {
		h.log.Error("TraceJournalToSource: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if len(edges) == 0 {
		writeJSON(w, http.StatusOK, []domain.LineageEdge{})
		return
	}
	if err := h.authorizeLineageEdges(r.Context(), principalID, edges); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, edges)
}

// authorizeLineageEdges requires LINEAGE_VIEW on EVERY legal entity the edges
// belong to — the spec's own negative path, "User drills into unauthorized
// entity", and "Lineage visibility follows current permissions". This used to
// check only edges[0], on the assumption that every edge into one journal
// shares an entity. Nothing enforces that: an edge's legal_entity_id is
// whatever its recorder (a handler, or the Kafka lineage consumer) wrote, so
// a caller authorized for the first entity was shown the rest. The answer is
// refused whole rather than filtered: a trace with links silently removed
// would read as complete. One authz call per distinct entity — normally one.
func (h *Handler) authorizeLineageEdges(ctx context.Context, principalID string, edges []domain.LineageEdge) error {
	checked := make(map[string]bool, 1)
	for _, e := range edges {
		if checked[e.LegalEntityID] {
			continue
		}
		if err := h.authz.CheckAllowed(ctx, principalID, e.LegalEntityID, actionLineageView); err != nil {
			return err
		}
		checked[e.LegalEntityID] = true
	}
	return nil
}

// VerifyLineageCompleteness answers ACC-18's own VerifyLineageCompleteness
// query — the spec's own negative path, "Missing journal-source link,"
// reported as an explicit, honest gap list rather than silently assumed
// complete.
func (h *Handler) VerifyLineageCompleteness(w http.ResponseWriter, r *http.Request) {
	legalEntityID := r.URL.Query().Get("legal_entity_id")
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionLineageView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	report, err := h.buildCompletenessReport(r.Context(), legalEntityID)
	if err != nil {
		h.log.Error("VerifyLineageCompleteness: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// buildCompletenessReport classifies every posted journal of the entity from
// one set-based store read (ListPostedJournalLineage). It used to issue one
// edge lookup per posted journal — at close time, every recognition,
// allocation, revaluation and migration journal in the entity's history.
func (h *Handler) buildCompletenessReport(ctx context.Context, legalEntityID string) (*domain.LineageCompletenessReport, error) {
	refs, err := h.store.ListPostedJournalLineage(ctx, legalEntityID)
	if err != nil {
		return nil, err
	}
	report := &domain.LineageCompletenessReport{LegalEntityID: legalEntityID, CheckedCount: len(refs), Gaps: []domain.PostedJournalRef{}}
	for _, ref := range refs {
		switch {
		case ref.HasEdge:
		case ref.Quarantined:
			// A quarantined gap was deliberately accepted as known — it stays
			// out of Gaps but is still counted, never silently vanished.
			report.QuarantinedCount++
		default:
			report.Gaps = append(report.Gaps, ref.PostedJournalRef)
		}
	}
	report.Complete = len(report.Gaps) == 0
	return report, nil
}

// GetLineageAsOf answers ACC-18's own GetLineageAsOf query — a
// point-in-time reconstruction of TraceJournalToSource, since
// lineage_edges is append-only and every edge's own recorded_at is a
// stable position that never changes retroactively.
func (h *Handler) GetLineageAsOf(w http.ResponseWriter, r *http.Request) {
	journalID := chi.URLParam(r, "id")
	asOfRaw := r.URL.Query().Get("as_of")
	if asOfRaw == "" {
		writeError(w, http.StatusBadRequest, "missing_field", domain.ErrLineageAsOfRequired.Error())
		return
	}
	asOf, err := time.Parse(time.RFC3339, asOfRaw)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_field", domain.ErrLineageAsOfRequired.Error())
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	edges, err := h.store.ListLineageEdgesToAsOf(r.Context(), "journal", journalID, asOf)
	if err != nil {
		h.log.Error("GetLineageAsOf: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if len(edges) == 0 {
		writeJSON(w, http.StatusOK, []domain.LineageEdge{})
		return
	}
	if err := h.authorizeLineageEdges(r.Context(), principalID, edges); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, edges)
}

// VerifyTracePath answers ACC-18's own VerifyTracePath command — checks
// whether ONE specific edge is recorded, and permanently records the
// verification result (the spec's own "verification results" ownership).
// Unlike VerifyLineageCompleteness (which scans every posted journal for
// a legal entity), this verifies a single, caller-named path — the
// narrower, targeted check the wireframe names as its own command.
func (h *Handler) VerifyTracePath(w http.ResponseWriter, r *http.Request) {
	var req domain.VerifyTracePathRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.LegalEntityID == "" || req.FromType == "" || req.FromID == "" || req.ToID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id, from_type, from_id and to_id are required")
		return
	}
	toType := req.ToType
	if toType == "" {
		toType = "journal"
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionLineageVerifyPath); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	// Tracker ID-01 (A11): one verification per Idempotency-Key; a retry returns the first verdict.
	idemKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}

	edges, err := h.store.ListLineageEdgesTo(r.Context(), toType, req.ToID)
	if err != nil {
		h.log.Error("VerifyTracePath: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	// Only an edge recorded for the entity the caller is authorized on counts.
	// Matching any edge in the tenant let a principal authorized for entity A
	// probe — and permanently record, under A's name — whether a path exists
	// in entity B.
	verified := false
	for _, e := range edges {
		if e.LegalEntityID == req.LegalEntityID && e.FromType == req.FromType && e.FromID == req.FromID {
			verified = true
			break
		}
	}

	result := &domain.TracePathVerification{
		VerificationID: uuid.NewString(), LegalEntityID: req.LegalEntityID,
		FromType: req.FromType, FromID: req.FromID, ToType: toType, ToID: req.ToID,
		Verified: verified, VerifiedAt: time.Now().UTC(), VerifiedByPrincipalID: principalID,
	}
	if _, err := h.store.CreateTracePathVerificationClaimed(correlated(r, ""), result, idemKey, requestFingerprint(req)); err != nil {
		if writeClaimErr(w, err) {
			return
		}
		h.log.Error("VerifyTracePath: failed to record verification result", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// QuarantineBrokenLineage answers ACC-18's own QuarantineBrokenLineage
// command — the ONLY way a gap stops appearing in
// VerifyLineageCompleteness's own Gaps list, so it always requires a
// reason: a deliberate, evidenced decision, never a silent exclusion.
func (h *Handler) QuarantineBrokenLineage(w http.ResponseWriter, r *http.Request) {
	var req domain.QuarantineBrokenLineageRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.LegalEntityID == "" || req.FromType == "" || req.FromID == "" || req.ToID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id, from_type, from_id and to_id are required")
		return
	}
	if req.Reason == "" {
		writeError(w, http.StatusBadRequest, "missing_field", domain.ErrLineageQuarantineReasonRequired.Error())
		return
	}
	toType := req.ToType
	if toType == "" {
		toType = "journal"
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionLineageQuarantine); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	gap := &domain.QuarantinedLineageGap{
		QuarantineID: uuid.NewString(), LegalEntityID: req.LegalEntityID,
		FromType: req.FromType, FromID: req.FromID, ToType: toType, ToID: req.ToID,
		Reason: req.Reason, QuarantinedAt: time.Now().UTC(), QuarantinedByPrincipalID: principalID,
	}
	if err := h.store.CreateQuarantinedLineageGap(r.Context(), gap); err != nil {
		h.log.Error("QuarantineBrokenLineage: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, gap)
}

// RebuildLineageProjection re-derives every missing edge from the
// already-built ACC capabilities' own posted records (never fabricating
// one) and, if the projection was DEGRADED, restores it to CURRENT once
// every gap is closed — verified by re-reading coverage after the rebuild,
// not assumed. It used to mark CURRENT unconditionally, so an edge write that
// failed during the rebuild (which marks DEGRADED) was immediately papered
// over by the CURRENT that followed.
func (h *Handler) RebuildLineageProjection(w http.ResponseWriter, r *http.Request) {
	legalEntityID := r.URL.Query().Get("legal_entity_id")
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionLineageRebuild); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	if err := h.store.UpsertLineageProjectionStatus(r.Context(), legalEntityID, domain.LineageProjectionRebuilding, nil, nil); err != nil {
		h.log.Error("RebuildLineageProjection: failed to mark REBUILDING", zap.Error(err))
	}

	report, err := h.buildCompletenessReport(r.Context(), legalEntityID)
	if err != nil {
		h.log.Error("RebuildLineageProjection: failed to compute gaps", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	for _, gap := range report.Gaps {
		h.recordLineageEdge(r.Context(), legalEntityID, gap.FromType, gap.FromID, "journal", gap.JournalID)
	}

	now := time.Now().UTC()
	after := report
	if len(report.Gaps) > 0 {
		if after, err = h.buildCompletenessReport(r.Context(), legalEntityID); err != nil {
			h.log.Error("RebuildLineageProjection: failed to re-verify after rebuild", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
			return
		}
	}
	finalStatus, reason := domain.LineageProjectionCurrent, (*string)(nil)
	if !after.Complete {
		finalStatus = domain.LineageProjectionDegraded
		msg := fmt.Sprintf("rebuild left %d posted journal(s) without a lineage edge", len(after.Gaps))
		reason = &msg
	}
	// Tracker PC-03g: the final status, each newly detected gap and the rebuild itself are recorded together.
	if err := h.store.CompleteLineageRebuild(correlated(r, ""), &domain.LineageRebuildResult{
		LegalEntityID: legalEntityID, Status: finalStatus, DegradedReason: reason,
		CheckedCount: after.CheckedCount, QuarantinedCount: after.QuarantinedCount,
		Found: report.Gaps, Remaining: after.Gaps, RebuiltAt: now,
	}, principalID); err != nil {
		h.log.Error("RebuildLineageProjection: failed to record the rebuilt status", zap.String("status", finalStatus), zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}

	status, err := h.store.GetLineageProjectionStatus(r.Context(), legalEntityID)
	if err != nil {
		h.log.Error("RebuildLineageProjection: failed to reload status", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (h *Handler) GetLineageProjectionStatusHandler(w http.ResponseWriter, r *http.Request) {
	legalEntityID := r.URL.Query().Get("legal_entity_id")
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionLineageView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	status, err := h.store.GetLineageProjectionStatus(r.Context(), legalEntityID)
	if err != nil {
		h.log.Error("GetLineageProjectionStatus: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, status)
}

// ── GET /v1/close/periods/{id}/readiness ─────────────────────────────────────────
//
// The same three checks the lock runs, with no side effects: nothing is
// written, nothing is published, and the period is not touched.
//
// Without this the only way to learn whether a period could close was to
// attempt the close — which emits close.started and close.blocked events for
// what was really a question, and leaves an audit trail of attempted closes
// that nobody attempted. A month-end is checked repeatedly and locked once.
func (h *Handler) GetPeriodReadiness(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	fp, err := h.store.GetFiscalPeriod(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, err, "period_not_found")
		return
	}

	// Reading readiness is a view, not an initiation — it changes nothing.
	if err := h.authz.CheckAllowed(r.Context(), principalID, fp.LegalEntityID, actionCloseView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	// A period that is already locked is not "ready to close" — it is closed.
	// Answering is_ready:true would invite a lock that then fails 422.
	if fp.CloseStatus == domain.PeriodHardClosed || fp.CloseStatus == domain.PeriodReclosed {
		writeJSON(w, http.StatusOK, domain.ReadinessCheckResponse{
			IsReady:        false,
			BlockingIssues: []string{"period_already_locked: this period is " + fp.CloseStatus + " and cannot be closed again"},
		})
		return
	}

	var notBefore *time.Time
	if fp.CloseStatus == domain.PeriodAuthorizedReopen {
		notBefore = fp.ReopenedAt
	}
	blockingIssues, _, err := h.checkReadiness(r.Context(), tenantID, principalID, fp, notBefore)
	if err != nil {
		h.writeReadinessErr(w, err)
		return
	}

	writeJSON(w, http.StatusOK, domain.ReadinessCheckResponse{
		IsReady: len(blockingIssues) == 0,
		// Never nil: a JSON null forces every caller to special-case it, and
		// "no blocking issues" is an empty list.
		BlockingIssues: append([]string{}, blockingIssues...),
	})
}

// checkReadiness runs the close blockers for a period.
//
// WHAT BLOCKS A CLOSE. ACC-14 (ZS-SVC-B-001 §17) lists the close's inputs as
// "subledger controls; bank recon; tax/payroll/assets/inventory status;
// unresolved exceptions; approvals; posting backlog", and ACC-06 adds that
// "unresolved material exceptions block certification/close". Every check
// below asks whether the books for the period are complete and agree:
//
//   - unposted journals: manual journals still in draft for the period;
//   - posting backlog: accounting events GL accepted before period end but
//     never committed (catches a subledger fact GL took in and failed on);
//   - subledger agreement (ACC-06): for AR, AP and every control the entity's
//     close checklist adds (assets per book, depreciation, inventory,
//     projects, stock count), the latest run for the period exists and
//     MATCHED — e.g. each subledger's total equals its GL control account,
//     which catches a fact that never reached GL at all;
//   - bank reconciliation (BNK-05): every operational bank account of the
//     entity not excluded on its checklist has a certified reconciliation
//     for a statement dated in the period, within the cut-off of period end;
//   - financial controls, when that gate is enforced.
//
// What does NOT block, deliberately: an invoice or bill that is simply unpaid.
// The close used to refuse any period with a receivable not yet PAID or a
// payable not yet PAYMENT_REQUESTED. An open receivable at month end is a
// correct balance, so that rule stopped ordinary months from closing, while a
// fact whose accounting never reached the ledger passed straight through.
//
// Fails closed: a dependency that cannot be queried returns an error, never an
// empty issue list. "We could not check" and "there is nothing to report" are
// opposite answers, and conflating them would close a period on the strength of
// a service being down.
func (h *Handler) checkReadiness(ctx context.Context, tenantID, principalID string, fp *domain.FiscalPeriod, notBefore *time.Time) ([]string, *domain.CloseReliance, error) {
	var issues []string
	// Tracker PC-05b: each gate's mode for this legal entity. Unreadable modes refuse the close; they are never OFF.
	fin, sub, err := h.gateModesFor(ctx, fp.LegalEntityID)
	if err != nil {
		h.log.Error("failed to read the close gate modes", zap.Error(err))
		return nil, nil, fmt.Errorf("close gate modes: %w", err)
	}
	reliance := &domain.CloseReliance{
		SubledgerControlGate:         strings.ToLower(sub.mode),
		BankReconciliationGate:       gateMode(!h.bankReconGateOff),
		BankReconciliationCutoffDays: h.bankReconCutoffDays,
		FinancialControlGate:         strings.ToLower(fin.mode),
		PostingBacklogCutoff:         postingBacklogCutoff(fp),
		ChecklistRequirementIDs:      []string{},
		SubledgerControls:            []domain.RelianceControlRun{},
		BankReconciliations:          []domain.RelianceBankRecon{},
		ExcludedBankAccounts:         []domain.RelianceBankExclusion{},
		ReperformedAfter:             notBefore,
	}
	if h.gateModes != nil {
		reliance.GateModes = relianceGateModes(fin, sub)
	}
	// Tracker TR-05c4: the treasury transfer gate's mode, when the gate exists. Unreadable refuses the close.
	trs, trsWired, err := h.treasuryGateModeFor(ctx, fp.LegalEntityID)
	if err != nil {
		h.log.Error("failed to read the treasury transfer gate mode", zap.Error(err))
		return nil, nil, fmt.Errorf("close gate modes: %w", err)
	}
	if !trsWired {
		trs = gateDecision{domain.GateModeOff, ""}
	} else {
		reliance.GateModes = append(reliance.GateModes, domain.RelianceGateMode{Gate: domain.GateTreasuryTransfer, Mode: trs.mode, Source: trs.source})
	}

	unposted, err := h.clients.GetUnpostedJournalsCount(ctx, tenantID, fp.LegalEntityID, fp.PeriodName)
	if err != nil {
		h.log.Error("failed to verify outstanding journals", zap.Error(err))
		return nil, nil, fmt.Errorf("general-ledger-svc: %w", err)
	}
	if unposted > 0 {
		issues = append(issues, fmt.Sprintf("unposted_journals_exist: %d %s in PENDING or VALIDATED status",
			unposted, plural(unposted, "journal is", "journals are")))
	}

	backlog, err := h.clients.GetPostingBacklog(ctx, tenantID, principalID, fp.LegalEntityID, postingBacklogCutoff(fp))
	if err != nil {
		h.log.Error("failed to verify the posting backlog", zap.Error(err))
		return nil, nil, fmt.Errorf("general-ledger-svc: %w", err)
	}
	if issue := postingBacklogIssue(backlog); issue != "" {
		issues = append(issues, issue)
	}

	var checklist []domain.CloseRequirement
	if sub.mode != domain.GateModeOff || !h.bankReconGateOff {
		checklist, err = h.store.ListCloseRequirements(ctx, fp.LegalEntityID)
		if err != nil {
			h.log.Error("failed to read the close checklist", zap.Error(err))
			return nil, nil, fmt.Errorf("close checklist: %w", err)
		}
		for _, cr := range checklist {
			reliance.ChecklistRequirementIDs = append(reliance.ChecklistRequirementIDs, cr.RequirementID)
		}
	}

	if !h.bankReconGateOff {
		accounts, err := h.clients.ListBankAccounts(ctx, tenantID, principalID, fp.LegalEntityID)
		if err != nil {
			h.log.Error("failed to list bank accounts", zap.Error(err))
			return nil, nil, fmt.Errorf("treasury-svc: %w", err)
		}
		recon, err := h.clients.GetBankReconciliationStatus(ctx, tenantID, principalID, fp.LegalEntityID, fp.PeriodStart, fp.PeriodEnd)
		if err != nil {
			h.log.Error("failed to read bank reconciliation status", zap.Error(err))
			return nil, nil, fmt.Errorf("bank-reconciliation-svc: %w", err)
		}
		bankIssues, proofs, waived := bankReconciliationIssues(accounts, recon, checklist, fp, h.bankReconCutoffDays, notBefore)
		issues = append(issues, bankIssues...)
		reliance.BankReconciliations = append(reliance.BankReconciliations, proofs...)
		reliance.ExcludedBankAccounts = append(reliance.ExcludedBankAccounts, waived...)
	}

	if sub.mode != domain.GateModeOff {
		found, err := h.subledgerControlIssues(ctx, tenantID, principalID, fp, checklist, notBefore, reliance)
		if issues, err = applyGateMode(sub.mode, "subledger_control", issues, found, err, reliance); err != nil {
			return nil, nil, err
		}
	}

	if h.kernel != nil && h.kernelGate {
		ev, err := h.kernel.GetKernelCloseEvidence(ctx, tenantID, principalID, fp.LegalEntityID, fp.PeriodName, h.kernelRequire)
		if err != nil {
			h.log.Error("failed to read the accounting kernel's close evidence", zap.Error(err))
			return nil, nil, fmt.Errorf("general-ledger-svc (accounting kernel): %w", err)
		}
		for _, issue := range ev.BlockingIssues {
			issues = append(issues, "accounting_kernel: "+issue)
		}
		if !ev.Ready && len(ev.BlockingIssues) == 0 {
			issues = append(issues, "accounting_kernel: the kernel reports the period is not ready")
		}
	}

	if fin.mode != domain.GateModeOff {
		found, err := h.financialControlIssues(ctx, tenantID, principalID, fp)
		if issues, err = applyGateMode(fin.mode, "financial_controls", issues, found, err, reliance); err != nil {
			return nil, nil, err
		}
	}

	// Tracker TR-05c4: treasury's cross-entity transfers that block the close (ZS-FIN-CTO-002 T8).
	if trs.mode != domain.GateModeOff {
		found, err := h.treasuryTransferIssues(ctx, tenantID, principalID, fp)
		if issues, err = applyGateMode(trs.mode, "treasury_transfers", issues, found, err, reliance); err != nil {
			return nil, nil, err
		}
		through := periodLastDay(fp).Format("2006-01-02")
		reliance.TreasuryCloseBlockersThrough = &through
	}

	return issues, reliance, nil
}

// applyGateMode adds a gate's findings to the close (ENFORCE: blocking, and an unanswered check refuses the close) or to
// the reliance as observations (OBSERVE, tracker PC-05b: the dry run D4 asks for records what ENFORCE would have
// blocked, including a check that could not be made, and blocks nothing).
func applyGateMode(mode, gate string, issues, found []string, checkErr error, reliance *domain.CloseReliance) ([]string, error) {
	if mode != domain.GateModeObserve {
		if checkErr != nil {
			return issues, checkErr
		}
		return append(issues, found...), nil
	}
	if checkErr != nil {
		reliance.ObservedIssues = append(reliance.ObservedIssues, gate+": not checked: "+checkErr.Error())
	}
	reliance.ObservedIssues = append(reliance.ObservedIssues, found...)
	return issues, nil
}

// subledgerControlIssues is the ACC-06 required-controls check (with PC-05a's engine confirmation); it records what the
// close relies on in reliance.
func (h *Handler) subledgerControlIssues(ctx context.Context, tenantID, principalID string, fp *domain.FiscalPeriod,
	checklist []domain.CloseRequirement, notBefore *time.Time, reliance *domain.CloseReliance) ([]string, error) {
	runs, err := h.store.ListControlRuns(ctx, fp.LegalEntityID, fp.PeriodName)
	if err != nil {
		h.log.Error("failed to read subledger control runs", zap.Error(err))
		return nil, fmt.Errorf("subledger control runs: %w", err)
	}
	issues, matched := requiredControlIssues(requiredControls(checklist), runs, fp.PeriodName, notBefore)
	// Tracker PC-05a: a control mirroring an engine run is relied on only if the engine confirms it now.
	engineIssues, matched := h.confirmEngineReliance(ctx, tenantID, principalID, runs, matched)
	issues = append(issues, engineIssues...)
	reliance.SubledgerControls = append(reliance.SubledgerControls, matched...)
	removed, err := h.store.ListRemovedSubledgerControls(ctx, fp.LegalEntityID)
	if err != nil {
		h.log.Error("failed to read the removed checklist controls", zap.Error(err))
		return nil, fmt.Errorf("close checklist: %w", err)
	}
	reliance.RemovedSubledgerControls = reliedRemovals(checklist, removed)
	return issues, nil
}

// financialControlIssues is financial-control-svc's close gate (ZS-CONTROL-001 §22).
func (h *Handler) financialControlIssues(ctx context.Context, tenantID, principalID string, fp *domain.FiscalPeriod) ([]string, error) {
	gate, err := h.clients.GetCloseGate(ctx, tenantID, principalID, fp.LegalEntityID, fp.PeriodName)
	if err != nil {
		h.log.Error("failed to verify financial control close gate", zap.Error(err))
		return nil, fmt.Errorf("financial-control-svc: %w", err)
	}
	var issues []string
	if !gate.Open {
		issues = append(issues, fmt.Sprintf("financial_controls: %d mandatory control(s) not certified", gate.BlockingCount))
	}
	if !gate.Configured {
		issues = append(issues, "financial_controls: no mandatory controls configured for this entity")
	}
	return issues, nil
}

// assetBook is the book an ASSETS run reconciles; every other subledger has
// none. A book_id sent with a non-ASSETS run is ignored rather than stored,
// so the record never claims a book it did not use.
func assetBook(req domain.RunSubledgerControlRequest) string {
	if req.Subledger == "ASSETS" {
		return req.BookID
	}
	return ""
}

// postingBacklogCutoff is the start of the day after the period ends: an
// event GL accepted at any time on the period's last day is in scope.
//
// Events are selected by when GL accepted them, not by fiscal period (a
// posting execution records no period). An October event first submitted in
// November is therefore outside this check; the subledger-agreement check is
// what covers it, since the subledger counts it in October regardless.
func postingBacklogCutoff(fp *domain.FiscalPeriod) time.Time {
	end := fp.PeriodEnd.UTC()
	return time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1)
}

// postingBacklogIssue renders the backlog as a blocker, naming a few events
// so whoever closes can act without opening another system. Empty when there
// is nothing to block on.
func postingBacklogIssue(b domain.PostingBacklog) string {
	if b.TooLarge {
		return "unposted_accounting_events: the posting backlog exceeds general-ledger-svc's population limit; more accounting events are unposted than can be listed"
	}
	if b.Count == 0 {
		return ""
	}
	var named []string
	for _, item := range b.Samples {
		detail := item.Reference + " (" + item.Status
		if item.FailureReason != "" {
			detail += ": " + item.FailureReason
		}
		named = append(named, detail+")")
	}
	msg := fmt.Sprintf("unposted_accounting_events: %d accounting %s accepted before period end not posted to the ledger",
		b.Count, plural(int(b.Count), "event", "events"))
	if len(named) > 0 {
		msg += ": " + strings.Join(named, "; ")
		if int64(len(named)) < b.Count {
			msg += fmt.Sprintf("; and %d more", b.Count-int64(len(named)))
		}
	}
	return msg
}

// bankReconciliationIssues requires, for every bank account of the entity in
// scope, a CERTIFIED, non-superseded reconciliation for a statement dated in
// the period and no more than cutoffDays before its last day.
//
// In scope: ACTIVE or SUSPENDED (a suspended account still holds money)
// accounts that existed by period end, minus those the entity's checklist
// excludes as immaterial (ZS-CONTROL-001 §22 "material accounts"). DRAFT and
// PENDING_VERIFICATION accounts are not operational; CLOSED accounts carry no
// closing date in treasury yet, so they are out.
//
// Why the statement must be dated IN the period: bank-reconciliation-svc
// assigns a run to the period of its statement date (its certification
// checks that period is open), so a 3 November statement belongs to
// November. Why the cut-off: without it, a close could pass on a reconciliation
// a week old while the last statement of the month has not arrived.
// reliedRemovals are the removed subledger controls a close relies on (tracker PC-02b): for each subledger and book,
// the latest removal, unless the control is required again (an active requirement for the same subledger and book).
// removed must be latest removal first.
func reliedRemovals(checklist, removed []domain.CloseRequirement) []domain.RelianceRemovedControl {
	key := func(cr domain.CloseRequirement) string { return cr.Subledger + "\x00" + cr.BookID }
	seen := map[string]bool{}
	for _, cr := range checklist {
		if cr.Kind == domain.CloseRequirementSubledgerControl {
			seen[key(cr)] = true
		}
	}
	out := []domain.RelianceRemovedControl{}
	for _, cr := range removed {
		if cr.Kind != domain.CloseRequirementSubledgerControl || cr.RemovedAt == nil || seen[key(cr)] {
			continue
		}
		seen[key(cr)] = true
		out = append(out, domain.RelianceRemovedControl{RequirementID: cr.RequirementID, Subledger: cr.Subledger,
			BookID: cr.BookID, RemovedAt: cr.RemovedAt.UTC(), RemovedByPrincipalID: cr.RemovedByPrincipalID,
			RemovalReason: cr.RemovalReason})
	}
	return out
}

func bankReconciliationIssues(accounts []domain.BankAccountRef, recon []domain.BankAccountReconStatus,
	checklist []domain.CloseRequirement, fp *domain.FiscalPeriod, cutoffDays int, notBefore *time.Time) ([]string, []domain.RelianceBankRecon, []domain.RelianceBankExclusion) {
	excluded := map[string]domain.CloseRequirement{}
	for _, cr := range checklist {
		if cr.Kind == domain.CloseRequirementBankAccountExclusion {
			excluded[cr.BankAccountID] = cr
		}
	}
	var proofs []domain.RelianceBankRecon
	var waived []domain.RelianceBankExclusion
	status := map[string]domain.BankAccountReconStatus{}
	for _, st := range recon {
		status[st.BankAccountID] = st
	}
	end := fp.PeriodEnd.UTC()
	lastDay := time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, time.UTC)
	earliest := lastDay.AddDate(0, 0, -cutoffDays)

	var issues []string
	for _, a := range accounts {
		if a.AccountStatus != "ACTIVE" && a.AccountStatus != "SUSPENDED" {
			continue
		}
		if a.CreatedAt.After(lastDay.AddDate(0, 0, 1)) {
			continue
		}
		if cr, ok := excluded[a.BankAccountID]; ok {
			waived = append(waived, domain.RelianceBankExclusion{
				BankAccountID: a.BankAccountID, RequirementID: cr.RequirementID, Reason: cr.Reason,
				ApprovedByPrincipalID: cr.CreatedByPrincipalID})
			continue
		}
		name := a.AccountName
		if a.MaskedAccountNumber != "" {
			name += " (" + a.MaskedAccountNumber + ")"
		}
		st := status[a.BankAccountID]
		attempt := ""
		if st.LatestRun != nil && (st.LatestCertified == nil || st.LatestRun.RunID != st.LatestCertified.RunID) {
			attempt = fmt.Sprintf("; the %s run is %s", st.LatestRun.StatementDate, st.LatestRun.Status)
		}
		if st.AmendmentPending {
			issues = append(issues, fmt.Sprintf("bank_reconciliation_amendment_pending: a supersession of a certified reconciliation for %s is awaiting completion; the successor must be certified before close", name))
			continue
		}
		if len(st.ReviewRequiredRunIDs) > 0 {
			issues = append(issues, fmt.Sprintf("bank_reconciliation_review_required: %d downstream reconciliation %s for %s must be reviewed after a supersession (%s)", len(st.ReviewRequiredRunIDs), plural(len(st.ReviewRequiredRunIDs), "run", "runs"), name, strings.Join(st.ReviewRequiredRunIDs, ", ")))
			continue
		}
		if st.LatestCertified == nil {
			if st.LatestRun == nil {
				issues = append(issues, fmt.Sprintf("bank_reconciliation_missing: %s has no reconciliation run for %s", name, fp.PeriodName))
			} else {
				issues = append(issues, fmt.Sprintf("bank_reconciliation_missing: %s has no certified reconciliation for %s%s", name, fp.PeriodName, attempt))
			}
			continue
		}
		certified, err := time.Parse("2006-01-02", st.LatestCertified.StatementDate)
		if err != nil || certified.Before(earliest) {
			issues = append(issues, fmt.Sprintf(
				"bank_reconciliation_stale: latest certified reconciliation for %s is for the %s statement; one dated on or after %s (within %d days of period end) is required%s",
				name, st.LatestCertified.StatementDate, earliest.Format("2006-01-02"), cutoffDays, attempt))
			continue
		}
		if notBefore != nil && (st.LatestCertified.CertifiedAt == nil || !st.LatestCertified.CertifiedAt.After(*notBefore)) {
			issues = append(issues, fmt.Sprintf(
				"bank_reconciliation_not_reperformed: the certified reconciliation for %s (%s statement) predates the reopen at %s; re-certify it before reclosing",
				name, st.LatestCertified.StatementDate, notBefore.UTC().Format(time.RFC3339)))
			continue
		}
		proofs = append(proofs, domain.RelianceBankRecon{
			BankAccountID: a.BankAccountID, RunID: st.LatestCertified.RunID, StatementDate: st.LatestCertified.StatementDate})
	}
	return issues, proofs, waived
}

func gateMode(enforced bool) string {
	if enforced {
		return "enforce"
	}
	return "off"
}

// GetPeriodEvidence — GET /v1/close/periods/{id}/evidence.
//
// Every close of the period (a reopened period closed again has several),
// each with what it relied on. reliance_manifest is the exact signed text:
// sha256 of it is reliance_hash, so anyone holding the signing key can verify
// the record was not altered; reliance is the same content decoded for reading.
func (h *Handler) GetPeriodEvidence(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	fp, err := h.store.GetFiscalPeriod(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, err, "period_not_found")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, fp.LegalEntityID, actionCloseView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	rows, err := h.store.ListCloseEvidence(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, err, "period_not_found")
		return
	}
	out := make([]domain.CloseEvidenceView, 0, len(rows))
	for _, e := range rows {
		view := domain.CloseEvidenceView{CloseEvidence: e, RelianceManifestText: e.RelianceManifest}
		if e.RelianceManifest != "" {
			var rel domain.CloseReliance
			if err := json.Unmarshal([]byte(e.RelianceManifest), &rel); err == nil {
				view.Reliance = &rel
			}
		}
		out = append(out, view)
	}
	writeJSON(w, http.StatusOK, out)
}

// controlKey identifies one required control: the subledger type, and for
// ASSETS the book it reconciles (an asset ledger has one net book value per
// book, and each book is its own control).
type controlKey struct {
	Subledger string
	BookID    string
}

func (k controlKey) label() string {
	if k.BookID != "" {
		return k.Subledger + " (book " + k.BookID + ")"
	}
	return k.Subledger
}

// completenessControls compare counts (covered vs eligible, items found vs
// expected), not a subledger total against a GL control account.
var completenessControls = map[string]bool{
	"DEPRECIATION_COMPLETENESS": true, "INVENTORY_QUANTITY": true, "STOCK_COUNT": true,
}

// completenessFinding states a failed completeness run in its own terms.
// RunSubledgerControl stores these as (found, expected): depreciation as
// (covered, eligible), the inventory checks as (problem count, 0).
func completenessFinding(run domain.SubledgerControlRun) string {
	found, expected := run.SubledgerTotalAmount, run.GLControlBalanceAmount
	switch run.Subledger {
	case "DEPRECIATION_COMPLETENESS":
		return fmt.Sprintf("depreciation posted for %.0f of %.0f eligible assets", found, expected)
	case "INVENTORY_QUANTITY":
		return fmt.Sprintf("%.0f inventory items have a negative quantity on hand", found)
	case "STOCK_COUNT":
		return fmt.Sprintf("%.0f stock-count variances are not approved", found)
	}
	return fmt.Sprintf("found %.0f where %.0f were expected", found, expected)
}

// requiredControls is what an entity's close must prove: the AR/AP baseline
// (ZS-CONTROL-001 §22, every entity) plus the controls its checklist adds.
func requiredControls(checklist []domain.CloseRequirement) []controlKey {
	var out []controlKey
	for _, ledger := range domain.BaselineSubledgerControls {
		out = append(out, controlKey{Subledger: ledger})
	}
	for _, cr := range checklist {
		if cr.Kind == domain.CloseRequirementSubledgerControl {
			out = append(out, controlKey{Subledger: cr.Subledger, BookID: cr.BookID})
		}
	}
	return out
}

// controlFindingKind is how one required control currently stands. It is
// shared by the close-readiness blocker list and the GetCloseBlockingControls
// read, so the two can never disagree about what "blocking" means.
type controlFindingKind int

const (
	controlFindingMatched controlFindingKind = iota
	controlFindingMissing
	controlFindingStale
	controlFindingException
	controlFindingNotAsserted // tracker PC-05 D3: matched, but on totals with no asserted population
)

type controlFinding struct {
	Key   controlKey
	Run   *domain.SubledgerControlRun
	Kind  controlFindingKind
	Issue string
}

// controlFindings requires, for each required control, that the LATEST run
// for the period exists and MATCHED. Only the latest counts: a run that
// matched before further postings landed proves nothing about the books as
// they are now, and an EXCEPTION that was since fixed and re-run is
// superseded rather than blocking forever. An ASSETS run counts only for the
// book it reconciled.
func controlFindings(required []controlKey, runs []domain.SubledgerControlRun, period string, notBefore *time.Time) []controlFinding {
	latest := map[controlKey]domain.SubledgerControlRun{}
	for _, run := range runs {
		key := controlKey{Subledger: run.Subledger, BookID: run.BookID}
		cur, seen := latest[key]
		if !seen || run.RunAt.After(cur.RunAt) ||
			(run.RunAt.Equal(cur.RunAt) && run.ControlRunID > cur.ControlRunID) {
			latest[key] = run
		}
	}
	findings := make([]controlFinding, 0, len(required))
	for _, key := range required {
		run, ok := latest[key]
		f := controlFinding{Key: key}
		if ok {
			r := run
			f.Run = &r
		}
		switch {
		case !ok && completenessControls[key.Subledger]:
			f.Kind = controlFindingMissing
			f.Issue = fmt.Sprintf(
				"subledger_control_not_run: no %s control run for %s; run one (POST /v1/subledger-control/runs) before closing",
				key.label(), period)
		case !ok:
			f.Kind = controlFindingMissing
			f.Issue = fmt.Sprintf(
				"subledger_control_not_run: no %s subledger-to-GL control run for %s; run one (POST /v1/subledger-control/runs) before closing",
				key.label(), period)
		case notBefore != nil && !run.RunAt.After(*notBefore):
			f.Kind = controlFindingStale
			f.Issue = fmt.Sprintf(
				"subledger_control_not_reperformed: the latest %s control run (%s) predates the reopen at %s; re-run it before reclosing",
				key.label(), run.ControlRunID, notBefore.UTC().Format(time.RFC3339))
		case run.Status == "MATCHED" && run.PopulationAssertion != domain.PopulationAsserted:
			// ZS-FIN-CTO-002 D3: a totals-only comparison is a diagnostic, "never certify or satisfy required control".
			f.Kind = controlFindingNotAsserted
			f.Issue = fmt.Sprintf(
				"subledger_control_population_not_asserted: the latest %s control run (%s) matched on live totals with no asserted population (POPULATION_NOT_ASSERTED); it is a diagnostic and cannot satisfy the close",
				key.label(), run.ControlRunID)
		case run.Status == "MATCHED":
			f.Kind = controlFindingMatched
		case run.Engine != nil:
			// Tracker PC-05a: the engine's exception, resolved in the engine (ZS-FIN-CTO-002 D2).
			f.Kind = controlFindingException
			f.Issue = fmt.Sprintf(
				"subledger_control_engine_exception: the %s control (run %s) mirrors engine run %s, which is %s with result %s and population %s; resolve it in financial-control-svc and record the control again",
				key.label(), run.ControlRunID, run.Engine.EngineRunID, run.Engine.LifecycleState, run.Engine.ResultState, run.PopulationAssertion)
		case completenessControls[key.Subledger]:
			f.Kind = controlFindingException
			f.Issue = fmt.Sprintf("subledger_control_exception: %s: %s (run %s)",
				key.label(), completenessFinding(run), run.ControlRunID)
		default:
			f.Kind = controlFindingException
			f.Issue = fmt.Sprintf(
				"subledger_control_exception: %s subledger total %.2f does not agree with GL control account %s balance %.2f (difference %.2f; run %s)",
				key.label(), run.SubledgerTotalAmount, run.ControlAccountCode, run.GLControlBalanceAmount, run.DifferenceAmount, run.ControlRunID)
		}
		findings = append(findings, f)
	}
	return findings
}

// requiredControlIssues renders controlFindings into the two things the
// close-readiness check returns: the blocker messages and the runs that
// actually matched.
func requiredControlIssues(required []controlKey, runs []domain.SubledgerControlRun, period string, notBefore *time.Time) ([]string, []domain.RelianceControlRun) {
	var issues []string
	var matched []domain.RelianceControlRun
	for _, f := range controlFindings(required, runs, period, notBefore) {
		if f.Kind == controlFindingMatched {
			matched = append(matched, domain.RelianceControlRun{
				Subledger: f.Key.Subledger, BookID: f.Key.BookID,
				ControlRunID: f.Run.ControlRunID, RunAt: f.Run.RunAt})
			continue
		}
		issues = append(issues, f.Issue)
	}
	return issues, matched
}

// plural picks the singular or plural wording for a count. These strings are
// rendered verbatim in the console's blocking-issue list, and "1 journals are
// in PENDING status" is the kind of detail that makes a careful message read as
// generated noise.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// signEvidence produces the HMAC over the trial balance hash.
//
// The key used to be the tenant ID. A tenant ID is not a secret — it travels in
// the X-Tenant-Id header of every request, sits in the console's URLs, and is
// printed in this service's own responses — so anyone who had ever seen a
// request could forge a signature over any trial balance they liked. A field
// named `signature`, stored beside the hash it covers, states that the evidence
// is attributable and tamper-evident; keyed with a public value it stated
// something untrue, which is worse than storing no signature at all.
//
// The key now comes from CLOSE_SIGNING_KEY and the service refuses to start
// without one (see cmd/server), so this can never silently fall back to
// something guessable.
func (h *Handler) signEvidence(ctx context.Context, hash []byte) (signature, keyID string, err error) {
	if h.signer == nil {
		return "", "", errors.New(string(domain.ErrSigningKeyUnavailable))
	}
	return h.signer.Sign(ctx, hash)
}

// EvidenceSigner signs evidence hashes and verifies them by key id (internal/signing.Ring).
type EvidenceSigner interface {
	Sign(ctx context.Context, hash []byte) (signature, keyID string, err error)
	Verify(hash []byte, signature, keyID string) (valid, keyKnown bool)
}

// LegacySigningKid is the key id of evidence signed before key ids were recorded, unless WithSigner names another.
const LegacySigningKid = "legacy"

// WithSigner installs the evidence key ring. legacyKid is the id under which the ring holds the HMAC key that signed
// evidence recorded without a key id; empty keeps LegacySigningKid. A nil signer refuses to sign.
func (h *Handler) WithSigner(s EvidenceSigner, legacyKid string) *Handler {
	h.signer = s
	if legacyKid != "" {
		h.legacyKid = legacyKid
	}
	return h
}

// hmacSigner is the HMAC-only signer New builds from a key (tests, and callers that have not moved to WithSigner).
type hmacSigner struct{ key []byte }

func legacyHMACSigner(key []byte) EvidenceSigner {
	if len(key) == 0 {
		return nil
	}
	return hmacSigner{key: key}
}

func (s hmacSigner) Sign(_ context.Context, hash []byte) (string, string, error) {
	mac := hmac.New(sha256.New, s.key)
	mac.Write(hash)
	return hex.EncodeToString(mac.Sum(nil)), LegacySigningKid, nil
}

func (s hmacSigner) Verify(hash []byte, signature, keyID string) (bool, bool) {
	if keyID != LegacySigningKid {
		return false, false
	}
	want, _, _ := s.Sign(context.Background(), hash)
	return hmac.Equal([]byte(want), []byte(signature)), true
}

// ── Helpers ──────────────────────────────────────────────────────────────────────

// writeReadinessErr reports a dependency that could not be queried. Always 503
// and always a refusal: a close is never allowed to proceed on an unchecked
// dependency.
func (h *Handler) writeReadinessErr(w http.ResponseWriter, err error) {
	if errors.Is(err, domain.ErrPostingBacklogForbidden) {
		writeError(w, http.StatusForbidden, "posting_backlog_not_permitted", string(domain.ErrPostingBacklogForbidden)+"; close blocked")
		return
	}
	if errors.Is(err, domain.ErrTreasuryCloseBlockersForbidden) {
		writeError(w, http.StatusForbidden, "treasury_close_blockers_not_permitted", string(domain.ErrTreasuryCloseBlockersForbidden)+"; close blocked")
		return
	}
	if errors.Is(err, domain.ErrLedgerPageTruncated) {
		writeError(w, http.StatusServiceUnavailable, "ledger_page_truncated", string(domain.ErrLedgerPageTruncated))
		return
	}
	writeError(w, http.StatusServiceUnavailable, "readiness_check_failed", err.Error()+" — close blocked")
}

// writeStoreErr maps a store failure to the status it actually means. A missing
// tenant scope is the caller's request being wrong (401) and an unknown period
// is a 404; neither is the database being down, and both used to answer 503.
func (h *Handler) writeStoreErr(w http.ResponseWriter, err error, notFoundCode string) {
	switch {
	case errors.Is(err, domain.ErrFiscalPeriodNotFound):
		writeError(w, http.StatusNotFound, notFoundCode, "")
	case errors.Is(err, domain.ErrIdentityMissing), errors.Is(err, domain.ErrTenantScopeMissing):
		writeError(w, http.StatusUnauthorized, "tenant_scope_missing", string(domain.ErrTenantScopeMissing))
	case errors.Is(err, domain.ErrIdempotencyKeyConflict):
		writeError(w, http.StatusConflict, "idempotency_key_conflict", err.Error())
	default:
		h.log.Error("store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
	}
}

// correlated is the request's context carrying its correlation id for the events the store writes with a change
// (tracker PC-03): the caller's X-Correlation-ID, or fallback (the business key the command already uses) when the
// caller sent none.
func correlated(r *http.Request, fallback string) context.Context {
	return correlatedFrom(r.Context(), r, fallback)
}

// correlatedFrom is correlated on a context the handler has already extended (withIfMatch).
func correlatedFrom(ctx context.Context, r *http.Request, fallback string) context.Context {
	id := strings.TrimSpace(r.Header.Get("X-Correlation-ID"))
	if id == "" {
		id = fallback
	}
	return svcmiddleware.WithCorrelationID(ctx, id)
}

// requireTenant reads the caller's verified tenant scope from X-Tenant-Id, set
// by the gateway's ForwardAuth step alongside X-Principal-Id. A request without
// one never passed verification and is refused rather than served under a
// tenant it names itself.
func (h *Handler) requireTenant(w http.ResponseWriter, r *http.Request) (string, bool) {
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	if tenantID == "" {
		writeError(w, http.StatusUnauthorized, "tenant_scope_missing", string(domain.ErrTenantScopeMissing))
		return "", false
	}
	return tenantID, true
}

func (h *Handler) requirePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		writeError(w, http.StatusUnauthorized, "identity_missing", string(domain.ErrIdentityMissing))
		return "", false
	}
	return principalID, true
}

func (h *Handler) writeAuthzErr(w http.ResponseWriter, err error) {
	if errors.Is(err, domain.ErrAuthorizationDenied) {
		writeError(w, http.StatusForbidden, "forbidden", err.Error())
	} else {
		writeError(w, http.StatusServiceUnavailable, "authz_unavailable", err.Error())
	}
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error_code":    code,
		"error_message": msg,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func derefTime(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// requireIdempotencyKey reads the Idempotency-Key a command that creates an
// aggregate must carry (ZS-SVC-B-001 §22: "Mandatory for I2–I4 accounting
// writes"). Without one a retried create after a lost response is a second
// accrual, schedule, rule or revaluation run.
// withIfMatch returns the request context carrying the schedule version the caller sent as If-Match ("3", W/"3" or 3), for
// expected_version (tracker ID-01). A missing or unreadable header carries nothing, and the store then answers 428: the check is made
// inside the command's transaction, after an Idempotency-Key replay is answered, so a retry is never refused for an old version.
func withIfMatch(r *http.Request) context.Context {
	v := strings.TrimSpace(r.Header.Get("If-Match"))
	v = strings.Trim(strings.TrimPrefix(v, "W/"), "\"")
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 1 {
		return r.Context()
	}
	return domain.WithExpectedVersion(r.Context(), n)
}

func requireIdempotencyKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" {
		writeError(w, http.StatusBadRequest, "idempotency_key_required", string(domain.ErrIdempotencyKeyRequired))
		return "", false
	}
	if len(key) > 255 {
		writeError(w, http.StatusBadRequest, "invalid_idempotency_key", "Idempotency-Key must be at most 255 characters")
		return "", false
	}
	return key, true
}

// requestFingerprint is the §22 "request fingerprint retained" with a claim:
// sha256 of the decoded request re-encoded (struct field order and sorted map
// keys make it deterministic), so whitespace or key order in the original
// body does not turn a genuine retry into a conflict.
func requestFingerprint(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		// Every request type here is plain data; unreachable in practice, and
		// a constant would make every body "the same request".
		b = []byte(uuid.NewString())
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// writeCreateResult answers a claim-protected create: 201 for the first use
// of the key, 200 with the original resource for a replay.
func writeCreateResult(w http.ResponseWriter, replay bool, v any) {
	if replay {
		writeJSON(w, http.StatusOK, v)
		return
	}
	writeJSON(w, http.StatusCreated, v)
}

// writeClaimErr maps the claim failures every claim-protected create shares;
// false means err is something else for the caller to map.
func writeClaimErr(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, domain.ErrIdempotencyKeyConflict):
		writeError(w, http.StatusConflict, "idempotency_key_conflict", err.Error())
	case errors.Is(err, domain.ErrIdempotencyKeyRequired):
		writeError(w, http.StatusBadRequest, "idempotency_key_required", string(domain.ErrIdempotencyKeyRequired))
	default:
		return false
	}
	return true
}

// writeSelfApproval answers a maker-checker refusal. Same code as a
// self-approved reopen, so a client handles every SoD refusal one way.
func writeSelfApproval(w http.ResponseWriter) {
	writeError(w, http.StatusForbidden, "self_approval_forbidden", string(domain.ErrSelfApproval))
}

// chartIndex reads the tenant's chart of accounts once and indexes it by
// code. ACC-09 approval, ACC-10 calculation and ACC-17 validation each check
// every account they name; one listing per command replaces a GL round trip
// per driver, item or crosswalk entry (an opening balance batch runs to
// thousands). general-ledger-svc authorizes the listing exactly as it does a
// single-account read.
func (h *Handler) chartIndex(ctx context.Context, tenantID, principalID string) (map[string]clients.ChartOfAccountsEntry, error) {
	accounts, err := h.clients.ListChartOfAccounts(ctx, tenantID, principalID)
	if err != nil {
		return nil, err
	}
	byCode := make(map[string]clients.ChartOfAccountsEntry, len(accounts))
	for _, a := range accounts {
		byCode[a.AccountCode] = a
	}
	return byCode, nil
}

// maxRequestBytes caps a JSON request body. A bare json.Decoder reads until EOF,
// so without this a single request can make the service allocate whatever the
// client is willing to send -- no auth needed, and nothing in the metrics to
// distinguish it from load.
const maxRequestBytes = 256 << 10 // 256 KiB

// decodeJSON reads a size-capped JSON body, answering 413 rather than 400 when
// the cap is what stopped it: "too large" and "malformed" are different faults
// and a caller can only act on the difference.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return false
	}
	return true
}
