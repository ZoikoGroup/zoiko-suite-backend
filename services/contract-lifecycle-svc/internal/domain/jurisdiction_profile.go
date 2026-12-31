package domain

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// CTO directive Q9: draft-only tolerance for an unknown jurisdiction, with a gate on the protected actions.
//
// Three different situations are never mixed up:
//   - a jurisdiction identifier that is not even well-formed -> 422 (JurisdictionFieldError);
//   - a well-formed geography for which no certified applicable rule pack has been confirmed -> the contract is
//     stored and reported NOT_CHECKED, with a warning, and may be drafted or imported, but never presented as checked;
//   - jurisdiction-rules-svc unreachable -> 503 on a PROTECTED action only (handler), never on a draft.

// Jurisdiction review states of a contract. There is deliberately no "VERIFIED"/"CHECKED" state short of a certified
// JURISDICTION review.
const (
	JurisdictionNotChecked = "NOT_CHECKED"
	JurisdictionCertified  = "CERTIFIED"
)

// Gate modes. A contract without a profile row is a legacy contract.
const (
	JurisdictionGateEnforced = "ENFORCED"
	JurisdictionGateLegacy   = "LEGACY"
)

// Provenance of a contract record.
const (
	ProvenanceNative             = "NATIVE"
	ProvenanceImportedUnverified = "IMPORTED_UNVERIFIED"
)

// Stable error codes of the jurisdiction gate.
const (
	CodeJurisdictionReviewRequired = "jurisdiction_review_required" // approval, where policy requires a JURISDICTION review
	CodeJurisdictionNotCertified   = "jurisdiction_not_certified"   // sending, execution, regulatory submission, deadline certification
	CodeUnverifiedImport           = "unverified_import_not_activatable"
	CodeRulesUnavailable           = "jurisdiction_rules_unavailable" // 503, protected actions only
)

// Protected actions the gate is evaluated for.
const (
	ActionApprove                = "APPROVE"
	ActionSendForSignature       = "SEND_FOR_SIGNATURE"
	ActionExecute                = "EXECUTE"
	ActionRegulatorySubmission   = "REGULATORY_SUBMISSION"
	ActionLegalDeadlineCertified = "LEGAL_DEADLINE_CERTIFICATION"
)

// ValidJurisdictionAction reports whether a is one of the protected actions.
func ValidJurisdictionAction(a string) bool {
	switch a {
	case ActionApprove, ActionSendForSignature, ActionExecute, ActionRegulatorySubmission, ActionLegalDeadlineCertified:
		return true
	}
	return false
}

// JurisdictionProfile carries the jurisdiction facts of a contract that are not the governing law (that stays
// Contract.Jurisdiction), each as its own field, plus where the jurisdiction review stands. It is embedded in Contract,
// so these fields appear flat in the JSON. JurisdictionGate == "" means "not loaded".
type JurisdictionProfile struct {
	JurisdictionReview        string     `json:"jurisdiction_review,omitempty"`
	JurisdictionGate          string     `json:"jurisdiction_gate,omitempty"`
	Provenance                string     `json:"provenance,omitempty"`
	ImportSourceReference     string     `json:"import_source_reference,omitempty"`
	ImportSourceSHA256        string     `json:"import_source_sha256,omitempty"`
	// ScanStatus is the malware-scan state of an IMPORTED_UNVERIFIED instrument (NOT_SCANNED, NOT_CONFIGURED, CLEAN,
	// INFECTED, ERROR); empty for a native contract. It never makes an import verified.
	ScanStatus                string     `json:"scan_status,omitempty"`
	ForumJurisdiction         string     `json:"forum_jurisdiction,omitempty"`
	IncorporationJurisdiction string     `json:"incorporation_jurisdiction,omitempty"`
	PerformanceLocation       string     `json:"performance_location,omitempty"`
	RegulatoryRegimes         []string   `json:"regulatory_regimes,omitempty"`
	UnresolvedJurisdictionRef string     `json:"jurisdiction_unresolved_ref,omitempty"`
	JurisdictionCertifiedBy   *string    `json:"jurisdiction_certified_by,omitempty"`
	JurisdictionCertifiedAt   *time.Time `json:"jurisdiction_certified_at,omitempty"`
	// JurisdictionWarning is set whenever the contract is not certified; it is never persisted.
	JurisdictionWarning string `json:"jurisdiction_warning,omitempty"`
}

// LegacyJurisdictionProfile is what a contract with no profile row reads as: NOT_CHECKED, never certified.
func LegacyJurisdictionProfile() JurisdictionProfile {
	return JurisdictionProfile{JurisdictionReview: JurisdictionNotChecked, JurisdictionGate: JurisdictionGateLegacy, Provenance: ProvenanceNative}
}

// WithWarning sets JurisdictionWarning from the profile and the governing-law code. It never says "checked".
func (p *JurisdictionProfile) WithWarning(governing string) {
	p.JurisdictionWarning = ""
	switch {
	case p.Provenance == ProvenanceImportedUnverified:
		p.JurisdictionWarning = "UNVERIFIED historical import: recorded as evidence of an externally executed instrument only. " +
			"It is not verified and cannot be approved, sent, executed or activated through this service."
	case p.JurisdictionReview != JurisdictionCertified:
		w := "Jurisdiction review is NOT_CHECKED: no certified applicable rule pack / law, form and applicability review has been recorded. " +
			"Drafting is allowed; approval (where policy requires it), sending for signature, execution, regulatory submissions and legal-deadline certification are blocked until a JURISDICTION review is approved."
		if governing == "" && p.UnresolvedJurisdictionRef != "" {
			w += " The jurisdiction is recorded only as an unresolved reference (" + p.UnresolvedJurisdictionRef + ")."
		} else if governing == "" {
			w += " No governing-law jurisdiction is recorded."
		}
		p.JurisdictionWarning = w
	}
}

