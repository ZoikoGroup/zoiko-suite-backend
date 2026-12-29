package domain

import (
	"context"
	"time"
)

type FiscalPeriod struct {
	FiscalPeriodID     string     `json:"fiscal_period_id"`
	TenantID           string     `json:"tenant_id"`
	LegalEntityID      string     `json:"legal_entity_id"`
	PeriodName         string     `json:"period_name"`
	PeriodStart        time.Time  `json:"period_start"`
	PeriodEnd          time.Time  `json:"period_end"`
	CloseStatus        string     `json:"close_status"` // see period_state.go
	CloseLockedAt      *time.Time `json:"close_locked_at,omitempty"`
	EvidenceDocumentID *string    `json:"evidence_document_id,omitempty"`
	// Set while AUTHORIZED_REOPEN (migration 000018).
	ReopenedAt      *time.Time `json:"reopened_at,omitempty"`
	ReopenExpiresAt *time.Time `json:"reopen_expires_at,omitempty"`
}

// PeriodReopenEvent is a permanent, append-only record that a LOCKED period
// was reopened, and why — ACC-14 invariant #6: "reopen is explicit, scoped,
// approved and evidenced." Never updated or deleted (database-enforced, see
// migration 000003).
type PeriodReopenEvent struct {
	ReopenEventID         string    `json:"reopen_event_id"`
	TenantID              string    `json:"tenant_id"`
	FiscalPeriodID        string    `json:"fiscal_period_id"`
	Reason                string    `json:"reason"`
	ReopenedByPrincipalID string    `json:"reopened_by_principal_id"`
	ReopenedAt            time.Time `json:"reopened_at"`
}

type ReopenPeriodRequest struct {
	Reason string `json:"reason"`
}

// SubledgerControlRun is ACC-06's real subledger-to-GL reconciliation
// record — a genuine balance comparison between a subledger's own total
// and its GL control account, not an existence-count of open items. See
// migration 000004's doc comment for why the run and its exception
// outcome are one row, not two separately-lifecycled objects.
type SubledgerControlRun struct {
	ControlRunID  string `json:"control_run_id"`
	TenantID      string `json:"tenant_id"`
	LegalEntityID string `json:"legal_entity_id"`
	FiscalPeriod  string `json:"fiscal_period"`
	Subledger     string `json:"subledger"` // AP | AR | ASSETS | DEPRECIATION_COMPLETENESS | INVENTORY_QUANTITY | INVENTORY_VALUE | PROJECT_REVENUE | STOCK_COUNT
	// BookID is the asset book an ASSETS run proved (e.g. STATUTORY); empty
	// for every other subledger. Migration 000015.
	BookID                 string    `json:"book_id,omitempty"`
	ControlAccountCode     string    `json:"control_account_code"`
	SubledgerTotalAmount   float64   `json:"subledger_total_amount"`
	GLControlBalanceAmount float64   `json:"gl_control_balance_amount"`
	DifferenceAmount       float64   `json:"difference_amount"`
	Status                 string    `json:"status"` // MATCHED | EXCEPTION
	RunAt                  time.Time `json:"run_at"`
	RunByPrincipalID       string    `json:"run_by_principal_id"`

	// CertificationStatus and the fields below are migration 000025's ACC-06
	// governance layer (SPEC_DEVIATIONS A1). Status above is the run's own
	// immutable finding; CertificationStatus is a separate fact layered on
	// top — "has a human signed off this period's control is reliable" —
	// nil until CertifyControl or RejectControl runs.
	CertificationStatus    *string    `json:"certification_status,omitempty"` // CERTIFIED | FAILED
	CertifiedAt            *time.Time `json:"certified_at,omitempty"`
	CertifiedByPrincipalID *string    `json:"certified_by_principal_id,omitempty"`
	CertificationNote      string     `json:"certification_note,omitempty"`

	// ReperformanceOfRunID names the run this one re-performed (ReperformControl, tracker PC-04, migration 000034); empty for
	// a run started on its own. A run that another run names is REPERFORMED: it can no longer be certified or reperformed.
	ReperformanceOfRunID string `json:"reperformance_of_run_id,omitempty"`

	// PopulationAssertion (tracker PC-05 D3, migration 000036) says whether the run compared asserted, cut-off populations.
	// Every run ACC-06 measures today compares live totals or live counts, so it is PopulationNotAsserted: a diagnostic that
	// can be read, rejected or reperformed, never certified, and never satisfies a required control at close.
	PopulationAssertion string `json:"population_assertion"`

	// Engine (tracker PC-05a, migration 000037) is set when the run mirrors a ZS-CONTROL engine run (AP: FIN-CTRL-002, AR:
	// FIN-CTRL-001): the engine run, its states when it was recorded and references to its frozen populations. Such a run
	// is never certified, rejected or reperformed in ACC-06; the close relies on the engine's certification, read again
	// live at hard close.
	Engine *EngineProjection `json:"engine,omitempty"`
	// EngineReasons are why an engine projection is EXCEPTION or not asserted (not stored; derived when it is recorded).
	EngineReasons []string `json:"engine_reasons,omitempty"`
}

// PopulationNotAsserted labels a control run measured without an asserted population (ZS-FIN-CTO-002 D3: "Keep existing
// total comparison only as diagnostic marked POPULATION_NOT_ASSERTED, never certify or satisfy required control").
const PopulationNotAsserted = "POPULATION_NOT_ASSERTED"

// PopulationAsserted is the only label that lets a run be certified or satisfy a required control. Nothing records it yet:
// it is for a run projected from the ZS-CONTROL engine's frozen population (tracker PC-05 D1/D2), and migration 000036's
// CHECK admits only PopulationNotAsserted until that projection exists. Anything else, including an empty label, is
// treated as not asserted.
const PopulationAsserted = "POPULATION_ASSERTED"

// ControlStartBlock is the rule a new run of a control for a period must pass (ACC-06, tracker PC-04): it is refused while
// the control's latest run for that period is an EXCEPTION that was not reperformed. Unresolved, its exception must be
// resolved first, even after the run was rejected (FAILED): a rejection records that the control failed, it does not
// explain the break, so it cannot be followed by a fresh run that quietly passes. Resolved and not yet certified or
// rejected, that run is reperformed rather than superseded by a fresh one. So a break is never cleared by running the
// control again until it matches. latest is nil when the control has no run for the period.
func ControlStartBlock(latest *SubledgerControlRun, exc *ControlException, reperformed bool) error {
	if latest == nil || latest.Status != "EXCEPTION" || reperformed {
		return nil
	}
	if exc != nil && exc.Status != ControlExceptionStatusResolved {
		return ErrControlHasUnresolvedException
	}
	if latest.CertificationStatus != nil {
		return nil // certified with its break resolved, or rejected and since resolved: a new run is a new attempt
	}
	return ErrControlRequiresReperformance
}

// ControlReperformBlock is ReperformControl's rule (tracker PC-04): only the control's latest run for the period
// (latestID), not yet certified, failed or reperformed, and, when it found an exception, only once that is resolved.
func ControlReperformBlock(run *SubledgerControlRun, latestID string, exc *ControlException, reperformed bool) error {
	switch {
	case run.Engine != nil:
		// Tracker PC-05a: the engine reperforms its own runs (ZS-FIN-CTO-002 D2); ACC-06 records the successor's projection.
		return ErrControlEngineOwnsLifecycle
	case run.CertificationStatus != nil:
		return ErrControlAlreadyCertified
	case reperformed:
		return ErrControlAlreadyReperformed
	case run.ControlRunID != latestID:
		return ErrControlRunNotLatest
	case run.Status == "EXCEPTION" && exc != nil && exc.Status != ControlExceptionStatusResolved:
		return ErrControlHasUnresolvedException
	}
	return nil
}

// Control exception lifecycle states (ACC-06's state model for an
// EXCEPTION run's resolution workflow).
const (
	ControlExceptionStatusOpen     = "OPEN"
	ControlExceptionStatusAssigned = "ASSIGNED"
	ControlExceptionStatusResolved = "RESOLVED"
)

// ControlExceptionCertificationCertified/Failed are SubledgerControlRun's
// CertificationStatus values — ACC-06's "Certified or Failed" terminal
// split.
const (
	ControlCertificationCertified = "CERTIFIED"
	ControlCertificationFailed    = "FAILED"
)

// ControlException is the companion row a run that lands EXCEPTION gets:
// its own resolution workflow, with a real owner and a real recorded
// approval — the exact gap SPEC_DEVIATIONS A1 names ("a break is 'resolved'
// by running the control again until it matches; no resolution, owner or
// approval is recorded").
type ControlException struct {
	ControlExceptionID    string     `json:"control_exception_id"`
	TenantID              string     `json:"tenant_id"`
	ControlRunID          string     `json:"control_run_id"`
	LegalEntityID         string     `json:"legal_entity_id"`
	FiscalPeriod          string     `json:"fiscal_period"`
	Subledger             string     `json:"subledger"`
	BookID                string     `json:"book_id,omitempty"`
	Status                string     `json:"status"` // OPEN | ASSIGNED | RESOLVED
	AssignedToPrincipalID string     `json:"assigned_to_principal_id,omitempty"`
	AssignedAt            *time.Time `json:"assigned_at,omitempty"`
	ResolutionNote        string     `json:"resolution_note,omitempty"`
	ResolvedAt            *time.Time `json:"resolved_at,omitempty"`
	ResolvedByPrincipalID string     `json:"resolved_by_principal_id,omitempty"`
	CreatedAt             time.Time  `json:"created_at"`
}

type AssignExceptionRequest struct {
	AssignedToPrincipalID string `json:"assigned_to_principal_id"`
}

// RecordResolutionRequest is RecordResolution's body: a real resolution
// note is mandatory, not optional evidence (ACC-06's own evidence/lineage
// requirement: "matching evidence, exceptions and approver").
type RecordResolutionRequest struct {
	ResolutionNote string `json:"resolution_note"`
}

// CertifyControlRequest/RejectControlRequest act on one specific run, named
// by the URL's {id} — not resolved from a scope — so the certifier is
// always certifying (or failing) the exact finding they looked at.
type CertifyControlRequest struct {
	Note string `json:"note,omitempty"`
}

type RejectControlRequest struct {
	Reason string `json:"reason"`
}

// Close blocking reasons for GetCloseBlockingControls. They mirror the
// three ways the close-readiness check treats a required control as not
// proven: never run, run but still carrying an unresolved exception, or
// stale after a reopen (the run predates the reopen, so it proves nothing
// about the reopened books).
const (
	CloseBlockingReasonNoRun               = "NO_CONTROL_RUN"
	CloseBlockingReasonUnresolvedException = "UNRESOLVED_EXCEPTION"
	CloseBlockingReasonNotReperformed      = "NOT_REPERFORMED"
	// CloseBlockingReasonPopulationNotAsserted (tracker PC-05 D3): the latest run matched, but on totals alone.
	CloseBlockingReasonPopulationNotAsserted = "POPULATION_NOT_ASSERTED"
	// CloseBlockingReasonEngineNotReliable (tracker PC-05a): the latest run mirrors an engine run the close cannot rely on
	// now (not certified, changed, superseded, or the engine could not be asked).
	CloseBlockingReasonEngineNotReliable = "ENGINE_NOT_RELIABLE"
)

