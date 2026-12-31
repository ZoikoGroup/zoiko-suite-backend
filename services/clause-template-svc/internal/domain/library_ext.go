package domain

import (
	"errors"
	"strings"
	"time"
)

// LEG-06 completion (migration 000006): applicability reads (FindApprovedClause, GetClauseAsOf, GetPlaybook),
// CompareClauseVersions, new versions of approved clauses, clause metadata, deviation rule decisions.

var (
	ErrNoApplicableClause   = errors.New("no clause is in force for this category and jurisdiction on that date; auto-assembly is blocked")
	ErrConflictingClauses   = errors.New("more than one clause is in force for this category and jurisdiction on that date; auto-assembly is blocked until the playbook is resolved")
	ErrClauseVersionMissing = errors.New("clause version not found")
	ErrTemplateClauses      = errors.New("the template names clauses that are not in force; it cannot be approved")
	ErrNewVersionStatus     = errors.New("a new version can only be made from an APPROVED or ACTIVE clause")
)

// InvalidFact is a request that is wrong in itself (400).
type InvalidFact string

func (e InvalidFact) Error() string { return string(e) }

// ClauseSummary is a clause with the facts applicability and evidence reads need.
type ClauseSummary struct {
	ClauseID       string `json:"clause_id"`
	LegalEntityID  string `json:"legal_entity_id"`
	Title          string `json:"title"`
	Category       string `json:"category"`
	JurisdictionID string `json:"jurisdiction_id"`
	Version        int    `json:"version"`
	Status         string `json:"status"`
	// BodyHash is the sha256 of the clause text.
	BodyHash               string     `json:"body_hash"`
	EffectiveFrom          string     `json:"effective_from"`
	EffectiveTo            *string    `json:"effective_to,omitempty"`
	Language               *string    `json:"language,omitempty"`
	Risk                   *string    `json:"risk_classification,omitempty"`
	PolicyTags             []string   `json:"policy_tags"`
	ContractTypes          []string   `json:"contract_types"`
	ApprovalOwner          *string    `json:"approval_owner,omitempty"`
	AuthoredByAI           bool       `json:"authored_by_ai"`
	CreatedBy              string     `json:"created_by"`
	SubmittedBy            *string    `json:"submitted_by,omitempty"`
	ApprovedBy             *string    `json:"approved_by,omitempty"`
	ApprovedAt             *time.Time `json:"approved_at,omitempty"`
	ActivatedAt            *time.Time `json:"activated_at,omitempty"`
	RetiredAt              *time.Time `json:"retired_at,omitempty"`
	SupersededAt           *time.Time `json:"superseded_at,omitempty"`
	SupersededBy           *string    `json:"superseded_by,omitempty"`
	RowVersion             int64      `json:"row_version"`
	FamilyID               string     `json:"family_id"`
	SupersedesClauseID     *string    `json:"supersedes_clause_id,omitempty"`
	HumanReviewConfirmedBy *string    `json:"human_review_confirmed_by,omitempty"`
}

// Standing says where a clause stood on a date.
type Standing string

const (
	StandingInForce         Standing = "IN_FORCE"
	StandingNotYetApproved  Standing = "NOT_YET_APPROVED"
	StandingNotYetActive    Standing = "NOT_YET_ACTIVE"
	StandingBeforeEffective Standing = "BEFORE_EFFECTIVE_DATE"
	StandingAfterEffective  Standing = "AFTER_EFFECTIVE_DATE"
	StandingRetired         Standing = "RETIRED"
	StandingSuperseded      Standing = "SUPERSEDED"
)

// StandingOn is where the clause stood on date (YYYY-MM-DD), from its own dated facts alone.
func (c *ClauseSummary) StandingOn(date string) Standing {
	day := func(t *time.Time) string { return t.UTC().Format("2006-01-02") }
	switch {
	case c.ApprovedAt == nil || day(c.ApprovedAt) > date:
		return StandingNotYetApproved
	case c.ActivatedAt == nil || day(c.ActivatedAt) > date:
		return StandingNotYetActive
	case c.RetiredAt != nil && day(c.RetiredAt) <= date:
		return StandingRetired
	case c.SupersededAt != nil && day(c.SupersededAt) <= date:
		return StandingSuperseded
	case c.EffectiveFrom > date:
		return StandingBeforeEffective
	case c.EffectiveTo != nil && *c.EffectiveTo < date:
		return StandingAfterEffective
	}
	return StandingInForce
}