// JurisdictionFieldError is a syntactically invalid jurisdiction input; the handler answers 422 with Code.
type JurisdictionFieldError struct{ Code, Message string }

func (e *JurisdictionFieldError) Error() string { return e.Message }

var (
	geoRe    = regexp.MustCompile(`^[A-Z0-9][A-Z0-9_-]{1,15}$`)
	regimeRe = regexp.MustCompile(`^[A-Z0-9][A-Z0-9_.:-]{1,63}$`)
)

// MaxRegulatoryRegimes bounds the regimes list; MaxUnresolvedRefLen bounds the raw reference.
const (
	MaxRegulatoryRegimes = 20
	MaxUnresolvedRefLen  = 200
)

// NormalizeGeography validates one geography field (forum, incorporation jurisdiction, performance location).
func NormalizeGeography(field, code, s string) (string, error) {
	s = strings.ToUpper(strings.TrimSpace(s))
	if s == "" {
		return "", nil
	}
	if !geoRe.MatchString(s) {
		return "", &JurisdictionFieldError{Code: code, Message: fmt.Sprintf("%s must be 2-16 characters of A-Z, 0-9, '-' or '_' (e.g. GB, US-DE)", field)}
	}
	return s, nil
}

// NormalizeRegimes validates the applicable regulatory regime identifiers (e.g. GDPR, UK-GDPR, HIPAA).
func NormalizeRegimes(in []string) ([]string, error) {
	if len(in) > MaxRegulatoryRegimes {
		return nil, &JurisdictionFieldError{Code: "invalid_regulatory_regime", Message: fmt.Sprintf("at most %d regulatory regimes", MaxRegulatoryRegimes)}
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, r := range in {
		r = strings.ToUpper(strings.TrimSpace(r))
		if !regimeRe.MatchString(r) {
			return nil, &JurisdictionFieldError{Code: "invalid_regulatory_regime",
				Message: "each regulatory regime must be 2-64 characters of A-Z, 0-9, '-', '_', '.' or ':'"}
		}
		if !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	return out, nil
}

// NormalizeUnresolvedRef validates an explicitly unresolved raw jurisdiction reference: free text a human wrote that
// has not been resolved to a jurisdiction code. It is kept verbatim (trimmed) and never treated as a code.
func NormalizeUnresolvedRef(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if len([]rune(s)) > MaxUnresolvedRefLen {
		return "", &JurisdictionFieldError{Code: "invalid_jurisdiction_ref", Message: fmt.Sprintf("jurisdiction_unresolved_ref must be at most %d characters", MaxUnresolvedRefLen)}
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return "", &JurisdictionFieldError{Code: "invalid_jurisdiction_ref", Message: "jurisdiction_unresolved_ref must not contain control characters"}
		}
	}
	return s, nil
}

// JurisdictionBlock is a protected action refused by the jurisdiction gate. Code is stable.
type JurisdictionBlock struct {
	Code   string
	Action string
	Reason string
}

func (e *JurisdictionBlock) Error() string { return e.Reason }

// EvaluateJurisdictionGate decides whether the protected action may proceed for a contract with this profile.
// policyRequires is whether a tenant review policy requires a JURISDICTION review for the contract; it only matters for
// APPROVE. A nil result means the action is not blocked by jurisdiction. A LEGACY contract is not blocked (it keeps
// working) but still reads NOT_CHECKED.
func EvaluateJurisdictionGate(p JurisdictionProfile, action string, policyRequires bool) *JurisdictionBlock {
	if p.Provenance == ProvenanceImportedUnverified {
		return &JurisdictionBlock{Code: CodeUnverifiedImport, Action: action,
			Reason: importBlockReason(p)}
	}
	certified := p.JurisdictionReview == JurisdictionCertified
	if action == ActionApprove {
		if policyRequires && !certified {
			return &JurisdictionBlock{Code: CodeJurisdictionReviewRequired, Action: action,
				Reason: "policy requires a certified JURISDICTION review before approval; none is approved for this version"}
		}
		return nil
	}
	if p.JurisdictionGate == JurisdictionGateLegacy {
		return nil
	}
	if !certified {
		return &JurisdictionBlock{Code: CodeJurisdictionNotCertified, Action: action,
			Reason: "the jurisdiction review is NOT_CHECKED: " + action + " is blocked until the law/form/applicability review is certified (approve a JURISDICTION review)"}
	}
	return nil
}

// importBlockReason explains why an imported instrument is refused, naming its scan state. The refusal does not depend
// on the scan: even CLEAN leaves the provenance block in place.
func importBlockReason(p JurisdictionProfile) string {
	r := "this contract is an UNVERIFIED historical import and cannot be activated as verified"
	if ImportScanBlocks(p.ScanStatus) {
		st := p.ScanStatus
		if st == "" {
			st = ScanNotScanned
		}
		r += "; its malware scan status is " + st + " (quarantined until a CLEAN result is recorded)"
	}
	return r
}