// CloseBlockingControl is one required SUBLEDGER_CONTROL that is currently
// keeping the entity's close from being proven, with the latest finding and
// (when one exists) its resolution workflow. GetCloseBlockingControls is the
// read contract behind this; the classification reuses the same
// requiredControlIssues logic the close itself runs.
type CloseBlockingControl struct {
	RequirementID string `json:"requirement_id,omitempty"`
	LegalEntityID string `json:"legal_entity_id"`
	Subledger     string `json:"subledger"`
	BookID        string `json:"book_id,omitempty"`
	// Baseline is true for the AR/AP controls every entity must prove even
	// though they are not checklist rows (and therefore cannot be removed).
	Baseline         bool                 `json:"baseline"`
	BlockingReason   string               `json:"blocking_reason"`
	Issue            string               `json:"issue"`
	LatestRun        *SubledgerControlRun `json:"latest_run,omitempty"`
	ControlException *ControlException    `json:"control_exception,omitempty"`
}

// VarianceBreakdown is the arithmetic half of ExplainVariance: the two totals
// that produced the finding, their difference, and the tolerance the run was
// judged against.
type VarianceBreakdown struct {
	SubledgerTotalAmount   float64 `json:"subledger_total_amount"`
	GLControlBalanceAmount float64 `json:"gl_control_balance_amount"`
	DifferenceAmount       float64 `json:"difference_amount"`
	ToleranceAmount        float64 `json:"tolerance_amount"`
	WithinTolerance        bool    `json:"within_tolerance"`
}

// VarianceExplanation is ACC-06's ExplainVariance query: the run, why it
// found what it found, and — for an EXCEPTION run — the exception's complete
// resolution trail (who was assigned, who resolved it, when, and the note).
type VarianceExplanation struct {
	ControlRun          *SubledgerControlRun `json:"control_run"`
	DifferenceBreakdown VarianceBreakdown    `json:"difference_breakdown"`
	ControlException    *ControlException    `json:"control_exception,omitempty"`
}

type RunSubledgerControlRequest struct {
	LegalEntityID            string `json:"legal_entity_id"`
	FiscalPeriod             string `json:"fiscal_period"`
	Subledger                string `json:"subledger"` // AP | AR | ASSETS
	ControlAccountMappingKey string `json:"control_account_mapping_key"`
	// BookID is required only when Subledger is ASSETS — see
	// ErrBookIDRequiredForAssets.
	BookID string `json:"book_id,omitempty"`
	// Source (tracker PC-05a) is ENGINE (the default for AP and AR: the run mirrors the ZS-CONTROL engine's run) or
	// TOTALS_DIAGNOSTIC (ACC-06 measures live totals itself, POPULATION_NOT_ASSERTED). Other subledgers are always
	// measured by ACC-06.
	Source string `json:"source,omitempty"`
	// EngineRunID names the engine run to mirror; empty takes the engine's current run for the entity and period.
	EngineRunID string `json:"engine_run_id,omitempty"`
}

// Control run sources (tracker PC-05a).
const (
	ControlSourceEngine           = "ENGINE"
	ControlSourceTotalsDiagnostic = "TOTALS_DIAGNOSTIC"
)

// Accrual schedule lifecycle states (ACC-07's state model, verbatim from
// spec: "Draft -> PendingApproval -> Approved -> Active ->
// Completed/Cancelled/Superseded").
const (
	AccrualStatusDraft           = "DRAFT"
	AccrualStatusPendingApproval = "PENDING_APPROVAL"
	AccrualStatusApproved        = "APPROVED"
	AccrualStatusActive          = "ACTIVE"
	AccrualStatusCompleted       = "COMPLETED"
	AccrualStatusCancelled       = "CANCELLED"
)

// AccrualSchedule is ACC-07's own authority — "AccrualSchedule, basis/
// evidence, recognition instances and reversal plan," explicitly never
// "Direct ledger writes": recognition posts through general-ledger-svc's
// own Create/Validate/Post journal lifecycle, the same as every other
// caller, rather than this service writing ledger tables itself.
type AccrualSchedule struct {
	ScheduleID        string  `json:"schedule_id"`
	TenantID          string  `json:"tenant_id"`
	LegalEntityID     string  `json:"legal_entity_id"`
	Description       string  `json:"description"`
	PolicyVersion     string  `json:"policy_version"`
	TotalAmount       float64 `json:"total_amount"`
	StartFiscalPeriod string  `json:"start_fiscal_period"` // 'YYYY-MM'
	PeriodCount       int     `json:"period_count"`
	DebitAccountCode  string  `json:"debit_account_code"`
	CreditAccountCode string  `json:"credit_account_code"`
	Status            string  `json:"status"`

	// CurrencyCode is the ISO 4217 currency this schedule's recognition journals are is booked in. ACC-03 makes
	// currency a caller-supplied journal input and general-ledger-svc refuses
	// a journal without one. Service-local until a REF-02 Currency Registry
	// exists; "" only on a row written before migration 000022, which cannot
	// post until one is set (SPEC_DEVIATIONS A13).
	CurrencyCode string `json:"currency_code,omitempty"`

	CreatedAt              time.Time  `json:"created_at"`
	CreatedByPrincipalID   string     `json:"created_by_principal_id"`
	SubmittedAt            *time.Time `json:"submitted_at,omitempty"`
	SubmittedByPrincipalID *string    `json:"submitted_by_principal_id,omitempty"`
	ApprovedAt             *time.Time `json:"approved_at,omitempty"`
	ApprovedByPrincipalID  *string    `json:"approved_by_principal_id,omitempty"`
	CancelledAt            *time.Time `json:"cancelled_at,omitempty"`
	CancelledByPrincipalID *string    `json:"cancelled_by_principal_id,omitempty"`
	// Version is advanced by the database on every change (migration 000032); send it as If-Match to amend, modify, cancel or terminate.
	Version int64 `json:"version"`
	// ScheduleVersion is the version of the schedule's terms (total_amount, period_count): 1 at creation, +1 for each approved
	// amendment (migration 000035, tracker PC-06). Unlike Version it does not move on a status change.
	ScheduleVersion int `json:"schedule_version"`
}

type CreateAccrualRequest struct {
	LegalEntityID     string  `json:"legal_entity_id"`
	Description       string  `json:"description"`
	PolicyVersion     string  `json:"policy_version"`
	TotalAmount       float64 `json:"total_amount"`
	StartFiscalPeriod string  `json:"start_fiscal_period"`
	PeriodCount       int     `json:"period_count"`
	DebitAccountCode  string  `json:"debit_account_code"`
	CreditAccountCode string  `json:"credit_account_code"`
	CurrencyCode      string  `json:"currency_code"`
}

// AmendFutureScheduleRequest requests new terms for an accrual schedule. It changes nothing until a second person approves
// it (tracker PC-06); Reason is required, it is the evidence of why the estimate changed.
type AmendFutureScheduleRequest struct {
	TotalAmount float64 `json:"total_amount"`
	PeriodCount int     `json:"period_count"`
	Reason      string  `json:"reason"`
	// ChangeClass is required (ESTIMATE_CHANGE) to amend a schedule that has recognized periods (PC-06a).
	ChangeClass string `json:"change_class,omitempty"`
}

// RecognitionInstance is ACC-07's permanent evidence that one period of an
// accrual schedule was recognized — see migration 000005's doc comment for
// why it is append-only and unique per (schedule_id, fiscal_period).
type RecognitionInstance struct {
	RecognitionInstanceID   string    `json:"recognition_instance_id"`
	TenantID                string    `json:"tenant_id"`
	ScheduleID              string    `json:"schedule_id"`
	FiscalPeriod            string    `json:"fiscal_period"`
	RecognizedAmount        float64   `json:"recognized_amount"`
	JournalID               string    `json:"journal_id"`
	RecognizedAt            time.Time `json:"recognized_at"`
	RecognizedByPrincipalID string    `json:"recognized_by_principal_id"`
	// ScheduleVersion is the schedule version whose terms the amount was computed from (migration 000035).
	ScheduleVersion int `json:"schedule_version"`
}

type RunAccrualRecognitionRequest struct {
	FiscalPeriod string `json:"fiscal_period"`
}

// RecognitionReversal is ACC-07's own closure of its "Auto-reversal
// duplicates" negative path — permanent evidence that one recognized
// instance was reversed, and (via migration 000012's
// UNIQUE(recognition_instance_id)) that it was reversed exactly once.
// Append-only, same doctrine as RecognitionInstance itself.
type RecognitionReversal struct {
	RecognitionReversalID string    `json:"recognition_reversal_id"`
	TenantID              string    `json:"tenant_id"`
	ScheduleID            string    `json:"schedule_id"`
	RecognitionInstanceID string    `json:"recognition_instance_id"`
	ReversingJournalID    string    `json:"reversing_journal_id"`
	Reason                string    `json:"reason"`
	ReversedAt            time.Time `json:"reversed_at"`
	ReversedByPrincipalID string    `json:"reversed_by_principal_id"`
}

type ReverseAccrualRecognitionRequest struct {
	Reason string `json:"reason"`
}

// Prepayment schedule lifecycle states (ACC-08's state model, verbatim
// from spec: "Draft -> Approved -> Active ->
// Completed/Terminated/Superseded"). No PendingApproval step in this
// state model, unlike ACC-07 — Approve acts directly on DRAFT.
const (
	PrepaymentStatusDraft      = "DRAFT"
	PrepaymentStatusApproved   = "APPROVED"
	PrepaymentStatusActive     = "ACTIVE"
	PrepaymentStatusCompleted  = "COMPLETED"
	PrepaymentStatusTerminated = "TERMINATED"
)

const (
	TerminationTreatmentWriteOff           = "WRITE_OFF"
	TerminationTreatmentRecognizeRemaining = "RECOGNIZE_REMAINING"
)

// PrepaymentSchedule is ACC-08's own authority — "RecognitionSchedule,
// remaining balance, period recognition instances and schedule versions,"
// explicitly never "Direct ledger writes." Economically the mirror of
// ACC-07's AccrualSchedule: recognizes an already-paid prepaid asset into
// expense over time, rather than a not-yet-paid liability.
type PrepaymentSchedule struct {
	ScheduleID        string  `json:"schedule_id"`
	TenantID          string  `json:"tenant_id"`
	LegalEntityID     string  `json:"legal_entity_id"`
	Description       string  `json:"description"`
	TotalAmount       float64 `json:"total_amount"`
	StartFiscalPeriod string  `json:"start_fiscal_period"`
	PeriodCount       int     `json:"period_count"`
	DebitAccountCode  string  `json:"debit_account_code"`
	CreditAccountCode string  `json:"credit_account_code"`
	Status            string  `json:"status"`

	// CurrencyCode is the ISO 4217 currency this schedule's recognition and termination journals are is booked in. ACC-03 makes
	// currency a caller-supplied journal input and general-ledger-svc refuses
	// a journal without one. Service-local until a REF-02 Currency Registry
	// exists; "" only on a row written before migration 000022, which cannot
	// post until one is set (SPEC_DEVIATIONS A13).
	CurrencyCode string `json:"currency_code,omitempty"`

	CreatedAt                 time.Time  `json:"created_at"`
	CreatedByPrincipalID      string     `json:"created_by_principal_id"`
	ApprovedAt                *time.Time `json:"approved_at,omitempty"`
	ApprovedByPrincipalID     *string    `json:"approved_by_principal_id,omitempty"`
	TerminatedAt              *time.Time `json:"terminated_at,omitempty"`
	TerminatedByPrincipalID   *string    `json:"terminated_by_principal_id,omitempty"`
	TerminationReason         *string    `json:"termination_reason,omitempty"`
	TerminationFinalTreatment *string    `json:"termination_final_treatment,omitempty"`
	// Version is advanced by the database on every change (migration 000032); send it as If-Match to amend, modify, cancel or terminate.
	Version int64 `json:"version"`
	// ScheduleVersion: see AccrualSchedule.ScheduleVersion.
	ScheduleVersion int `json:"schedule_version"`
}