type ClauseAsOf struct {
	ClauseID string        `json:"clause_id"`
	Date     string        `json:"date"`
	Standing Standing      `json:"standing"`
	Clause   ClauseSummary `json:"clause"`
	// InForce is the member of the clause's family that was in force on the date, which may be a later or earlier
	// version than the one asked about. Nil when none was.
	InForce *ClauseSummary `json:"in_force,omitempty"`
}

type VersionFieldChange struct {
	Field string `json:"field"`
	From  any    `json:"from"`
	To    any    `json:"to"`
}

type ClauseComparison struct {
	ClauseID    string               `json:"clause_id"`
	FromVersion int                  `json:"from_version"`
	ToVersion   int                  `json:"to_version"`
	FromHash    string               `json:"from_body_hash"`
	ToHash      string               `json:"to_body_hash"`
	Changes     []VersionFieldChange `json:"changes"`
	// LinesAdded / LinesRemoved compare the text by line: a line present in one version and not the other.
	LinesAdded   []string `json:"lines_added"`
	LinesRemoved []string `json:"lines_removed"`
	Identical    bool     `json:"identical"`
}

type ClauseMetadata struct {
	Language      *string   `json:"language,omitempty"`
	Risk          *string   `json:"risk_classification,omitempty"`
	PolicyTags    *[]string `json:"policy_tags,omitempty"`
	ContractTypes *[]string `json:"contract_types,omitempty"`
	ApprovalOwner *string   `json:"approval_owner,omitempty"`
}

func (m *ClauseMetadata) Validate() error {
	if m.Language == nil && m.Risk == nil && m.PolicyTags == nil && m.ContractTypes == nil && m.ApprovalOwner == nil {
		return InvalidFact("nothing to change: send at least one of language, risk_classification, policy_tags, contract_types, approval_owner")
	}
	if m.Risk != nil {
		v := strings.ToUpper(strings.TrimSpace(*m.Risk))
		if !RiskClassification(v).IsValid() {
			return InvalidFact("risk_classification must be one of LOW, MEDIUM, HIGH, CRITICAL")
		}
		m.Risk = &v
	}
	clean := func(in *[]string) {
		if in == nil {
			return
		}
		out := []string{}
		for _, s := range *in {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
		*in = out
	}
	clean(m.PolicyTags)
	if m.ContractTypes != nil {
		clean(m.ContractTypes)
		for i, s := range *m.ContractTypes {
			(*m.ContractTypes)[i] = strings.ToUpper(s)
		}
	}
	return nil
}

type PlaybookEntry struct {
	Clause         ClauseSummary   `json:"clause"`
	DeviationRules []DeviationRule `json:"deviation_rules"`
}

// Playbook is what is in force for a jurisdiction on a date: the clauses, and the approved deviations (with their
// fallback positions) that may be used against them.
type Playbook struct {
	JurisdictionID string          `json:"jurisdiction_id"`
	LegalEntityID  string          `json:"legal_entity_id,omitempty"`
	AsOf           string          `json:"as_of"`
	Entries        []PlaybookEntry `json:"entries"`
	// GeneralDeviationRules apply to the jurisdiction and name no clause.
	GeneralDeviationRules []DeviationRule `json:"general_deviation_rules"`
	// Conflicts lists categories with more than one clause in force. Auto-assembly is blocked for them.
	Conflicts []string `json:"conflicts"`
}

type DecideDeviationRequest struct {
	Note string `json:"note"`
}

func (r *DecideDeviationRequest) Validate() error {
	r.Note = strings.TrimSpace(r.Note)
	if r.Note == "" {
		return InvalidFact("note is required")
	}
	return nil
}

// ClauseEvidence is the evidence record for a clause: who authored, reviewed and approved it, the hash of its text,
// its applicability metadata and its history.
type ClauseEvidence struct {
	Clause   ClauseSummary         `json:"clause"`
	History  []ClauseEvidenceEntry `json:"history"`
	Approval []string              `json:"approval_trail"`
}

type ClauseEvidenceEntry struct {
	VersionNumber int       `json:"version_number"`
	Status        string    `json:"status"`
	BodyHash      string    `json:"body_hash"`
	ChangeSummary string    `json:"change_summary"`
	ActorID       *string   `json:"actor_id,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

// TemplateClauseProblem names one clause a template relies on that is not in force.
type TemplateClauseProblem struct {
	ClauseID string `json:"clause_id"`
	Problem  string `json:"problem"` // NOT_FOUND or the standing
}
