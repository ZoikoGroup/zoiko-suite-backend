package domain

import (
	"errors"
	"time"
)

// Evaluations and the gap register, restored beside the Doc 04 §13.1
// ComplianceStatus record (types.go). They were removed by 207afd79 while the
// console still evaluates compliance from obligation counts and keeps a gap
// register with resolution by a second principal. They live in the legacy
// tables compliance_status_records and compliance_gaps (000001), which main
// still creates, so neither changes the ComplianceStatus model.

var (
	ErrStatusRecordNotFound = errors.New("compliance status record not found")
	ErrGapNotFound          = errors.New("compliance gap not found")
	ErrGapAlreadyResolved   = errors.New("compliance gap is already resolved")

	// ErrSegregationOfDuties is a resolve by the principal who logged the
	// gap: logging and resolving must be done by different principals.
	ErrSegregationOfDuties = errors.New("the principal who logged the compliance gap may not resolve it")

	// ErrActorRequired is a write that reached the store without the
	// gateway-verified principal that performs it.
	ErrActorRequired = errors.New("acting principal is required")
)

// EvaluationStatus is the outcome of an evaluation from obligation counts. It
// is not ComplianceStatusCode: an evaluation is scored, a status is recorded.
type EvaluationStatus string

const (
	EvaluationCompliant    EvaluationStatus = "COMPLIANT"
	EvaluationWarning      EvaluationStatus = "WARNING"
	EvaluationNonCompliant EvaluationStatus = "NON_COMPLIANT"
	EvaluationUnderReview  EvaluationStatus = "UNDER_REVIEW"
)

type GapSeverity string

const (
	SeverityLow      GapSeverity = "LOW"
	SeverityMedium   GapSeverity = "MEDIUM"
	SeverityHigh     GapSeverity = "HIGH"
	SeverityCritical GapSeverity = "CRITICAL"
)

type GapStatus string

const (
	GapOpen          GapStatus = "OPEN"
	GapInRemediation GapStatus = "IN_REMEDIATION"
	GapResolved      GapStatus = "RESOLVED"
	GapDismissed     GapStatus = "DISMISSED"
)

// ComplianceHealth is an evaluated compliance state for an entity, jurisdiction
// and domain (one row per combination; a new evaluation replaces it).
type ComplianceHealth struct {
	StatusID             string           `json:"status_id"`
	TenantID             string           `json:"tenant_id"`
	LegalEntityID        string           `json:"legal_entity_id"`
	JurisdictionID       string           `json:"jurisdiction_id"`
	DomainName           string           `json:"domain_name"`
	OverallStatus        EvaluationStatus `json:"overall_status"`
	HealthScore          float64          `json:"health_score"`
	TotalObligations     int              `json:"total_obligations"`
	FulfilledObligations int              `json:"fulfilled_obligations"`
	PendingObligations   int              `json:"pending_obligations"`
	OverdueObligations   int              `json:"overdue_obligations"`
	OpenExceptions       int              `json:"open_exceptions"`
	LastEvaluatedAt      time.Time        `json:"last_evaluated_at"`
	Notes                string           `json:"notes,omitempty"`
	EffectiveFrom        string           `json:"effective_from"`
	EffectiveTo          *string          `json:"effective_to,omitempty"`
	CreatedBy            string           `json:"created_by"`
	CreatedAt            time.Time        `json:"created_at"`
	UpdatedAt            time.Time        `json:"updated_at"`
}

// ComplianceGap is an identified compliance deficit.
type ComplianceGap struct {
	GapID           string      `json:"gap_id"`
	TenantID        string      `json:"tenant_id"`
	LegalEntityID   string      `json:"legal_entity_id"`
	JurisdictionID  string      `json:"jurisdiction_id"`
	DomainName      string      `json:"domain_name"`
	GapType         string      `json:"gap_type"`
	Severity        GapSeverity `json:"severity"`
	SourceReference string      `json:"source_reference,omitempty"`
	Description     string      `json:"description"`
	RemediationPlan string      `json:"remediation_plan,omitempty"`
	Status          GapStatus   `json:"status"`
	DetectedAt      time.Time   `json:"detected_at"`
	ResolvedAt      *time.Time  `json:"resolved_at,omitempty"`
	// CreatedBy / ResolvedBy are the principals that logged and resolved the
	// gap (nil on gaps logged before they were recorded).
	CreatedBy  *string   `json:"created_by,omitempty"`
	ResolvedBy *string   `json:"resolved_by,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// EvaluateComplianceRequest is the payload to evaluate compliance from counts.
type EvaluateComplianceRequest struct {
	LegalEntityID        string `json:"legal_entity_id"`
	JurisdictionID       string `json:"jurisdiction_id"`
	DomainName           string `json:"domain_name"`
	TotalObligations     int    `json:"total_obligations"`
	FulfilledObligations int    `json:"fulfilled_obligations"`
	PendingObligations   int    `json:"pending_obligations"`
	OverdueObligations   int    `json:"overdue_obligations"`
	OpenExceptions       int    `json:"open_exceptions"`
	Notes                string `json:"notes,omitempty"`
	EffectiveFrom        string `json:"effective_from"`
	CreatedBy            string `json:"created_by"`
}

// CreateGapRequest is the payload to log a compliance gap.
type CreateGapRequest struct {
	LegalEntityID   string      `json:"legal_entity_id"`
	JurisdictionID  string      `json:"jurisdiction_id"`
	DomainName      string      `json:"domain_name"`
	GapType         string      `json:"gap_type"`
	Severity        GapSeverity `json:"severity"`
	SourceReference string      `json:"source_reference,omitempty"`
	Description     string      `json:"description"`
	RemediationPlan string      `json:"remediation_plan,omitempty"`
}

// ResolveGapRequest is the payload to mark a gap resolved.
type ResolveGapRequest struct {
	RemediationNotes string `json:"remediation_notes,omitempty"`
}

// CalculateHealthScore computes a health score (0-100) and overall status.
func (c *ComplianceHealth) CalculateHealthScore() {
	if c.TotalObligations <= 0 {
		if c.OverdueObligations > 0 || c.OpenExceptions > 0 {
			c.HealthScore = 50.00
			c.OverallStatus = EvaluationWarning
			return
		}
		c.HealthScore = 100.00
		c.OverallStatus = EvaluationCompliant
		return
	}

	score := (float64(c.FulfilledObligations) / float64(c.TotalObligations)) * 100.00
	// Deduct penalties for overdue obligations and open exceptions
	score -= float64(c.OverdueObligations) * 15.00
	score -= float64(c.OpenExceptions) * 10.00

	if score < 0 {
		score = 0
	}
	if score > 100 {
		score = 100
	}
	c.HealthScore = score

	switch {
	case score >= 90.00:
		c.OverallStatus = EvaluationCompliant
	case score >= 70.00:
		c.OverallStatus = EvaluationWarning
	default:
		c.OverallStatus = EvaluationNonCompliant
	}
}