type CreatePrepaymentRequest struct {
	LegalEntityID     string  `json:"legal_entity_id"`
	Description       string  `json:"description"`
	TotalAmount       float64 `json:"total_amount"`
	StartFiscalPeriod string  `json:"start_fiscal_period"`
	PeriodCount       int     `json:"period_count"`
	DebitAccountCode  string  `json:"debit_account_code"`
	CreditAccountCode string  `json:"credit_account_code"`
	CurrencyCode      string  `json:"currency_code"`
}

// ModifyFutureScheduleRequest requests new terms for a prepayment schedule; see AmendFutureScheduleRequest.
type ModifyFutureScheduleRequest struct {
	TotalAmount float64 `json:"total_amount"`
	PeriodCount int     `json:"period_count"`
	Reason      string  `json:"reason"`
	ChangeClass string  `json:"change_class,omitempty"`
}

// Schedule kinds and amendment states (migration 000035, tracker PC-06).
const (
	ScheduleKindAccrual    = "ACCRUAL"
	ScheduleKindPrepayment = "PREPAYMENT"

	AmendmentStatusPendingApproval = "PENDING_APPROVAL"
	AmendmentStatusApproved        = "APPROVED"
	AmendmentStatusRejected        = "REJECTED"
)

// ScheduleAmendment is one requested change of an accrual (ACC-07 AmendFutureSchedule) or prepayment (ACC-08
// ModifyFutureSchedule) schedule's terms. ACC-08 §11: "Material manual schedule changes require independent approval"; the
// schedule keeps its terms until a principal other than the requester approves. The approved amendments of a schedule are
// its version history (ExplainScheduleVersion): version N+1 is the amendment whose ResultingScheduleVersion is N+1.
type ScheduleAmendment struct {
	AmendmentID              string     `json:"amendment_id"`
	TenantID                 string     `json:"tenant_id"`
	LegalEntityID            string     `json:"legal_entity_id"`
	ScheduleKind             string     `json:"schedule_kind"`
	ScheduleID               string     `json:"schedule_id"`
	Status                   string     `json:"status"`
	Reason                   string     `json:"reason"`
	FromScheduleVersion      int        `json:"from_schedule_version"`
	PreviousTotalAmount      float64    `json:"previous_total_amount"`
	PreviousPeriodCount      int        `json:"previous_period_count"`
	TotalAmount              float64    `json:"total_amount"`
	PeriodCount              int        `json:"period_count"`
	ProposedByPrincipalID    string     `json:"proposed_by_principal_id"`
	ProposedAt               time.Time  `json:"proposed_at"`
	DecidedByPrincipalID     *string    `json:"decided_by_principal_id,omitempty"`
	DecidedAt                *time.Time `json:"decided_at,omitempty"`
	DecisionReason           *string    `json:"decision_reason,omitempty"`
	ResultingScheduleVersion *int       `json:"resulting_schedule_version,omitempty"`

	// ChangeClass says why the terms change (ChangeClass*); after recognition began only ESTIMATE_CHANGE is re-spread (PC-06a).
	ChangeClass string `json:"change_class"`
	// RecognizedAmount, RecognizedPeriods and EligiblePeriods are written once, when the amendment is approved: what was
	// already recognized (preserved as posted) and the periods that carry the rest. Empty when nothing was recognized.
	RecognizedAmount  float64  `json:"recognized_amount"`
	RecognizedPeriods []string `json:"recognized_periods"`
	EligiblePeriods   []string `json:"eligible_periods"`
}

// DecideScheduleAmendmentRequest carries the approver's note (optional on approve) or the rejection reason (required).
type DecideScheduleAmendmentRequest struct {
	Reason string `json:"reason"`
}

type RunPrepaymentRecognitionRequest struct {
	FiscalPeriod string `json:"fiscal_period"`
}

// TerminatePrepaymentRequest implements the spec's own negative-path
// requirement that a terminate WITHOUT a stated final-balance treatment be
// blocked — FinalBalanceTreatment has no default and is validated against
// the two named values, never silently assumed.
type TerminatePrepaymentRequest struct {
	Reason                string `json:"reason"`
	FinalBalanceTreatment string `json:"final_balance_treatment"` // WRITE_OFF | RECOGNIZE_REMAINING
	// FiscalPeriod is required only when FinalBalanceTreatment is
	// RECOGNIZE_REMAINING — the real accounting period the final
	// settlement journal posts into.
	FiscalPeriod string `json:"fiscal_period,omitempty"`
}

// PrepaymentRecognitionInstance mirrors ACC-07's RecognitionInstance —
// permanent evidence of one posted recognition. FiscalPeriod is either a
// real 'YYYY-MM' period or the literal "TERMINATION" for a final
// settlement entry (see migration 000006's doc comment) — a distinct key
// so a termination's final posting never collides with an ordinary
// periodic recognition.
type PrepaymentRecognitionInstance struct {
	RecognitionInstanceID   string    `json:"recognition_instance_id"`
	TenantID                string    `json:"tenant_id"`
	ScheduleID              string    `json:"schedule_id"`
	FiscalPeriod            string    `json:"fiscal_period"`
	RecognizedAmount        float64   `json:"recognized_amount"`
	JournalID               string    `json:"journal_id"`
	RecognizedAt            time.Time `json:"recognized_at"`
	RecognizedByPrincipalID string    `json:"recognized_by_principal_id"`
	// ScheduleVersion is the schedule version whose terms the amount was computed from (migration 000035).
	ScheduleVersion int `json:"schedule_version"`
}

// terminationPseudoPeriod is the fixed fiscal_period value a termination's
// final settlement recognition is recorded under — never a real period, so
// it can never collide with an ordinary periodic recognition, and its
// UNIQUE(schedule_id, fiscal_period) constraint makes a replayed terminate
// call idempotent for free.
const TerminationPseudoPeriod = "TERMINATION"

// ACC-09 (Allocation Engine) — two independently-lifecycled state
// machines, verbatim from spec: "Rule: Draft→Approved→Active→Superseded;
// Run: Planned→Calculated→Posted/Failed."
const (
	AllocationRuleStatusDraft      = "DRAFT"
	AllocationRuleStatusApproved   = "APPROVED"
	AllocationRuleStatusActive     = "ACTIVE"
	AllocationRuleStatusSuperseded = "SUPERSEDED"

	AllocationRunStatusPlanned    = "PLANNED"
	AllocationRunStatusCalculated = "CALCULATED"
	AllocationRunStatusPosted     = "POSTED"
	AllocationRunStatusFailed     = "FAILED"
)

// AllocationDriver is one recipient's share of an AllocationRule version.
// WeightPercentage across all of a version's drivers must sum to exactly
// 100 — validated at approval, the spec's own negative path ("Drivers do
// not sum/cover source" must be blocked).
type AllocationDriver struct {
	RecipientAccountCode string  `json:"recipient_account_code"`
	WeightPercentage     float64 `json:"weight_percentage"`
}

// AllocationRule is ACC-09's own authority over "AllocationRuleVersion" —
// a stable logical rule_id carrying effective-dated versions (see
// migration 000007's doc comment), never mutated in place once approved.
// Changing drivers means creating a new version, which supersedes this
// one — the spec's own negative path ("Driver changes after run starts")
// is satisfied by there being no in-place edit path to begin with.
type AllocationRule struct {
	RuleVersionID         string             `json:"rule_version_id"`
	RuleID                string             `json:"rule_id"`
	Version               int                `json:"version"`
	TenantID              string             `json:"tenant_id"`
	LegalEntityID         string             `json:"legal_entity_id"`
	Name                  string             `json:"name"`
	SourceAccountCode     string             `json:"source_account_code"`
	Drivers               []AllocationDriver `json:"drivers"`
	Status                string             `json:"status"`
	CreatedAt             time.Time          `json:"created_at"`
	CreatedByPrincipalID  string             `json:"created_by_principal_id"`
	ApprovedAt            *time.Time         `json:"approved_at,omitempty"`
	ApprovedByPrincipalID *string            `json:"approved_by_principal_id,omitempty"`
	EffectiveTo           *time.Time         `json:"effective_to,omitempty"`

	// CurrencyCode is the ISO 4217 currency this rule version's allocation journals are is booked in. ACC-03 makes
	// currency a caller-supplied journal input and general-ledger-svc refuses
	// a journal without one. Service-local until a REF-02 Currency Registry
	// exists; "" only on a row written before migration 000022, which cannot
	// post until one is set (SPEC_DEVIATIONS A13).
	CurrencyCode string `json:"currency_code,omitempty"`
}

type CreateAllocationRuleRequest struct {
	LegalEntityID     string             `json:"legal_entity_id"`
	Name              string             `json:"name"`
	SourceAccountCode string             `json:"source_account_code"`
	Drivers           []AllocationDriver `json:"drivers"`
	CurrencyCode      string             `json:"currency_code"`
}

// SupersedeAllocationRuleRequest is ACC-09's own SupersedeAllocationRule
// command input — the spec's own "Commands" field names it (though it has
// no dedicated wireframe row) alongside the state model's own "Rule:
// Draft→Approved→Active→Superseded." Closes a real gap: without it,
// nothing stopped two concurrently ACTIVE rules from existing for the
// same source_account_code — the schema's own
// idx_allocation_rules_current_version UNIQUE(rule_id) WHERE effective_to
// IS NULL was built for exactly this and had never been exercised.
type SupersedeAllocationRuleRequest struct {
	Name              string             `json:"name"`
	SourceAccountCode string             `json:"source_account_code"`
	Drivers           []AllocationDriver `json:"drivers"`
	// CurrencyCode is optional: the new version keeps the current version's
	// currency. It is required only when the current version has none (a
	// rule written before migration 000022), which makes a governed
	// supersede-and-approve the way such a rule acquires one. It may not
	// differ from a currency the rule already has.
	CurrencyCode string `json:"currency_code,omitempty"`
}

// AllocationResultLine is one recipient's computed share within a run —
// permanent calculation evidence (migration 000007), never mutated.
type AllocationResultLine struct {
	ResultLineID         string  `json:"result_line_id"`
	RunID                string  `json:"run_id"`
	RecipientAccountCode string  `json:"recipient_account_code"`
	AllocatedAmount      float64 `json:"allocated_amount"`
}

