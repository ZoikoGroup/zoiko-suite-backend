package domain

// LEG-12 licence evaluation: jurisdiction-rules-svc derives a licence's validity window from a released LICENCE_TYPE
// rule (POST /v1/licences:evaluate). obligations-svc records the answer with its provenance and derives the offsets a
// clock milestone needs from the upstream dates; it never computes a validity date itself.

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// LicenceOutcomeEvaluated is the one outcome that carries a validity window.
const LicenceOutcomeEvaluated = "LICENCE_EVALUATED"

// Licence statuses, as jurisdiction-rules-svc names them.
var LicenceStatuses = map[string]bool{"NOT_YET_VALID": true, "ACTIVE": true, "RENEWAL_WINDOW": true, "IN_GRACE": true, "EXPIRED": true}

// ErrLicenceEvaluatorNotConfigured is returned when no jurisdiction-rules-svc connection is configured for licences.
// The connector is then NOT_CONFIGURED: nothing is evaluated and nothing is invented.
var ErrLicenceEvaluatorNotConfigured = errors.New("licence evaluation connector not configured")

// ErrLicenceAnswerInconsistent is returned when an upstream answer contradicts itself (for example a renewal window
// that opens after expiry). The answer is refused, not repaired.
var ErrLicenceAnswerInconsistent = errors.New("jurisdiction-rules-svc licence answer is inconsistent")

// ErrLicenceEvaluationNotFound is returned for an id outside the caller's tenant.
var ErrLicenceEvaluationNotFound = errors.New("licence evaluation not found")

const licenceDayLayout = "2006-01-02"

// LicenceAnswer is what jurisdiction-rules-svc answered for one licence, verbatim.
type LicenceAnswer struct {
	DecisionID         string
	Outcome            string
	Status             string
	ValidUntil         string
	RenewalWindowOpens string
	GraceEndsOn        string
	DaysToExpiry       *int
	EvidenceRequired   []string
	Explanation        []string
	PackRef            string
	PackVersion        string
	PackVersionID      string
	RuleID             string
	RuleContentDigest  string
	// Raw is the upstream body as received.
	Raw json.RawMessage
}

// LicenceEvaluation is one recorded answer.
type LicenceEvaluation struct {
	EvaluationID       string          `json:"evaluation_id"`
	TenantID           string          `json:"tenant_id"`
	LegalEntityID      string          `json:"legal_entity_id"`
	ObligationID       *string         `json:"obligation_id,omitempty"`
	JurisdictionCode   string          `json:"jurisdiction_code"`
	LicenceCode        string          `json:"licence_code"`
	IssueDate          string          `json:"issue_date"`
	StatedExpiryDate   *string         `json:"stated_expiry_date,omitempty"`
	AsOf               string          `json:"as_of"`
	Outcome            string          `json:"outcome"`
	LicenceStatus      *string         `json:"licence_status,omitempty"`
	ValidUntil         *string         `json:"valid_until,omitempty"`
	RenewalWindowOpens *string         `json:"renewal_window_opens,omitempty"`
	GraceEndsOn        *string         `json:"grace_ends_on,omitempty"`
	DaysToExpiry       *int            `json:"days_to_expiry,omitempty"`
	RenewalOffsetDays  *int            `json:"renewal_offset_days,omitempty"`
	GraceOffsetDays    *int            `json:"grace_offset_days,omitempty"`
	EvidenceRequired   []string        `json:"evidence_required"`
	Explanation        json.RawMessage `json:"explanation"`
	DecisionID         *string         `json:"decision_id,omitempty"`
	PackRef            *string         `json:"pack_ref,omitempty"`
	PackVersion        *string         `json:"pack_version,omitempty"`
	PackVersionID      *string         `json:"pack_version_id,omitempty"`
	RuleID             *string         `json:"rule_id,omitempty"`
	RuleContentDigest  *string         `json:"rule_content_digest,omitempty"`
	IdempotencyKey     string          `json:"idempotency_key"`
	CorrelationID      string          `json:"correlation_id,omitempty"`
	CreatedBy          string          `json:"created_by"`
	CreatedAt          time.Time       `json:"created_at"`
	// CertificationStatus is always LEGACY_UNVERIFIED: this record is the upstream licence window verbatim and never certified
	// a clock. Certified deadlines are licence deadline evaluations (migration 000021).
	CertificationStatus string `json:"certification_status"`
	Certified           bool   `json:"certified"`
	// DerivedMilestones are the clock milestones the offsets imply, relative to valid_until. Computed on read.
	DerivedMilestones []MilestoneSpec `json:"derived_milestones,omitempty"`
}

// RecordLicenceParams is one evaluation to record.
type RecordLicenceParams struct {
	LegalEntityID    string
	ObligationID     string
	JurisdictionCode string
	LicenceCode      string
	IssueDate        string
	StatedExpiryDate string
	AsOf             string
	Answer           LicenceAnswer
	// RenewalOffsetDays / GraceOffsetDays come from Offsets.
	RenewalOffsetDays *int
	GraceOffsetDays   *int
	Request           json.RawMessage
	IdempotencyKey    string
	RequestHash       string
	CorrelationID     string
	Actor             string
}

