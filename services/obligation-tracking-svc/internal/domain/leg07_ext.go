package domain

import (
	"errors"
	"strings"
	"time"
)

// LEG-07 completion (migration 000005): evidence, the due schedule, overdue-critical, the contract obligation map and
// the due sweep.

var (
	ErrEvidenceRequired    = errors.New("evidence is required before this step; record it with POST /v1/obligations/{id}/evidence")
	ErrContractNotExecuted = errors.New("the source contract has not been executed; an obligation is activated from an executed contract")
)

type InvalidFact string

func (e InvalidFact) Error() string { return string(e) }

type EvidenceKind string

const (
	EvidenceSourceSpan          EvidenceKind = "SOURCE_SPAN"
	EvidenceSourceContractCheck EvidenceKind = "SOURCE_CONTRACT_CHECK"
	EvidenceCompletion          EvidenceKind = "COMPLETION"
	EvidenceBreach              EvidenceKind = "BREACH"
	EvidenceWaiver              EvidenceKind = "WAIVER"
	EvidenceNotice              EvidenceKind = "NOTICE"
	EvidenceDispute             EvidenceKind = "DISPUTE"
	EvidenceOther               EvidenceKind = "OTHER"
)

func (k EvidenceKind) Valid() bool {
	switch k {
	case EvidenceSourceSpan, EvidenceSourceContractCheck, EvidenceCompletion, EvidenceBreach, EvidenceWaiver,
		EvidenceNotice, EvidenceDispute, EvidenceOther:
		return true
	}
	return false
}

type ObligationEvidence struct {
	EvidenceID   string    `json:"evidence_id"`
	ObligationID string    `json:"obligation_id"`
	Kind         string    `json:"kind"`
	Reference    string    `json:"reference"`
	Description  string    `json:"description,omitempty"`
	RecordedBy   string    `json:"recorded_by"`
	RecordedAt   time.Time `json:"recorded_at"`
}

type RecordEvidenceRequest struct {
	Kind        string `json:"kind"`
	Reference   string `json:"reference"`
	Description string `json:"description,omitempty"`
	RecordedBy  string `json:"recorded_by,omitempty"`
}

func (r *RecordEvidenceRequest) Validate() error {
	r.Kind, r.Reference, r.Description = strings.ToUpper(strings.TrimSpace(r.Kind)), strings.TrimSpace(r.Reference), strings.TrimSpace(r.Description)
	k := EvidenceKind(r.Kind)
	if !k.Valid() || k == EvidenceSourceContractCheck {
		return InvalidFact("kind must be one of SOURCE_SPAN, COMPLETION, BREACH, WAIVER, NOTICE, DISPUTE, OTHER")
	}
	if r.Reference == "" {
		return InvalidFact("reference is required: the document or vault record that is the evidence")
	}
	return nil
}

// EvidenceSummary says what evidence an obligation holds, by kind.
type EvidenceSummary struct {
	ObligationID string               `json:"obligation_id"`
	ByKind       map[string]int       `json:"by_kind"`
	Evidence     []ObligationEvidence `json:"evidence"`
	// CompletionEvidence is "PRESENT" or "NOT_PROVIDED"; likewise for the other closing facts when they apply.
	CompletionEvidence string `json:"completion_evidence"`
}

// DueSchedule is the open obligations in date order, split into what is already late and what is coming.
type DueSchedule struct {
	AsOf       string       `json:"as_of"`
	WindowDays int          `json:"window_days"`
	Overdue    []Obligation `json:"overdue"`
	DueSoon    []Obligation `json:"due_soon"`
	// Later counts open obligations due after the window; they are not listed.
	Later int `json:"later"`
	// HeldByDispute counts the overdue obligations that carry an open dispute case. They are still listed in Overdue, with
	// their dispute_overlay badge; an open case never hides an overdue obligation.
	HeldByDispute int `json:"held_by_dispute"`
}

// ContractObligationMap is every obligation derived from one contract, with where each stands.
type ContractObligationMap struct {
	ContractID  string                   `json:"contract_id"`
	Total       int                      `json:"total"`
	ByStatus    map[ObligationStatus]int `json:"by_status"`
	Obligations []MappedObligation       `json:"obligations"`
}

type MappedObligation struct {
	Obligation
	EvidenceCount int `json:"evidence_count"`
}

// ScheduleBasis is what Schedule additionally records: the clause span the obligation comes from and what was learned
// about the source contract. Both are stored as evidence of the certification.
type ScheduleBasis struct {
	SourceSpan            string `json:"source_span,omitempty"`
	SourceContractVersion *int   `json:"source_contract_version,omitempty"`
	// SourceCheck is filled by the handler from the contract service: EXECUTED, NOT_EXECUTED, NOT_FOUND or NOT_CHECKED.
	SourceCheck string `json:"-"`
}