// AllocationRun is ACC-09's own authority over "AllocationRun, driver
// snapshot, result lines and calculation evidence" — explicitly never
// "Source population or ledger truth": SourceAmount is always READ from
// general-ledger-svc's own trial balance (ACC-15), never supplied by the
// caller, so this run can never assert a source truth GL itself doesn't
// hold.
type AllocationRun struct {
	RunID                string                 `json:"run_id"`
	TenantID             string                 `json:"tenant_id"`
	LegalEntityID        string                 `json:"legal_entity_id"`
	RuleID               string                 `json:"rule_id"`
	RuleVersionID        string                 `json:"rule_version_id"`
	FiscalPeriod         string                 `json:"fiscal_period"`
	SourceAccountCode    string                 `json:"source_account_code"`
	SourceAmount         float64                `json:"source_amount"`
	Status               string                 `json:"status"`
	JournalID            *string                `json:"journal_id,omitempty"`
	FailureReason        *string                `json:"failure_reason,omitempty"`
	CreatedAt            time.Time              `json:"created_at"`
	CreatedByPrincipalID string                 `json:"created_by_principal_id"`
	CalculatedAt         *time.Time             `json:"calculated_at,omitempty"`
	PostedAt             *time.Time             `json:"posted_at,omitempty"`
	ResultLines          []AllocationResultLine `json:"result_lines,omitempty"`
}

type ExecuteAllocationRequest struct {
	RuleID       string `json:"rule_id"`
	FiscalPeriod string `json:"fiscal_period"`
}

// AllocationJournalLine is one debit line of a multi-recipient allocation
// posting — shared between internal/clients (which builds the GL request)
// and internal/handler (which computes the amounts), so neither package
// needs to import the other's internals.
type AllocationJournalLine struct {
	AccountCode string
	Amount      float64
}

// JournalLineInput is a generic, mixed debit-or-credit journal line —
// ACC-10's FX revaluation posting needs both signs in one journal (some
// items move by a debit, others by a credit), unlike ACC-09's fixed
// all-debits-plus-one-credit shape, so it gets its own generic primitive
// rather than forcing that shape to fit.
type JournalLineInput struct {
	AccountCode  string
	DebitAmount  float64
	CreditAmount float64
}

// ACC-10 (Foreign Currency Revaluation) — verbatim from spec: "Planned →
// Calculated → Review → Approved → Posted; corrected/reversed via new
// run." PLANNED and CALCULATED collapse into REVIEW in this v1:
// StartRevaluation computes every item synchronously in one call (the
// wireframe has no separate "calculate" command), so there is no durable
// intermediate state between "just started" and "ready for review" worth
// exposing as its own API-visible status.
const (
	FXRevaluationStatusReview   = "REVIEW"
	FXRevaluationStatusApproved = "APPROVED"
	FXRevaluationStatusPosted   = "POSTED"
)

// AccountTypeAsset/AccountTypeLiability mirror general-ledger-svc's own
// ACC-01 domain.AccountType constants — duplicated rather than imported,
// same posture this package already takes with every other GL wire
// concept, since these two services share no Go module.
const (
	AccountTypeAsset     = "ASSET"
	AccountTypeLiability = "LIABILITY"
	AccountTypeEquity    = "EQUITY"
	AccountTypeRevenue   = "REVENUE"
	AccountTypeExpense   = "EXPENSE"
)

// FXRevaluationRun is ACC-10's own authority — "RevaluationRun, item
// calculations, rate references, resulting posting refs," explicitly
// never "FX reference master": ReversalOfRunID implements "corrected/
// reversed via new run" literally — there is no in-place reversal of a
// POSTED run, only a fresh run that negates a prior one's adjustments.
type FXRevaluationRun struct {
	RunID                 string              `json:"run_id"`
	TenantID              string              `json:"tenant_id"`
	LegalEntityID         string              `json:"legal_entity_id"`
	FiscalPeriod          string              `json:"fiscal_period"`
	FXGainLossAccountCode string              `json:"fx_gain_loss_account_code"`
	Status                string              `json:"status"`
	ReversalOfRunID       *string             `json:"reversal_of_run_id,omitempty"`
	JournalID             *string             `json:"journal_id,omitempty"`
	CreatedAt             time.Time           `json:"created_at"`
	CreatedByPrincipalID  string              `json:"created_by_principal_id"`
	ApprovedAt            *time.Time          `json:"approved_at,omitempty"`
	ApprovedByPrincipalID *string             `json:"approved_by_principal_id,omitempty"`
	PostedAt              *time.Time          `json:"posted_at,omitempty"`
	PostedByPrincipalID   *string             `json:"posted_by_principal_id,omitempty"`
	Items                 []FXRevaluationItem `json:"items,omitempty"`

	// CurrencyCode is the book (functional) currency the revaluation
	// adjustment is booked in, not an item's foreign currency. Declared at
	// StartRevaluation because no legal entity carries a functional currency
	// anywhere on the platform yet (no REF-02 Currency Registry); a reversal
	// run inherits it from the run it reverses. "" only on a run written
	// before migration 000022 (SPEC_DEVIATIONS A13).
	CurrencyCode string `json:"currency_code,omitempty"`
}

// FXRevaluationItem is one monetary balance's revaluation — permanent
// calculation evidence (migration 000008), never mutated. BookAmount is
// always read from general-ledger-svc's own trial balance, never
// caller-declared; ForeignAmount and ClosingRate are caller-declared
// (this platform's ledger carries no currency-denominated face value of
// its own — see the ACC-10 findings section for why that is a named,
// deliberate platform gap rather than a fabricated number).
type FXRevaluationItem struct {
	ItemID           string  `json:"item_id"`
	RunID            string  `json:"run_id"`
	AccountCode      string  `json:"account_code"`
	AccountType      string  `json:"account_type"`
	CurrencyCode     string  `json:"currency_code"`
	ForeignAmount    float64 `json:"foreign_amount"`
	BookAmount       float64 `json:"book_amount"`
	ClosingRate      float64 `json:"closing_rate"`
	RevaluedAmount   float64 `json:"revalued_amount"`
	AdjustmentAmount float64 `json:"adjustment_amount"`
}

// RevaluationItemInput is the caller-declared scope of one item to
// revalue.
type RevaluationItemInput struct {
	AccountCode   string  `json:"account_code"`
	CurrencyCode  string  `json:"currency_code"`
	ForeignAmount float64 `json:"foreign_amount"`
}

// StartRevaluationRequest's RateSet maps currency_code -> closing_rate,
// this run's own caller-declared rate reference (never a shared master —
// see migration 000008's doc comment). Every currency named by an Items
// entry must have a matching RateSet entry, or the run is refused (the
// spec's own negative path, "Rate set missing one currency").
type StartRevaluationRequest struct {
	LegalEntityID         string                 `json:"legal_entity_id"`
	FiscalPeriod          string                 `json:"fiscal_period"`
	FXGainLossAccountCode string                 `json:"fx_gain_loss_account_code"`
	RateSet               map[string]float64     `json:"rate_set"`
	Items                 []RevaluationItemInput `json:"items"`
	// CurrencyCode is the book currency of the adjustment journal.
	CurrencyCode string `json:"currency_code"`
}

type ReversePriorRevaluationRequest struct {
	PriorRunID string `json:"prior_run_id"`
}

// ACC-17's migration-batch domain types (MigrationBatch,
// MigrationCrosswalkEntry, CreateMigrationBatchRequest,
// CertifyMigrationBatchRequest, and the MigrationBatchStatus*/
// MigrationCrosswalkType* constants, formerly here) were retired along with
// its handlers and store methods — see SPEC_DEVIATIONS.md A9.
// MigrationBatchStatusQuarantined stays: it is the one status value
// internal/store's ACC-18 lineage test still writes into the retained,
// now-read-only migration_batches table.
const MigrationBatchStatusQuarantined = "QUARANTINED"

// ACC-16 (Signed Financial Snapshot) — verbatim from spec: "Draft →
// Sealed → Certified → Superseded; sealed content never edited in
// place."
const (
	SnapshotStatusDraft      = "DRAFT"
	SnapshotStatusSealed     = "SEALED"
	SnapshotStatusCertified  = "CERTIFIED"
	SnapshotStatusSuperseded = "SUPERSEDED"
)

// FinancialSnapshot is ACC-16's own authority — "FinancialSnapshot,
// manifest, content hash/signature, purpose, source references and
// supersession chain," explicitly never "Mutable live balances": Content
// is fixed at creation and never mutated afterward — there is no update
// endpoint at any stage, sealed or not (see migration 000010's doc
// comment).
type FinancialSnapshot struct {
	SnapshotID       string  `json:"snapshot_id"`
	TenantID         string  `json:"tenant_id"`
	LegalEntityID    string  `json:"legal_entity_id"`
	Purpose          string  `json:"purpose"`
	Content          string  `json:"content"`
	SourceReferences string  `json:"source_references"`
	ContentHash      *string `json:"content_hash,omitempty"`
	Signature        *string `json:"signature,omitempty"`
	// SigningKeyID is the key that signed Signature (migration 000026); nil is the legacy HMAC key.
	SigningKeyID            *string    `json:"signing_key_id,omitempty"`
	HasUnresolvedExceptions bool       `json:"has_unresolved_exceptions"`
	Status                  string     `json:"status"`
	SupersededBySnapshotID  *string    `json:"superseded_by_snapshot_id,omitempty"`
	CreatedAt               time.Time  `json:"created_at"`
	CreatedByPrincipalID    string     `json:"created_by_principal_id"`
	SealedAt                *time.Time `json:"sealed_at,omitempty"`
	CertifiedAt             *time.Time `json:"certified_at,omitempty"`
	CertifiedByPrincipalID  *string    `json:"certified_by_principal_id,omitempty"`
	CertificationReason     *string    `json:"certification_reason,omitempty"`
	SupersededAt            *time.Time `json:"superseded_at,omitempty"`
}

// SnapshotIntegrityResult is VerifySnapshotIntegrity's response. A
// mismatch is still a 200: the verification ran and this is its report.
type SnapshotIntegrityResult struct {
	Verified   bool      `json:"verified"`
	SnapshotID string    `json:"snapshot_id"`
	CheckedAt  time.Time `json:"checked_at"`
	// KeyRevoked: the key that signed the snapshot has been revoked, so its signature is not trusted (ACC-16
	// negative path "signing key invalid/revoked"). The content is not reported as tampered.
	KeyRevoked bool   `json:"key_revoked,omitempty"`
	SigningKey string `json:"signing_key_id,omitempty"`
}

// SnapshotIntegrityFailure is what a failed VerifySnapshotIntegrity
// records as ACC-16's SnapshotIntegrityFailed event. It intentionally has
// no recomputed-signature field — see PgStore.RecordSnapshotIntegrityFailure.
type SnapshotIntegrityFailure struct {
	SnapshotID        string
	LegalEntityID     string
	Purpose           string
	SnapshotStatus    string
	StoredContentHash string
	RecomputedHash    string
	HashMatched       bool
	SignatureMatched  bool
	CheckedAt         time.Time
}

type CreateFinancialSnapshotRequest struct {
	LegalEntityID           string `json:"legal_entity_id"`
	Purpose                 string `json:"purpose"`
	Content                 string `json:"content"`
	SourceReferences        string `json:"source_references"`
	HasUnresolvedExceptions bool   `json:"has_unresolved_exceptions"`
}

type CertifySnapshotRequest struct {
	Reason string `json:"reason"`
}