// CreateLicenceEvaluationRequest is the body of POST /v1/licence-evaluations.
type CreateLicenceEvaluationRequest struct {
	LegalEntityID string  `json:"legal_entity_id"`
	ObligationID  string  `json:"obligation_id,omitempty"`
	Jurisdiction  string  `json:"jurisdiction"`
	LicenceCode   string  `json:"licence_code"`
	IssueDate     string  `json:"issue_date"`
	ExpiryDate    *string `json:"expiry_date,omitempty"`
	AsOf          string  `json:"as_of"`
	PackRef       string  `json:"pack_ref,omitempty"`
	PackVersion   string  `json:"pack_version,omitempty"`
}

func validDay(s string) bool {
	_, err := time.Parse(licenceDayLayout, s)
	return err == nil
}

// Validate names the first problem ("" field if none).
func (r CreateLicenceEvaluationRequest) Validate() (field, why string) {
	switch {
	case strings.TrimSpace(r.LegalEntityID) == "":
		return "legal_entity_id", "legal_entity_id is required"
	case strings.TrimSpace(r.Jurisdiction) == "":
		return "jurisdiction", "jurisdiction is required"
	case strings.TrimSpace(r.LicenceCode) == "":
		return "licence_code", "licence_code is required"
	case !validDay(r.IssueDate):
		return "issue_date", "issue_date must be YYYY-MM-DD"
	case r.ExpiryDate != nil && !validDay(*r.ExpiryDate):
		return "expiry_date", "expiry_date must be YYYY-MM-DD"
	case !validDay(r.AsOf):
		return "as_of", "as_of must be YYYY-MM-DD"
	}
	return "", ""
}

func parseDay(s string) (time.Time, bool) {
	t, err := time.Parse(licenceDayLayout, s)
	return t, err == nil
}

// Offsets derives the clock offsets from an evaluated answer, in whole days relative to valid_until:
// renewal is <= 0 (the renewal window opens BEFORE expiry, the negative offset the obligation rule calculation cannot
// express) and grace is >= 0. A date the answer does not carry yields a nil offset. An answer whose dates contradict
// each other (renewal after expiry, grace before expiry) is refused with ErrLicenceAnswerInconsistent.
func (a LicenceAnswer) Offsets() (renewal, grace *int, err error) {
	if a.Outcome != LicenceOutcomeEvaluated {
		return nil, nil, nil
	}
	until, ok := parseDay(a.ValidUntil)
	if !ok {
		return nil, nil, fmt.Errorf("%w: valid_until %q is not a date", ErrLicenceAnswerInconsistent, a.ValidUntil)
	}
	days := func(s string) (int, bool, error) {
		if s == "" {
			return 0, false, nil
		}
		t, ok := parseDay(s)
		if !ok {
			return 0, false, fmt.Errorf("%w: %q is not a date", ErrLicenceAnswerInconsistent, s)
		}
		return int(t.Sub(until).Hours() / 24), true, nil
	}
	if d, present, derr := days(a.RenewalWindowOpens); derr != nil {
		return nil, nil, derr
	} else if present {
		if d > 0 {
			return nil, nil, fmt.Errorf("%w: the renewal window opens %d day(s) after expiry", ErrLicenceAnswerInconsistent, d)
		}
		renewal = &d
	}
	if d, present, derr := days(a.GraceEndsOn); derr != nil {
		return nil, nil, derr
	} else if present {
		if d < 0 {
			return nil, nil, fmt.Errorf("%w: the grace period ends %d day(s) before expiry", ErrLicenceAnswerInconsistent, -d)
		}
		grace = &d
	}
	return renewal, grace, nil
}

// LicenceMilestones turns stored offsets into the milestone specs a clock on valid_until takes: a WARNING at the
// (negative) renewal offset and an ESCALATION at the end of grace. An offset a milestone cannot carry (more than a
// year from due_at, see ValidMilestone) is left out rather than clamped.
func LicenceMilestones(renewal, grace *int) []MilestoneSpec {
	var out []MilestoneSpec
	add := func(m MilestoneSpec) {
		if ValidMilestone(m) == "" {
			out = append(out, m)
		}
	}
	if renewal != nil {
		add(MilestoneSpec{Kind: MilestoneWarning, OffsetSeconds: int64(*renewal) * 86400, Action: ActionNotify,
			Params: map[string]any{"basis": "renewal_window_opens"}})
	}
	if grace != nil {
		add(MilestoneSpec{Kind: MilestoneEscalation, OffsetSeconds: int64(*grace) * 86400, Action: ActionNotify,
			Params: map[string]any{"basis": "grace_ends_on"}})
	}
	return out
}