// CreateFinancialSnapshotFromTrialBalanceRequest is the ACC-15->ACC-16 glue
// command: instead of the caller assembling Content by hand, this service
// compiles the trial balance itself (via general-ledger-svc) and maps each
// account to its category using the chart of accounts, then creates the
// Draft snapshot from that.
type CreateFinancialSnapshotFromTrialBalanceRequest struct {
	LegalEntityID string `json:"legal_entity_id"`
	FiscalPeriod  string `json:"fiscal_period"`
	Purpose       string `json:"purpose"`
	Currency      string `json:"currency"`
}

// SnapshotContent and SnapshotContentAccount mirror financial-statements-svc's
// schema for FinancialSnapshot.Content exactly (SnapshotContentAccount ==
// financial-statements-svc's internal/domain.SnapshotContentAccount). Amounts
// are decimal strings, never float64 (ZS-DATA-001 D06). Duplicated rather
// than imported, matching this codebase's no-shared-domain-types-across-
// services convention.
type SnapshotContent struct {
	Currency string                   `json:"currency"`
	Accounts []SnapshotContentAccount `json:"accounts"`
}

type SnapshotContentAccount struct {
	AccountCode string `json:"account_code"`
	AccountName string `json:"account_name"`
	Category    string `json:"category"`
	Balance     string `json:"balance"`
}

var (
	// ErrChartOfAccountsEntryMissing is returned when a trial-balance line's
	// account_code has no matching entry in the chart of accounts — the
	// snapshot cannot be built with an unclassified account, so this fails
	// closed rather than guessing a category.
	ErrChartOfAccountsEntryMissing = errorString("trial balance line references an account code not found in the chart of accounts")
	ErrFinancialSnapshotNotFound   = errorString("financial snapshot not found")
	ErrInvalidSnapshotTransition   = errorString("financial snapshot is not in a status that allows this action")
	ErrSigningKeyUnavailable       = errorString("no valid signing key is available to seal this snapshot")
	// ErrSnapshotNotSealed is returned by VerifySnapshotIntegrity for a
	// snapshot that has no content hash / signature yet — there is nothing
	// to verify against, so this is neither a pass nor a failure.
	ErrSnapshotNotSealed = errorString("financial snapshot has not been sealed; there is no hash or signature to verify")
	// ErrCertifyWithUnresolvedException is returned when CertifySnapshot
	// is called on a snapshot whose has_unresolved_exceptions flag is
	// still true — the spec's own negative path, "Certify snapshot with
	// unresolved prohibited exception."
	ErrCertifyWithUnresolvedException = errorString("cannot certify a snapshot with unresolved exceptions")
)

// ACC-18 (Source-to-Report Traceability) — verbatim from spec:
// "Projection: Current / Rebuilding / Degraded; historical lineage
// immutable even if access policy changes."
const (
	LineageProjectionCurrent    = "CURRENT"
	LineageProjectionRebuilding = "REBUILDING"
	LineageProjectionDegraded   = "DEGRADED"
)

// LineageEdge is ACC-18's own authority — "AccountingLineageGraph/index
// and verification results," explicitly "does not own underlying
// business facts": an edge only ever RECORDS that a link exists (e.g.
// "this accrual recognition produced this GL journal"); it never
// re-derives, owns or duplicates the source records themselves. Never
// inferred — see migration 000011's doc comment.
type LineageEdge struct {
	EdgeID        string    `json:"edge_id"`
	TenantID      string    `json:"tenant_id"`
	LegalEntityID string    `json:"legal_entity_id"`
	FromType      string    `json:"from_type"`
	FromID        string    `json:"from_id"`
	ToType        string    `json:"to_type"`
	ToID          string    `json:"to_id"`
	RecordedAt    time.Time `json:"recorded_at"`
}

// LineageProjectionStatus is ACC-18's own tracked projection state per
// legal entity.
type LineageProjectionStatus struct {
	TenantID       string     `json:"tenant_id"`
	LegalEntityID  string     `json:"legal_entity_id"`
	Status         string     `json:"status"`
	DegradedReason *string    `json:"degraded_reason,omitempty"`
	LastRebuiltAt  *time.Time `json:"last_rebuilt_at,omitempty"`
}

// PostedJournalRef is one (from_type, from_id, journal_id) fact drawn
// from an already-built ACC capability's own posted records — the
// authoritative source VerifyLineageCompleteness and
// RebuildLineageProjection check recorded edges against, never a guess.
type PostedJournalRef struct {
	FromType  string `json:"from_type"`
	FromID    string `json:"from_id"`
	JournalID string `json:"journal_id"`
}

// PostedJournalLineage is one PostedJournalRef with what the lineage index
// holds for it, classified in a single set-based query (see the store's
// ListPostedJournalLineage) rather than one edge lookup per journal.
type PostedJournalLineage struct {
	PostedJournalRef
	HasEdge     bool
	Quarantined bool
}

// PostedJournal is general-ledger-svc's record of one journal as ACC-17's
// source-to-target reconciliation reads it back after posting.
type PostedJournal struct {
	JournalID     string
	Status        string
	LegalEntityID string
	FiscalPeriod  string
	Lines         []JournalLineInput
}

// LineageCompletenessReport is ACC-18's own VerifyLineageCompleteness
// result — Gaps lists every posted journal with NO recorded lineage
// edge, the spec's own negative path, "Missing journal-source link,"
// surfaced explicitly rather than silently ignored. QuarantinedCount
// counts gaps deliberately excluded from Gaps via QuarantineBrokenLineage
// — visible here so a quarantine can never quietly make a batch look
// more complete than it really is.
type LineageCompletenessReport struct {
	LegalEntityID    string             `json:"legal_entity_id"`
	CheckedCount     int                `json:"checked_count"`
	Gaps             []PostedJournalRef `json:"gaps"`
	QuarantinedCount int                `json:"quarantined_count"`
	Complete         bool               `json:"complete"`
}

// LineageRebuildResult is what one RebuildLineageProjection found and left (tracker PC-03g): the gaps its first scan
// found, the gaps still open after it recorded the missing edges, and the status it leaves the projection in.
type LineageRebuildResult struct {
	LegalEntityID    string
	Status           string
	DegradedReason   *string
	CheckedCount     int
	QuarantinedCount int
	Found            []PostedJournalRef
	Remaining        []PostedJournalRef
	RebuiltAt        time.Time
}

// TracePathVerification is ACC-18's own permanent evidence that a
// specific trace path was checked and what the result was — the spec's
// own "verification results" ownership, made real (migration 000014).
type TracePathVerification struct {
	VerificationID        string    `json:"verification_id"`
	TenantID              string    `json:"tenant_id"`
	LegalEntityID         string    `json:"legal_entity_id"`
	FromType              string    `json:"from_type"`
	FromID                string    `json:"from_id"`
	ToType                string    `json:"to_type"`
	ToID                  string    `json:"to_id"`
	Verified              bool      `json:"verified"`
	VerifiedAt            time.Time `json:"verified_at"`
	VerifiedByPrincipalID string    `json:"verified_by_principal_id"`
}

type VerifyTracePathRequest struct {
	LegalEntityID string `json:"legal_entity_id"`
	FromType      string `json:"from_type"`
	FromID        string `json:"from_id"`
	ToType        string `json:"to_type"`
	ToID          string `json:"to_id"`
}

// QuarantinedLineageGap is ACC-18's own permanent record that a specific
// gap was deliberately accepted as known rather than fixed — the ONLY
// mechanism that stops a gap from reappearing in
// LineageCompletenessReport.Gaps, so a quarantine is always evidenced and
// reasoned (migration 000014).
type QuarantinedLineageGap struct {
	QuarantineID             string    `json:"quarantine_id"`
	TenantID                 string    `json:"tenant_id"`
	LegalEntityID            string    `json:"legal_entity_id"`
	FromType                 string    `json:"from_type"`
	FromID                   string    `json:"from_id"`
	ToType                   string    `json:"to_type"`
	ToID                     string    `json:"to_id"`
	Reason                   string    `json:"reason"`
	QuarantinedAt            time.Time `json:"quarantined_at"`
	QuarantinedByPrincipalID string    `json:"quarantined_by_principal_id"`
}

type QuarantineBrokenLineageRequest struct {
	LegalEntityID string `json:"legal_entity_id"`
	FromType      string `json:"from_type"`
	FromID        string `json:"from_id"`
	ToType        string `json:"to_type"`
	ToID          string `json:"to_id"`
	Reason        string `json:"reason"`
}

type CloseEvidence struct {
	EvidenceID       string    `json:"evidence_id"`
	TenantID         string    `json:"tenant_id"`
	FiscalPeriodID   string    `json:"fiscal_period_id"`
	TrialBalanceHash string    `json:"trial_balance_hash"`
	Signature        string    `json:"signature"`
	GeneratedAt      time.Time `json:"generated_at"`

	// RelianceManifest is the exact JSON of the CloseReliance this close
	// rested on, kept as the signed bytes (migration 000017). RelianceHash is
	// its sha256 hex; RelianceSignature the HMAC over that hash, with the same
	// key as Signature. Empty for closes recorded before the migration.
	RelianceManifest  string `json:"-"`
	RelianceHash      string `json:"reliance_hash,omitempty"`
	RelianceSignature string `json:"reliance_signature,omitempty"`

	// SigningKeyID is the key that signed Signature and RelianceSignature (migration 000026); empty is the legacy HMAC
	// key.
	SigningKeyID string `json:"signing_key_id,omitempty"`
}

// CloseEvidenceView is a close's evidence as the API returns it: the stored
// row plus the manifest, decoded for reading, and the exact signed text for
// verification.
type CloseEvidenceView struct {
	CloseEvidence
	Reliance             *CloseReliance `json:"reliance,omitempty"`
	RelianceManifestText string         `json:"reliance_manifest,omitempty"`
}

// CloseReliance is what a period close relied on (ZS-CONTROL-001 §22:
// "Control run IDs and evidence packages pinned to close instance"). Built
// by the readiness check, signed and stored when the period locks.
type CloseReliance struct {
	// Gate settings in force, so the evidence shows if a gate was off.
	SubledgerControlGate         string    `json:"subledger_control_gate"`
	BankReconciliationGate       string    `json:"bank_reconciliation_gate"`
	BankReconciliationCutoffDays int       `json:"bank_reconciliation_cutoff_days"`
	FinancialControlGate         string    `json:"financial_control_gate"`
	PostingBacklogCutoff         time.Time `json:"posting_backlog_cutoff"`
	// ReperformedAfter is set on a reclose: every control run and bank
	// reconciliation relied on postdates this reopen time.
	ReperformedAfter *time.Time `json:"reperformed_after,omitempty"`
	// ChecklistRequirementIDs are the active checklist items when it ran.
	ChecklistRequirementIDs []string                `json:"checklist_requirement_ids"`
	SubledgerControls       []RelianceControlRun    `json:"subledger_controls"`
	BankReconciliations     []RelianceBankRecon     `json:"bank_reconciliations"`
	ExcludedBankAccounts    []RelianceBankExclusion `json:"excluded_bank_accounts"`
	// RemovedSubledgerControls are the checklist controls whose removal this close relies on: removed, and not required
	// again since (tracker PC-02b). Absent from manifests signed before it.
	RemovedSubledgerControls []RelianceRemovedControl `json:"removed_subledger_controls,omitempty"`

	// GateModes (tracker PC-05b) is the mode each gate had for this close and what decided it (a close_gate_modes version,
	// default_deny, or the deployment setting). ObservedIssues are the findings of a gate in OBSERVE mode: recorded, not
	// blocking. Absent from manifests signed before PC-05b.
	GateModes      []RelianceGateMode `json:"gate_modes,omitempty"`
	ObservedIssues []string           `json:"observed_issues,omitempty"`

	// TreasuryCloseBlockersThrough (tracker TR-05c4) is the day through which treasury-svc was asked for the transfers
	// that block the close (TREASURY_TRANSFER gate not OFF); its answer is in the issues or observed_issues. Absent from
	// manifests signed before TR-05c4 and when the gate is OFF.
	TreasuryCloseBlockersThrough *string `json:"treasury_close_blockers_through,omitempty"`
}

// RelianceGateMode is one gate's mode in a close's reliance (tracker PC-05b).
type RelianceGateMode struct {
	Gate   string `json:"gate"`
	Mode   string `json:"mode"`
	Source string `json:"source"`
}

// RelianceControlRun is the run that satisfied one required control.
type RelianceControlRun struct {
	Subledger    string    `json:"subledger"`
	BookID       string    `json:"book_id,omitempty"`
	ControlRunID string    `json:"control_run_id"`
	RunAt        time.Time `json:"run_at"`
	// Engine (tracker PC-05a) is what the close relied on when the run mirrors an engine run: the engine run, its version,
	// rule and frozen populations as the engine answered at that moment.
	Engine *EngineProjection `json:"engine,omitempty"`
}

// RelianceBankRecon is the certified reconciliation that proved one account.
type RelianceBankRecon struct {
	BankAccountID string `json:"bank_account_id"`
	RunID         string `json:"run_id"`
	StatementDate string `json:"statement_date"`
}

// RelianceBankExclusion is an in-scope account the checklist waived. ApprovedByPrincipalID is who added the exclusion
// (it needs PERIOD_CLOSE_EXCLUSION_APPROVE); the certifier must not be them (tracker PC-02b). Absent from manifests
// signed before it.
type RelianceBankExclusion struct {
	BankAccountID         string `json:"bank_account_id"`
	RequirementID         string `json:"requirement_id"`
	Reason                string `json:"reason"`
	ApprovedByPrincipalID string `json:"approved_by_principal_id,omitempty"`
}

// RelianceRemovedControl is a subledger control the checklist once required and no longer does: the close is not
// held to it because RemovedByPrincipalID removed it. The certifier must not be them (tracker PC-02b).
type RelianceRemovedControl struct {
	RequirementID        string    `json:"requirement_id"`
	Subledger            string    `json:"subledger"`
	BookID               string    `json:"book_id,omitempty"`
	RemovedAt            time.Time `json:"removed_at"`
	RemovedByPrincipalID string    `json:"removed_by_principal_id"`
	RemovalReason        string    `json:"removal_reason"`
}

type PeriodCreateRequest struct {
	LegalEntityID string    `json:"legal_entity_id"`
	PeriodName    string    `json:"period_name"`
	PeriodStart   time.Time `json:"period_start"`
	PeriodEnd     time.Time `json:"period_end"`
}

type PeriodLockResponse struct {
	FiscalPeriodID     string    `json:"fiscal_period_id"`
	PeriodName         string    `json:"period_name"`
	CloseStatus        string    `json:"close_status"`
	CloseLockedAt      time.Time `json:"close_locked_at"`
	EvidenceDocumentID string    `json:"evidence_document_id"`
	VerificationHash   string    `json:"verification_hash"`
}

type ReadinessCheckResponse struct {
	IsReady        bool     `json:"is_ready"`
	BlockingIssues []string `json:"blocking_issues"`
}

// CloseGateItem is one mandatory control's state in financial-control-svc's
// close gate.
type CloseGateItem struct {
	ControlCode string `json:"control_code"`
	Status      string `json:"status"`
	Reason      string `json:"reason,omitempty"`
}

// CloseGateResponse mirrors financial-control-svc's
// GET /controls/v1/close-gate wire shape. Configured is false when the entity
// has no mandatory controls at all (an open gate then proves nothing).
type CloseGateResponse struct {
	Open          bool            `json:"open"`
	Configured    bool            `json:"configured"`
	BlockingCount int             `json:"blocking_count"`
	Items         []CloseGateItem `json:"items"`
}

type errorString string

func (e errorString) Error() string { return string(e) }

var (
	ErrFiscalPeriodNotFound    = errorString("fiscal period not found")
	ErrPeriodAlreadyLocked     = errorString("fiscal period is already locked")
	ErrStoreUnavailable        = errorString("financial close store unavailable")
	ErrAuthorizationDenied     = errorString("authorization denied for financial close action")
	ErrAuthzServiceUnavailable = errorString("authorization-svc unavailable")
	ErrIdentityMissing         = errorString("caller identity missing")
	ErrReadinessChecksFailed   = errorString("period close blocked: unresolved balance sheet or ledger discrepancies")
	ErrGLServiceUnavailable    = errorString("general-ledger-svc unavailable")
	ErrGLAccessDenied          = errorString("general-ledger-svc refused the request: the caller lacks the ledger permission for this step")
	// ErrTrialBalanceMismatch: general-ledger-svc compiled the trial balance but it does not reconcile to the ledger at
	// its watermark (ACC-15). Nothing is certified or signed from it (ACC-15 negative path 4).
	ErrTrialBalanceMismatch        = errorString("the trial balance does not reconcile to the ledger at its watermark; nothing is certified from it")
	ErrAPServiceUnavailable        = errorString("accounts-payable-svc unavailable")
	ErrARServiceUnavailable        = errorString("accounts-receivable-svc unavailable")
	ErrVaultServiceUnavailable     = errorString("document-vault-svc unavailable")
	ErrAssetServiceUnavailable     = errorString("asset-management-svc unavailable")
	ErrInventoryServiceUnavailable = errorString("inventory-management-svc unavailable")
	ErrProjectServiceUnavailable   = errorString("project-accounting-svc unavailable")
	// ErrFinancialControlUnavailable: financial-control-svc could not answer the
	// close-gate question. Under enforce mode the close fails closed on it.
	ErrFinancialControlUnavailable = errorString("financial-control-svc unavailable")
	// ErrPostingBacklogForbidden: general-ledger-svc refused this principal
	// its posting-backlog population (GL_CONTROL_POPULATION_READ). The close
	// cannot prove nothing is left unposted, so it does not proceed — and the
	// caller is told it is a permission, not an outage.
	ErrTreasuryUnavailable           = errorString("treasury-svc unavailable")
	ErrBankReconciliationUnavailable = errorString("bank-reconciliation-svc unavailable")
	ErrUnknownBankAccount            = errorString("bank account is not registered to this legal entity in treasury-svc")
	ErrCloseRequirementNotFound      = errorString("close requirement not found or already removed")
	ErrPostingBacklogForbidden       = errorString("not permitted to read general-ledger-svc's posting backlog (GL_CONTROL_POPULATION_READ)")

	// ErrLedgerPageTruncated is returned when the ledger answered with a full
	// page, so there may be journals this service never saw. A trial balance
	// compiled from a partial ledger is wrong, not merely incomplete, and this
	// one is about to be hashed and locked as the period's evidence — so the
	// close is refused rather than signed over an unknown.
	ErrLedgerPageTruncated = errorString("ledger returned a full page: the trial balance may be incomplete, so the close was refused")

	// ErrTenantScopeMissing is returned when a request carries no verified
	// tenant scope. Distinguished from a store outage so it answers 401 rather
	// than 503 — it is the caller's request that is wrong, not the database.
	ErrTenantScopeMissing = errorString("caller tenant scope missing")

	// ErrEvidenceNotRecorded is returned when the period was locked but its
	// close evidence could not be written. See the handler for why this is
	// surfaced rather than logged and swallowed.
	ErrEvidenceNotRecorded = errorString("period locked but close evidence could not be recorded")

	// ErrPeriodNotLocked is returned by ReopenFiscalPeriod when the period
	// is not currently LOCKED — reopen only ever makes sense as a LOCKED ->
	// OPEN transition, same doctrine as LockFiscalPeriod only accepting
	// OPEN -> LOCKED.
	ErrPeriodNotLocked = errorString("fiscal period is not currently locked")

	// ErrReopenReasonRequired is returned when a reopen request carries no
	// reason — ACC-14 invariant #6 requires reopen be "evidenced," and an
	// empty reason is not evidence.
	ErrReopenReasonRequired = errorString("reason is required to reopen a locked period")

	// ErrReopenEventNotRecorded is returned when the period was reopened but
	// its append-only reopen event could not be written — surfaced rather
	// than logged and swallowed, same posture as ErrEvidenceNotRecorded.
	ErrReopenEventNotRecorded = errorString("period reopened but the reopen event could not be recorded")

	// ErrInvalidSubledger — extended beyond AP/AR to ASSETS,
	// DEPRECIATION_COMPLETENESS, INVENTORY_QUANTITY, INVENTORY_VALUE,
	// PROJECT_REVENUE and STOCK_COUNT, satisfying the AST/INV/PRJ domain
	// spec's own §9 "Subledger Reconciliation & Control Framework,"
	// which names this same run/exception mechanism as the vehicle for
	// its "Assets → GL," "Depreciation completeness," "Inventory
	// quantity," "Inventory value → GL," "Project revenue/WIP → GL" and
	// "Stock count" assertions. No new reconciliation engine was built
	// for that spec — this existing ACC-06 run gained new sources.
	ErrInvalidSubledger = errorString("subledger must be AP, AR, ASSETS, DEPRECIATION_COMPLETENESS, INVENTORY_QUANTITY, INVENTORY_VALUE, PROJECT_REVENUE or STOCK_COUNT")

	// ErrBookIDRequiredForAssets is ASSETS-subledger's own extra required
	// field — a fixed asset can carry more than one depreciation book
	// (e.g. tax vs GAAP), and net book value is only meaningful against
	// one caller-declared book at a time. No "primary GL book" concept
	// exists anywhere in asset-management-svc's own schema, the same
	// "deliberate bootstrap gap, safety-favoring direction" posture used
	// throughout the AST/INV/PRJ build — the caller must say which book.
	ErrBookIDRequiredForAssets = errorString("book_id is required when subledger is ASSETS")

	// ── ACC-06 Subledger Control governance (migration 000025) ──────────

	ErrControlExceptionNotFound = errorString("control exception not found")
	// ErrControlExceptionNotOpenOrAssigned guards AssignException and
	// RecordResolution: an exception already RESOLVED is closed history,
	// not something a later command re-opens.
	ErrControlExceptionNotOpenOrAssigned = errorString("control exception is not OPEN or ASSIGNED")
	ErrResolutionNoteRequired            = errorString("resolution_note is required")
	ErrNoControlRunForScope              = errorString("no subledger control run exists for this legal_entity_id/fiscal_period/subledger/book_id")
	// ErrControlHasUnresolvedException is ACC-06's own negative path,
	// "Certify with unresolved material break": a legal entity may not
	// remove a SUBLEDGER_CONTROL close requirement, or certify a control,
	// while that control's latest run carries an OPEN or ASSIGNED
	// exception — "close role cannot waive unresolved mandatory break."
	ErrControlHasUnresolvedException = errorString("the control's latest run carries an unresolved (OPEN or ASSIGNED) exception")
	// ErrControlSelfCertification is ACC-06's maker-checker: "Preparer
	// cannot certify own material control." The certifier must differ from
	// whoever ran the control, and from whoever resolved its exception (if
	// any) — the same person closing both ends of the loop is exactly the
	// bypass maker-checker exists to prevent.
	ErrControlSelfCertification = errorString("the principal who ran or resolved this control cannot also certify it")
	ErrControlAlreadyCertified  = errorString("this control run is already certified or failed")
	// Tracker PC-04 (A1): ReperformControl. After a run lands EXCEPTION, the control's next run for that period is that
	// run's reperformance, not a fresh run that would quietly supersede the break.
	ErrControlRequiresReperformance = errorString("the control's latest run is a resolved EXCEPTION awaiting reperformance; reperform that run instead of starting a new one")
	ErrControlAlreadyReperformed    = errorString("this control run has already been reperformed; act on its reperformance")
	ErrControlRunNotLatest          = errorString("only the control's latest run for the period can be reperformed")
	// ErrControlPopulationNotAsserted (tracker PC-05 D3): a totals-only run is a diagnostic; it cannot be certified.
	ErrControlPopulationNotAsserted = errorString("this control run compared live totals with no asserted population (POPULATION_NOT_ASSERTED); it is a diagnostic and cannot be certified")

	// ErrControlExceptionNotCertifiable (ZS-FIN-CTO-003 Q15, tracker PC-04a): from the approved cut-over an EXCEPTION
	// run is reperformed from its frozen evidence, never certified on its explanation.
	ErrControlExceptionNotCertifiable = errorString("an EXCEPTION control run is not certified: reperform it from its frozen evidence and certify the reperformance")

	// ErrControlEngineOwnsLifecycle (tracker PC-05a, ZS-FIN-CTO-002 D2): an AP/AR run mirrors the ZS-CONTROL engine, which
	// alone handles its exceptions, reperformance and certification.
	ErrControlEngineOwnsLifecycle = errorString("this control run mirrors a financial-control-svc engine run; certify, reject or reperform it in the engine")

	// ErrControlAccountMappingNotFound is returned when
	// control_account_mapping_key names no current mapping — ACC-06 must
	// never guess which GL account a subledger reconciles against.
	ErrControlAccountMappingNotFound = errorString("no current account mapping found for control_account_mapping_key")

	// ErrSubledgerPageTruncated is returned when AP or AR answered with a
	// full page of invoices, so the subledger total may be understated. Same
	// doctrine as ErrLedgerPageTruncated: a control run is permanent
	// evidence the moment it is recorded, so a total that might be wrong is
	// refused rather than persisted as if it were authoritative.
	ErrSubledgerPageTruncated = errorString("subledger returned a full page: the control total may be incomplete, so the run was refused")

	// ErrControlAccountBalanceNotFound is returned when the trial balance
	// general-ledger-svc compiled has no line for the resolved control
	// account. No balance is not zero — it means the account never posted
	// this period, and ACC-06 must not silently treat that as a match.
	ErrControlAccountBalanceNotFound = errorString("no trial balance line found for the resolved control account")

	ErrAccrualNotFound = errorString("accrual schedule not found")

	// ErrInvalidAccrualTransition is returned by every ACC-07 lifecycle
	// action for a schedule not currently in the one status that action
	// requires — Submit only from DRAFT, Approve only from
	// PENDING_APPROVAL, recognition only from APPROVED/ACTIVE, matching
	// the spec's own forward-only state model.
	ErrInvalidAccrualTransition = errorString("accrual schedule is not in a status that allows this action")

	ErrInvalidAccrualAmount = errorString("total_amount must be positive and period_count must be at least 1")

	// ErrRecognitionPeriodOutOfRange is returned when the requested
	// fiscal_period is not one of the schedule's own period_count periods
	// counting from start_fiscal_period — ACC-07 never posts a recognition
	// for a period the schedule was never defined over.
	ErrRecognitionPeriodOutOfRange = errorString("fiscal_period is not within this accrual schedule's period range")

	// ErrRecognitionPeriodLocked is returned when the target fiscal period
	// is LOCKED — the spec's own negative-path table: "Accrual posted into
	// hard-closed period" must be blocked, not silently posted into a
	// sealed close.
	ErrRecognitionPeriodLocked = errorString("cannot post an accrual recognition into a LOCKED fiscal period")

	// ErrScheduleAmendmentPending: a schedule has at most one amendment awaiting a decision, and is not recognized while it
	// waits (the amount would be computed from terms that are about to change).
	ErrScheduleAmendmentPending = errorString("the schedule has an amendment awaiting approval; approve or reject it first")

	ErrScheduleAmendmentNotFound   = errorString("schedule amendment not found")
	ErrScheduleAmendmentNotPending = errorString("the schedule amendment has already been decided")
	ErrAmendmentReasonRequired     = errorString("reason is required")

	// ErrScheduleAmendmentStale: the schedule's terms changed after the amendment was requested. Only a bug or a direct
	// database change reaches it, since one amendment at a time can be pending.
	ErrScheduleAmendmentStale = errorString("the schedule's terms changed after this amendment was requested; reject it and request again")

	// ErrScheduleSpreadUndecided refuses to recognize a schedule that already has a period recognized under earlier terms.
	// It arises only when a recognition was in flight while an amendment was approved: the amount was computed from the
	// replaced terms, posted, and is not one of the periods the amendment preserved.
	ErrScheduleSpreadUndecided = errorString("a period of this schedule was recognized under terms an approved amendment has since replaced, so it is not covered by the re-spread; the Controller decides how to settle it")

	ErrJournalPostingFailed = errorString("general-ledger-svc rejected the accrual recognition journal")

	ErrRecognitionInstanceNotFound = errorString("no recognition instance found for this schedule and fiscal_period")

	ErrReversalReasonRequired = errorString("reason is required to reverse an accrual recognition")

	ErrPrepaymentNotFound          = errorString("prepayment schedule not found")
	ErrInvalidPrepaymentTransition = errorString("prepayment schedule is not in a status that allows this action")
	ErrInvalidPrepaymentAmount     = errorString("total_amount must be positive and period_count must be at least 1")
	ErrPrepaymentPeriodOutOfRange  = errorString("fiscal_period is not within this prepayment schedule's period range")
	ErrPrepaymentPeriodLocked      = errorString("cannot post a prepayment recognition into a LOCKED fiscal period")

	// ErrFinalBalanceTreatmentRequired is returned when a terminate request
	// names no valid final_balance_treatment — the spec's own negative path
	// ("Terminate without final balance treatment" must be blocked), made a
	// real validation rather than a documented expectation.
	ErrFinalBalanceTreatmentRequired = errorString("final_balance_treatment must be WRITE_OFF or RECOGNIZE_REMAINING")

	ErrTerminationFiscalPeriodRequired = errorString("fiscal_period is required when final_balance_treatment is RECOGNIZE_REMAINING")

	ErrAllocationRuleNotFound = errorString("allocation rule not found")
	ErrAllocationRunNotFound  = errorString("allocation run not found")

	// ErrDriversDoNotSumTo100 is returned when an allocation rule's
	// drivers don't sum to exactly 100% — the spec's own negative path,
	// "Drivers do not sum/cover source," made a real, blocking validation
	// at approval rather than a documented expectation.
	ErrDriversDoNotSumTo100 = errorString("allocation drivers must sum to exactly 100 percent")

	ErrNoDriversDefined = errorString("an allocation rule must have at least one driver")

	// ErrRecipientAccountInvalid is returned when a driver's
	// recipient_account_code does not resolve to a real, ACTIVE
	// chart-registered account — the spec's own negative path, "Recipient
	// dimension invalid."
	ErrRecipientAccountInvalid = errorString("driver recipient_account_code is not a real, active account")

	ErrInvalidAllocationRuleTransition = errorString("allocation rule is not in a status that allows this action")
	ErrInvalidAllocationRunTransition  = errorString("allocation run is not in a status that allows this action")

	// ErrNoCurrentRuleToSupersede is SupersedeAllocationRule's own guard —
	// only a rule's currently-effective version, in APPROVED or ACTIVE
	// status, can be superseded. A DRAFT current version has nothing live
	// to replace (amend it directly instead); an already-SUPERSEDED rule_id
	// has no current version at all.
	ErrNoCurrentRuleToSupersede = errorString("allocation rule has no current APPROVED or ACTIVE version to supersede")

	// ErrSourceBalanceNotFound is returned when general-ledger-svc's own
	// trial balance has no line for the rule's source_account_code — ACC-09
	// never invents a source amount; no balance is not zero.
	ErrSourceBalanceNotFound = errorString("no trial balance line found for the allocation rule's source account")

	ErrFXRevaluationRunNotFound = errorString("FX revaluation run not found")
	ErrNoRevaluationItems       = errorString("a revaluation run must include at least one item")

	// ErrRateMissingForCurrency is returned when an item's currency has no
	// matching entry in the run's rate_set — the spec's own negative path,
	// "Rate set missing one currency."
	ErrRateMissingForCurrency = errorString("rate_set has no closing rate for one or more item currencies")

	// ErrNonMonetaryItemIncluded is returned when an item's account is not
	// ASSET or LIABILITY — the spec's own negative path, "Non-monetary
	// item included." Revenue/expense/equity accounts carry historical
	// rates by accounting convention and are never revalued.
	ErrNonMonetaryItemIncluded = errorString("item account is not a monetary (ASSET or LIABILITY) account")

	ErrInvalidFXRevaluationTransition = errorString("FX revaluation run is not in a status that allows this action")

	// ErrRevaluationBookBalanceNotFound mirrors ACC-09's
	// ErrSourceBalanceNotFound — an item's account never posted this
	// period, so there is no real book amount to revalue.
	ErrRevaluationBookBalanceNotFound = errorString("no trial balance line found for a revaluation item's account")

	// ErrPriorRevaluationNotPosted is returned when
	// ReversePriorRevaluation names a run that never reached POSTED —
	// only a real, posted revaluation has an accounting consequence worth
	// reversing.
	ErrPriorRevaluationNotPosted = errorString("prior revaluation run is not POSTED and cannot be reversed")

	// ACC-17's migration-batch errors (ErrMigrationBatchNotFound,
	// ErrMigrationBatchRaceLost, ErrNoMigrationEntries,
	// ErrInvalidMigrationBatchTransition, ErrOpeningTBDoesNotBalance,
	// ErrSuspenseAccountNotAllowed, ErrDuplicateSourceReference,
	// ErrControlTotalsMismatch, ErrMigrationTargetAccountInvalid,
	// ErrMigrationPeriodLocked, ErrOpenItemAlreadyExistsInHistory,
	// ErrPartyIDRequiredForOpenItem) were retired along with its handlers
	// and store methods — see SPEC_DEVIATIONS.md A9.

	ErrLineageQuarantineReasonRequired = errorString("reason is required to quarantine a lineage gap")
	ErrLineageAsOfRequired             = errorString("as_of is required and must be RFC3339")

	ErrReconciliationMismatch = errorString("posted journal balances do not match the batch's own crosswalk totals")

	// ErrSelfApproval is the maker-checker refusal shared by ACC-07/08/09/10
	// approval and ACC-17 approval/certification: the principal who prepared
	// the item cannot be the one who approves or certifies it. Also enforced
	// by migration 000021's sod_* constraints.
	ErrSelfApproval = errorString("segregation of duties: the principal who prepared this item cannot approve or certify it")

	// ErrIdempotencyKeyRequired/ErrIdempotencyKeyConflict back the
	// command_idempotency claims (migration 000021).
	ErrIdempotencyKeyRequired = errorString("Idempotency-Key header is required for this command")
	ErrIdempotencyKeyConflict = errorString("Idempotency-Key was already used for a different command or request body")

	// ErrExpectedVersionRequired / ErrStaleVersion back expected_version on the commands that change an approved or active
	// schedule (tracker ID-01, migration 000032): the caller names the version it read in If-Match; another version is refused.
	ErrExpectedVersionRequired = errorString("If-Match with the schedule's version is required for this command")
	ErrStaleVersion            = errorString("the schedule changed since it was read; read it again and retry with its current version")

	// ErrCurrencyCodeMissing, ErrInvalidCurrencyCode, ErrCurrencyCodeImmutable
	// and ErrPostingDateUnresolvable back SPEC_DEVIATIONS A13: general-ledger-svc
	// requires ACC-03's journal_type, dates and currency on every journal, so a
	// record that cannot supply them is refused here, before any call to GL.
	ErrCurrencyCodeMissing     = errorString("this record has no currency_code and general-ledger-svc requires one on every journal: it was created before currency was recorded and cannot post until one is set")
	ErrInvalidCurrencyCode     = errorString("currency_code must be a three-letter upper-case ISO 4217 code")
	ErrCurrencyCodeImmutable   = errorString("currency_code cannot change once set")
	ErrPostingDateUnresolvable = errorString("cannot resolve a posting date: the fiscal period is not registered and its name is not YYYY-MM")
)

// GLJournalMeta is the ACC-03 journal context every journal this service
// posts carries alongside its lines. general-ledger-svc refuses a journal
// without journal_type, transaction and posting dates, and currency — and,
// for the adjusting types this service posts (ACCRUAL, RECLASS, ADJUSTMENT,
// OPENING), a controlled journal_purpose from its own closed vocabulary
// (accounting-kernel standard §9). JournalPurpose is a classification tag,
// distinct from JournalType: it never changes what type is sent, only adds
// the required explanation for why.
type GLJournalMeta struct {
	JournalType     string
	JournalPurpose  string
	TransactionDate time.Time
	PostingDate     time.Time
	CurrencyCode    string

	// CloseJournalDesignation names the close workflow for a journal that
	// ACC-14's CLOSE_REVIEW policy admits as a "designated close journal".
	// Empty for every other posting path. general-ledger-svc validates it
	// against its own closed allowlist; this service does not get to invent
	// a value.
	CloseJournalDesignation string

	// OverrideSoftClose and SoftCloseOverrideReason are sent only for a
	// designated close journal posting while the period is SOFT_CLOSE.
	// general-ledger-svc's SOFT_CLOSE rule is a separate mechanism from
	// CLOSE_REVIEW's designation: it requires an elevated action and a
	// reason, and this service supplies both rather than treating the
	// designation as an override.
	OverrideSoftClose       bool
	SoftCloseOverrideReason string
}

// general-ledger-svc journal types this service posts. The kernel standard's
// §8.1 list also names Allocation and Revaluation, which general-ledger-svc
// does not accept; RECLASS and ADJUSTMENT are their nearest accepted values.
const (
	GLJournalTypeAccrual    = "ACCRUAL"    // ACC-07 accruals; ACC-08 prepayment/deferral recognition
	GLJournalTypeReclass    = "RECLASS"    // ACC-09 allocation
	GLJournalTypeAdjustment = "ADJUSTMENT" // ACC-10 FX revaluation
	GLJournalTypeOpening    = "OPENING"    // ACC-17 opening balances
)

// general-ledger-svc's controlled journal_purpose vocabulary (accounting-kernel
// standard §9), limited to the values this service's four posting paths use.
// Each names the specific workflow more precisely than the journal_type alone
// (ACC-08's recognition/termination and ACC-07's recognition share
// GLJournalTypeAccrual, but are a different purpose).
const (
	GLJournalPurposeAccrual        = "ACCRUAL"         // ACC-07 recognition
	GLJournalPurposePrepayment     = "PREPAYMENT"      // ACC-08 recognition and termination
	GLJournalPurposeAllocation     = "ALLOCATION"      // ACC-09 allocation
	GLJournalPurposeRevaluation    = "REVALUATION"     // ACC-10 FX revaluation
	GLJournalPurposeOpeningBalance = "OPENING_BALANCE" // ACC-17 opening balances
)

// general-ledger-svc's closed close-journal designations (its
// internal/domain/close_journal.go). These are the only values GL accepts, and
// each must agree with the journal type; this service sends the designation
// that matches the workflow it is running.
const (
	GLCloseJournalAccrualRecognition    = "ACCRUAL_RECOGNITION"    // ACC-07
	GLCloseJournalPrepaymentRecognition = "PREPAYMENT_RECOGNITION" // ACC-08
	GLCloseJournalPrepaymentTermination = "PREPAYMENT_TERMINATION" // ACC-08
)

// GLJournalStatusFinalized is general-ledger-svc's posted state (its journals
// move PENDING -> VALIDATED -> FINALIZED, and FINALIZED -> REVERSED). Only a
// FINALIZED journal is posted accounting truth; a REVERSED one is not.
const GLJournalStatusFinalized = "FINALIZED"

// ValidCurrencyCode is general-ledger-svc's own rule (three upper-case ASCII
// letters), applied when a record is created so a bad code is refused then
// rather than at its first posting.
func ValidCurrencyCode(s string) bool {
	if len(s) != 3 {
		return false
	}
	for i := 0; i < 3; i++ {
		if s[i] < 'A' || s[i] > 'Z' {
			return false
		}
	}
	return true
}

// PostingBacklog is general-ledger-svc's posting backlog for one entity as a
// close sees it: accounting events GL accepted before the cutoff that have not
// reached COMMITTED (SUBMITTED, VALIDATING, READY, FAILED or QUARANTINED).
// Each is a business fact whose accounting consequence is not in the ledger.
type PostingBacklog struct {
	// Count is the whole backlog, from the population's declared row count —
	// not the length of Samples.
	Count int64
	// TooLarge: GL refused to enumerate the population (over its size limit).
	// The count is unknown but certainly not zero.
	TooLarge bool
	// Samples are the first few items, for a blocker message a person can act
	// on without opening another system.
	Samples []PostingBacklogItem
}

// PostingBacklogItem is one unposted accounting event.
type PostingBacklogItem struct {
	Reference     string // the source event id, else the execution id
	Status        string
	FailureReason string
}

// Close requirement kinds (migration 000016).
const (
	CloseRequirementSubledgerControl     = "SUBLEDGER_CONTROL"
	CloseRequirementBankAccountExclusion = "BANK_ACCOUNT_EXCLUSION"
)

// BaselineSubledgerControls are required at every entity's close and cannot be
// removed: ZS-CONTROL-001 §22 names AR and AP among the mandatory subledger
// controls without qualification.
var BaselineSubledgerControls = []string{"AR", "AP"}

// OptionalSubledgerControls are the subledger controls an entity's close
// checklist may add (each is a RunSubledgerControl type).
var OptionalSubledgerControls = []string{"ASSETS", "DEPRECIATION_COMPLETENESS", "INVENTORY_QUANTITY",
	"INVENTORY_VALUE", "PROJECT_REVENUE", "STOCK_COUNT"}

// CloseRequirement is one item of an entity's close checklist (ACC-14).
type CloseRequirement struct {
	RequirementID        string     `json:"requirement_id"`
	TenantID             string     `json:"tenant_id"`
	LegalEntityID        string     `json:"legal_entity_id"`
	Kind                 string     `json:"kind"`
	Subledger            string     `json:"subledger,omitempty"`
	BookID               string     `json:"book_id,omitempty"`
	BankAccountID        string     `json:"bank_account_id,omitempty"`
	Reason               string     `json:"reason,omitempty"`
	CreatedAt            time.Time  `json:"created_at"`
	CreatedByPrincipalID string     `json:"created_by_principal_id"`
	RemovedAt            *time.Time `json:"removed_at,omitempty"`
	RemovedByPrincipalID string     `json:"removed_by_principal_id,omitempty"`
	RemovalReason        string     `json:"removal_reason,omitempty"`
}

// CloseRequirementRequest adds one checklist item.
type CloseRequirementRequest struct {
	LegalEntityID string `json:"legal_entity_id"`
	Kind          string `json:"kind"`
	Subledger     string `json:"subledger,omitempty"`
	BookID        string `json:"book_id,omitempty"`
	BankAccountID string `json:"bank_account_id,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

// RemoveCloseRequirementRequest removes one; the reason is mandatory.
type RemoveCloseRequirementRequest struct {
	Reason string `json:"reason"`
}

// CloseChecklist is an entity's whole close checklist: the fixed baseline
// plus its active requirements.
type CloseChecklist struct {
	LegalEntityID             string             `json:"legal_entity_id"`
	BaselineSubledgerControls []string           `json:"baseline_subledger_controls"`
	RequiredSubledgerControls []CloseRequirement `json:"required_subledger_controls"`
	ExcludedBankAccounts      []CloseRequirement `json:"excluded_bank_accounts"`
}

// BankAccountRef is a bank account as treasury-svc (BNK-01) reports it — the
// fields the close needs to decide scope and name an account in a blocker.
type BankAccountRef struct {
	BankAccountID       string    `json:"bank_account_id"`
	LegalEntityID       string    `json:"legal_entity_id"`
	AccountName         string    `json:"account_name"`
	MaskedAccountNumber string    `json:"masked_account_number"`
	AccountStatus       string    `json:"account_status"`
	CreatedAt           time.Time `json:"created_at"`
}

// BankReconRunDigest mirrors bank-reconciliation-svc's RunStatusDigest.
type BankReconRunDigest struct {
	RunID         string     `json:"run_id"`
	StatementDate string     `json:"statement_date"`
	Status        string     `json:"status"`
	CertifiedAt   *time.Time `json:"certified_at,omitempty"`
}

// BankAccountReconStatus mirrors bank-reconciliation-svc's
// AccountReconciliationStatus: per account, the latest certified run in the
// period and the latest run of any status.
type BankAccountReconStatus struct {
	BankAccountID   string              `json:"bank_account_id"`
	LatestCertified *BankReconRunDigest `json:"latest_certified,omitempty"`
	LatestRun       *BankReconRunDigest `json:"latest_run,omitempty"`

	// AmendmentPending: a governed supersession of an in-period certificate is
	// open (BR-17h/D3.3). ReviewRequiredRunIDs: downstream runs whose review
	// requirement is unresolved (BR-17h/D3.4). Either blocks close sign-off.
	AmendmentPending     bool     `json:"amendment_pending,omitempty"`
	ReviewRequiredRunIDs []string `json:"review_required_run_ids,omitempty"`
}

type expectedVersionKey struct{}

// WithExpectedVersion carries the version the caller read (If-Match) to the store.
func WithExpectedVersion(ctx context.Context, v int64) context.Context {
	return context.WithValue(ctx, expectedVersionKey{}, v)
}

// ExpectedVersion returns the version the caller read, if it sent one.
func ExpectedVersion(ctx context.Context) (int64, bool) {
	v, ok := ctx.Value(expectedVersionKey{}).(int64)
	return v, ok
}
