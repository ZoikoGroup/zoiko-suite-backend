package domain

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// CTO directive Q11: the execution gate stays mandatory, and a live e-signature provider is not the only lawful way
// to execute a contract.
//
// An execution policy (versioned DATA, supplied by Legal/counsel) says, for a contract type x governing-law
// jurisdiction x execution form, which formalities are mandatory and what authority is required. This service ships no
// policy content: with no APPROVED policy, verified execution is blocked. A mandatory formality is never waived
// because a provider is unavailable, and these are kept apart, never collapsed:
//
//	approved (contract status APPROVED)  !=  signed (signature evidence)  !=  executed (execution recorded)  !=  effective
//
// Nothing in this file sets an effective date.

// ExecutionForm is how a contract was (or is to be) executed.
type ExecutionForm string

const (
	FormProviderESign         ExecutionForm = "PROVIDER_ESIGN"
	FormExternalESignEvidence ExecutionForm = "EXTERNAL_ESIGN_EVIDENCE"
	FormWetInkEvidence        ExecutionForm = "WET_INK_EVIDENCE"
	FormNoSignatureProfile    ExecutionForm = "NO_SIGNATURE_PROFILE"
)

// Valid reports whether f is one of the four forms.
func (f ExecutionForm) Valid() bool {
	switch f {
	case FormProviderESign, FormExternalESignEvidence, FormWetInkEvidence, FormNoSignatureProfile:
		return true
	}
	return false
}

// IsEvidenceForm reports whether f is satisfied by submitted external evidence (everything but the provider path).
func (f ExecutionForm) IsEvidenceForm() bool {
	return f == FormExternalESignEvidence || f == FormWetInkEvidence || f == FormNoSignatureProfile
}

// Formality is a mandatory execution formality. None of them can be waived by a missing provider.
type Formality string

const (
	FormalitySignature          Formality = "SIGNATURE"
	FormalityWitness            Formality = "WITNESS"
	FormalityNotary             Formality = "NOTARY"
	FormalitySeal               Formality = "SEAL"
	FormalityQualifiedSignature Formality = "QUALIFIED_SIGNATURE"
)

func (f Formality) valid() bool {
	switch f {
	case FormalitySignature, FormalityWitness, FormalityNotary, FormalitySeal, FormalityQualifiedSignature:
		return true
	}
	return false
}

// Authority requirements of a policy.
const (
	// AuthorityPlatformSigner: a platform principal signs for the entity and must hold CONTRACT_SIGN within their
	// authority limit (the same check as the provider path's signatory_authority).
	AuthorityPlatformSigner = "PLATFORM_SIGNER_AUTHORITY"
	// AuthorityEvidencedCapacity: every signatory's capacity must be stated in the submitted evidence.
	AuthorityEvidencedCapacity = "EVIDENCED_CAPACITY"
)

// PolicyStatus of an execution policy.
type PolicyStatus string

const (
	PolicyDraft    PolicyStatus = "DRAFT"
	PolicyApproved PolicyStatus = "APPROVED"
	PolicyRetired  PolicyStatus = "RETIRED"
)

// Submission statuses. EXECUTION_EVIDENCE_SUBMITTED is deliberately not EXECUTED: nothing is executed until an
// independent reviewer accepts the evidence.
type SubmissionStatus string

const (
	SubmissionSubmitted SubmissionStatus = "EXECUTION_EVIDENCE_SUBMITTED"
	SubmissionAccepted  SubmissionStatus = "EXECUTION_EVIDENCE_ACCEPTED"
	SubmissionRejected  SubmissionStatus = "EXECUTION_EVIDENCE_REJECTED"
)

// Execution states reported on a contract (derived, never a column of contracts).
const (
	ExecutionStateNotExecuted       = "NOT_EXECUTED"
	ExecutionStateEvidenceSubmitted = "EXECUTION_EVIDENCE_SUBMITTED"
	ExecutionStateExecuted          = "EXECUTED"
)

// Stable error codes.
const (
	CodeExecutionPolicyRequired   = "execution_policy_required"
	CodeExecutionFormalitiesUnmet = "execution_formalities_unmet"
	CodeExecutionFormNotPermitted = "execution_form_not_permitted"
	CodeExecutionEvidenceInvalid  = "execution_evidence_invalid"
	CodeExecutionPolicyInvalid    = "execution_policy_invalid"
	CodeSubmissionStale           = "execution_submission_stale"
	CodeSubmissionNotPending      = "execution_submission_not_pending"
	CodeSubmissionPending         = "execution_submission_pending"
	CodeReviewerNotIndependent    = "execution_reviewer_not_independent"
	CodePolicyNotDecidable        = "execution_policy_not_decidable"
	CodePolicySelfApproval        = "execution_policy_self_approval"
	CodeAlreadyExecuted           = "contract_already_executed"
)

var (
	ErrExecutionPolicyNotFound     = errors.New("execution policy not found")
	ErrExecutionSubmissionNotFound = errors.New("execution evidence submission not found")
)

// ExecutionError is a refusal with a stable code; the handler maps Status.
type ExecutionError struct {
	Code    string
	Message string
	// Unmet lists the formalities or evidence types that block, where that is what blocks.
	Unmet []string
	// Status is the HTTP status the handler answers with (default 422).
	Status int
}

func (e *ExecutionError) Error() string { return e.Message }

func execErr(status int, code, msg string, unmet []string) *ExecutionError {
	return &ExecutionError{Code: code, Message: msg, Unmet: unmet, Status: status}
}

// ExecutionPolicy is one version of an execution policy.
type ExecutionPolicy struct {
	PolicyID                    string        `json:"policy_id"`
	TenantID                    string        `json:"tenant_id"`
	PolicyKey                   string        `json:"policy_key"`
	PolicyVersion               int           `json:"policy_version"`
	ContractType                ContractType  `json:"contract_type"`
	Jurisdiction                string        `json:"jurisdiction"`
	ExecutionForm               ExecutionForm `json:"execution_form"`
	RequiredFormalities         []Formality   `json:"required_formalities"`
	AlternativeEvidenceRequired []string      `json:"alternative_evidence_required"`
	AuthorityRequirement        string        `json:"authority_requirement"`
	ProfileBasisRef             string        `json:"profile_basis_ref,omitempty"`
	LegalSourceRef              string        `json:"legal_source_ref"`
	EffectiveFrom               string        `json:"effective_from"`
	EffectiveTo                 *string       `json:"effective_to,omitempty"`
	Status                      PolicyStatus  `json:"status"`
	AuthoredBy                  string        `json:"authored_by"`
	AuthoredAt                  time.Time     `json:"authored_at"`
	ApprovedBy                  *string       `json:"approved_by,omitempty"`
	ApprovedAt                  *time.Time    `json:"approved_at,omitempty"`
	ApprovalNote                *string       `json:"approval_note,omitempty"`
	RetiredBy                   *string       `json:"retired_by,omitempty"`
	RetiredAt                   *time.Time    `json:"retired_at,omitempty"`
	RetirementReason            *string       `json:"retirement_reason,omitempty"`
	RowVersion                  int64         `json:"row_version"`
}

// Covers reports whether the policy's effective window includes the date (YYYY-MM-DD).
func (p *ExecutionPolicy) Covers(date string) bool {
	if date < p.EffectiveFrom {
		return false
	}
	return p.EffectiveTo == nil || date <= *p.EffectiveTo
}

// CreateExecutionPolicyRequest drafts a policy (or, with PolicyKey of an existing policy, its next version).
type CreateExecutionPolicyRequest struct {
	PolicyKey                   string        `json:"policy_key"`
	ContractType                ContractType  `json:"contract_type"`
	Jurisdiction                string        `json:"jurisdiction"`
	ExecutionForm               ExecutionForm `json:"execution_form"`
	RequiredFormalities         []string      `json:"required_formalities"`
	AlternativeEvidenceRequired []string      `json:"alternative_evidence_required,omitempty"`
	AuthorityRequirement        string        `json:"authority_requirement"`
	ProfileBasisRef             string        `json:"profile_basis_ref,omitempty"`
	LegalSourceRef              string        `json:"legal_source_ref"`
	EffectiveFrom               string        `json:"effective_from"`
	EffectiveTo                 *string       `json:"effective_to,omitempty"`
	AuthoredBy                  string        `json:"authored_by,omitempty"`
}

var (
	policyKeyRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{1,79}$`)
	tokenRe     = regexp.MustCompile(`^[A-Z0-9][A-Z0-9_.:-]{1,63}$`)
	sha256Re    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func validContractType(t ContractType) bool {
	switch t {
	case ContractTypeVendor, ContractTypeEmployment, ContractTypeNDA, ContractTypeMSA, ContractTypeSLA, ContractTypePartnership, ContractTypeOther:
		return true
	}
	return false
}

// normalizeTokens upper-cases, trims, de-duplicates and sorts a list of evidence-type tokens.
func normalizeTokens(field string, in []string) ([]string, error) {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.ToUpper(strings.TrimSpace(s))
		if !tokenRe.MatchString(s) {
			return nil, execErr(422, CodeExecutionPolicyInvalid, field+" entries must be 2-64 characters of A-Z, 0-9, '_', '.', ':' or '-'", nil)
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out, nil
}

// NormalizeFormalities validates and orders a formalities list.
func NormalizeFormalities(in []string) ([]Formality, error) {
	seen := map[Formality]bool{}
	out := make([]Formality, 0, len(in))
	for _, s := range in {
		f := Formality(strings.ToUpper(strings.TrimSpace(s)))
		if !f.valid() {
			return nil, execErr(422, CodeExecutionPolicyInvalid, "formalities must be among SIGNATURE, WITNESS, NOTARY, SEAL, QUALIFIED_SIGNATURE", nil)
		}
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

// Build validates the request and returns the draft policy it describes (no id, version or tenant yet).
func (r *CreateExecutionPolicyRequest) Build() (*ExecutionPolicy, error) {
	bad := func(msg string) error { return execErr(422, CodeExecutionPolicyInvalid, msg, nil) }
	if !policyKeyRe.MatchString(strings.TrimSpace(r.PolicyKey)) {
		return nil, bad("policy_key must be 2-80 characters of letters, digits, '_', '.', ':' or '-'")
	}
	if !validContractType(r.ContractType) {
		return nil, bad("contract_type must be one of VENDOR, EMPLOYMENT, NDA, MSA, SLA, PARTNERSHIP, OTHER")
	}
	j, err := NormalizeGeography("jurisdiction", CodeExecutionPolicyInvalid, r.Jurisdiction)
	if err != nil {
		return nil, bad(err.Error())
	}
	if j == "" {
		return nil, bad("jurisdiction (the governing-law code the policy applies to) is required; a policy is never a catch-all")
	}
	if !r.ExecutionForm.Valid() {
		return nil, bad("execution_form must be one of PROVIDER_ESIGN, EXTERNAL_ESIGN_EVIDENCE, WET_INK_EVIDENCE, NO_SIGNATURE_PROFILE")
	}
	forms, err := NormalizeFormalities(r.RequiredFormalities)
	if err != nil {
		return nil, err
	}
	alt, err := normalizeTokens("alternative_evidence_required", r.AlternativeEvidenceRequired)
	if err != nil {
		return nil, err
	}
	basis := strings.TrimSpace(r.ProfileBasisRef)
	if r.ExecutionForm == FormNoSignatureProfile {
		if basis == "" || len(alt) == 0 {
			return nil, bad("a NO_SIGNATURE_PROFILE policy needs profile_basis_ref (the legal approval of the alternative formation profile) and alternative_evidence_required")
		}
	} else {
		if len(forms) == 0 {
			return nil, bad("required_formalities must list the mandatory formalities (at least SIGNATURE); none is assumed")
		}
		if len(alt) > 0 || basis != "" {
			return nil, bad("alternative_evidence_required and profile_basis_ref are only for a NO_SIGNATURE_PROFILE policy")
		}
	}
	if r.AuthorityRequirement != AuthorityPlatformSigner && r.AuthorityRequirement != AuthorityEvidencedCapacity {
		return nil, bad("authority_requirement must be PLATFORM_SIGNER_AUTHORITY or EVIDENCED_CAPACITY")
	}
	src := strings.TrimSpace(r.LegalSourceRef)
	if src == "" {
		return nil, bad("legal_source_ref is required: policy content comes from Legal/counsel, never from this service")
	}
	if !isDate(r.EffectiveFrom) {
		return nil, bad("effective_from must be YYYY-MM-DD")
	}
	if r.EffectiveTo != nil && (!isDate(*r.EffectiveTo) || *r.EffectiveTo < r.EffectiveFrom) {
		return nil, bad("effective_to must be YYYY-MM-DD and not before effective_from")
	}
	return &ExecutionPolicy{
		PolicyKey: strings.TrimSpace(r.PolicyKey), ContractType: r.ContractType, Jurisdiction: j, ExecutionForm: r.ExecutionForm,
		RequiredFormalities: forms, AlternativeEvidenceRequired: alt, AuthorityRequirement: r.AuthorityRequirement,
		ProfileBasisRef: basis, LegalSourceRef: src, EffectiveFrom: r.EffectiveFrom, EffectiveTo: r.EffectiveTo,
		Status: PolicyDraft,
	}, nil
}

// ---- evidence submissions ----

// Evidence artefact kinds are free labels the submitter gives (SCAN, SIGNED_PDF, CERTIFICATE, ...); only ref and hash
// are verified for shape.
type EvidenceArtefact struct {
	Ref    string `json:"ref"`
	SHA256 string `json:"sha256"`
	Kind   string `json:"kind,omitempty"`
	// Check is VERIFIED when document-vault-svc confirmed the reference (and hash); NOT_CHECKED otherwise. A MISMATCH
	// is refused, never stored.
	Check string `json:"check,omitempty"`
}

// Signatory is one person who executed the instrument, with the capacity stated by the evidence.
type Signatory struct {
	Name     string `json:"name"`
	Capacity string `json:"capacity"`
	// Party is OWN_ENTITY, COUNTERPARTY or OTHER (e.g. a witness or notary).
	Party string `json:"party"`
	// PrincipalID is the platform principal, when the signatory is one.
	PrincipalID string `json:"principal_id,omitempty"`
	// AuthorityValidTo (YYYY-MM-DD) is the last day the authority of this signatory is stated to run; it is compared
	// with the execution date. Stated by the submitter, not verified (no delegation source is connected).
	AuthorityValidTo string `json:"authority_valid_to,omitempty"`
	// AuthorityRef points at the evidence of that authority (power of attorney, resolution, signing mandate).
	AuthorityRef string `json:"authority_ref,omitempty"`
}

// SubmitExecutionEvidenceRequest carries external execution evidence. Nothing in it is verified by this service
// beyond shape and, where document-vault-svc is configured, the artefact references; it is reviewed independently.
type SubmitExecutionEvidenceRequest struct {
	ExecutionForm     ExecutionForm      `json:"execution_form"`
	EvidenceArtefacts []EvidenceArtefact `json:"evidence_artefacts"`
	// DocumentHash is the sha256 of the document text that was executed; it must equal the digest sealed at approval
	// when one was sealed.
	DocumentHash string      `json:"document_hash,omitempty"`
	Signatories  []Signatory `json:"signatories"`
	// SignatoryPrincipalID is the platform principal who signed for the entity (required when the policy's authority
	// requirement is PLATFORM_SIGNER_AUTHORITY).
	SignatoryPrincipalID string `json:"signatory_principal_id,omitempty"`
	// BoardResolutionRef is the board resolution the submitter states authorised the signing; STATED_NOT_VERIFIED.
	BoardResolutionRef string `json:"board_resolution_ref,omitempty"`
	// ExecutionDate is the date the evidence states the instrument was executed (YYYY-MM-DD). It is evidence, not the
	// time this service recorded anything and not the effective date.
	ExecutionDate                string   `json:"execution_date"`
	FormalitiesSatisfied         []string `json:"formalities_satisfied,omitempty"`
	AlternativeEvidenceSatisfied []string `json:"alternative_evidence_satisfied,omitempty"`
	Note                         string   `json:"note,omitempty"`
	SubmittedBy                  string   `json:"submitted_by,omitempty"`
}

// Maximums bound the submission body.
const (
	MaxEvidenceArtefacts = 20
	MaxSignatories       = 20
)

// ValidatedSubmission is a submission whose shape has been checked and normalised.
type ValidatedSubmission struct {
	Form                 ExecutionForm
	Artefacts            []EvidenceArtefact
	DocumentHash         string
	Signatories          []Signatory
	SignatoryPrincipalID string
	BoardResolutionRef   string
	// AuthorityEvaluation is set by the handler before the store writes the submission.
	AuthorityEvaluation *AuthorityEvaluation
	ExecutedOn          string
	Formalities         []Formality
	AlternativeEvidence []string
	Note                string
}

// Validate checks the shape of the submission. today is YYYY-MM-DD; a stated execution date later than it is refused.
func (r *SubmitExecutionEvidenceRequest) Validate(today string) (*ValidatedSubmission, error) {
	bad := func(msg string) error { return execErr(422, CodeExecutionEvidenceInvalid, msg, nil) }
	if !r.ExecutionForm.IsEvidenceForm() {
		return nil, bad("execution_form must be EXTERNAL_ESIGN_EVIDENCE, WET_INK_EVIDENCE or NO_SIGNATURE_PROFILE; PROVIDER_ESIGN goes through the provider path")
	}
	if len(r.EvidenceArtefacts) == 0 || len(r.EvidenceArtefacts) > MaxEvidenceArtefacts {
		return nil, bad(fmt.Sprintf("evidence_artefacts must hold 1-%d artefacts, each with ref and sha256", MaxEvidenceArtefacts))
	}
	arts := make([]EvidenceArtefact, 0, len(r.EvidenceArtefacts))
	for _, a := range r.EvidenceArtefacts {
		a.Ref = strings.TrimSpace(a.Ref)
		h, err := NormalizeDocumentHash(a.SHA256)
		if err != nil || h == "" || a.Ref == "" {
			return nil, bad("every evidence artefact needs a ref and a sha256 (64 hex characters)")
		}
		a.SHA256, a.Kind, a.Check = h, strings.TrimSpace(a.Kind), ""
		arts = append(arts, a)
	}
	hash, err := NormalizeDocumentHash(r.DocumentHash)
	if err != nil {
		return nil, bad(err.Error())
	}
	if len(r.Signatories) > MaxSignatories {
		return nil, bad(fmt.Sprintf("at most %d signatories", MaxSignatories))
	}
	if r.ExecutionForm != FormNoSignatureProfile && len(r.Signatories) == 0 {
		return nil, bad("signatories (name, capacity, party) are required for a signed form")
	}
	sigs := make([]Signatory, 0, len(r.Signatories))
	for _, s := range r.Signatories {
		s.Name, s.Capacity, s.Party, s.PrincipalID = strings.TrimSpace(s.Name), strings.TrimSpace(s.Capacity), strings.ToUpper(strings.TrimSpace(s.Party)), strings.TrimSpace(s.PrincipalID)
		s.AuthorityValidTo, s.AuthorityRef = strings.TrimSpace(s.AuthorityValidTo), strings.TrimSpace(s.AuthorityRef)
		if s.AuthorityValidTo != "" && !isDate(s.AuthorityValidTo) {
			return nil, bad("authority_valid_to must be YYYY-MM-DD")
		}
		if s.Name == "" || s.Capacity == "" {
			return nil, bad("every signatory needs a name and the capacity the evidence states")
		}
		if s.Party != "OWN_ENTITY" && s.Party != "COUNTERPARTY" && s.Party != "OTHER" {
			return nil, bad("signatory party must be OWN_ENTITY, COUNTERPARTY or OTHER")
		}
		sigs = append(sigs, s)
	}
	if !isDate(r.ExecutionDate) {
		return nil, bad("execution_date (as stated by the evidence) must be YYYY-MM-DD")
	}
	if r.ExecutionDate > today {
		return nil, bad("execution_date is in the future")
	}
	forms, err := NormalizeFormalities(r.FormalitiesSatisfied)
	if err != nil {
		return nil, bad("formalities_satisfied must be among SIGNATURE, WITNESS, NOTARY, SEAL, QUALIFIED_SIGNATURE")
	}
	alt, err := normalizeTokens("alternative_evidence_satisfied", r.AlternativeEvidenceSatisfied)
	if err != nil {
		return nil, bad(err.Error())
	}
	note := strings.TrimSpace(r.Note)
	if len([]rune(note)) > 2000 {
		return nil, bad("note must be at most 2000 characters")
	}
	return &ValidatedSubmission{Form: r.ExecutionForm, Artefacts: arts, DocumentHash: hash, Signatories: sigs,
		SignatoryPrincipalID: strings.TrimSpace(r.SignatoryPrincipalID), BoardResolutionRef: strings.TrimSpace(r.BoardResolutionRef), ExecutedOn: r.ExecutionDate,
		Formalities: forms, AlternativeEvidence: alt, Note: note}, nil
}

// CheckAgainstPolicy decides whether a validated submission satisfies the policy: every mandatory formality (or
// alternative evidence type) must be evidenced, the form must match, and the authority requirement must be evidenced.
// It never waives anything. Authority of a PLATFORM_SIGNER is checked separately, against authorization-svc.
func (v *ValidatedSubmission) CheckAgainstPolicy(p *ExecutionPolicy) error {
	if v.Form != p.ExecutionForm {
		return execErr(422, CodeExecutionFormNotPermitted, "the policy that applies permits "+string(p.ExecutionForm)+", not "+string(v.Form), nil)
	}
	if !p.Covers(v.ExecutedOn) {
		return execErr(422, CodeExecutionPolicyRequired, "the policy is not in effect on the execution date stated by the evidence", nil)
	}
	var unmet []string
	have := map[Formality]bool{}
	for _, f := range v.Formalities {
		have[f] = true
	}
	for _, f := range p.RequiredFormalities {
		if !have[f] {
			unmet = append(unmet, string(f))
		}
	}
	haveAlt := map[string]bool{}
	for _, a := range v.AlternativeEvidence {
		haveAlt[a] = true
	}
	for _, a := range p.AlternativeEvidenceRequired {
		if !haveAlt[a] {
			unmet = append(unmet, a)
		}
	}
	if len(unmet) > 0 {
		return execErr(422, CodeExecutionFormalitiesUnmet, "mandatory formalities / evidence are not evidenced: "+strings.Join(unmet, ", "), unmet)
	}
	switch p.AuthorityRequirement {
	case AuthorityPlatformSigner:
		if v.SignatoryPrincipalID == "" {
			return execErr(422, CodeExecutionEvidenceInvalid, "signatory_principal_id is required: the policy needs a platform signatory whose authority can be checked", nil)
		}
	case AuthorityEvidencedCapacity:
		for _, s := range v.Signatories {
			if s.Capacity == "" {
				return execErr(422, CodeExecutionEvidenceInvalid, "every signatory's capacity must be evidenced", nil)
			}
		}
	}
	return nil
}

// ProviderPathUnmet lists the policy's mandatory formalities that the live-provider path cannot evidence. The provider
// path evidences a signature (and nothing else), so a PROVIDER_ESIGN policy that also demands a witness, notary, seal
// or qualified signature cannot be satisfied through it: those must never be waived because a provider cannot show them.
func ProviderPathUnmet(p *ExecutionPolicy) []string {
	var unmet []string
	for _, f := range p.RequiredFormalities {
		if f != FormalitySignature {
			unmet = append(unmet, string(f))
		}
	}
	return unmet
}

// ExecutionSubmission is a stored submission.
type ExecutionSubmission struct {
	SubmissionID         string             `json:"submission_id"`
	ContractID           string             `json:"contract_id"`
	ContractVersion      int                `json:"contract_version"`
	PolicyID             string             `json:"policy_id"`
	PolicyKey            string             `json:"policy_key"`
	PolicyVersion        int                `json:"policy_version"`
	ExecutionForm        ExecutionForm      `json:"execution_form"`
	Status               SubmissionStatus   `json:"status"`
	EvidenceArtefacts    []EvidenceArtefact `json:"evidence_artefacts"`
	DocumentHash         string             `json:"document_hash,omitempty"`
	Signatories          []Signatory        `json:"signatories"`
	SignatoryPrincipalID string             `json:"signatory_principal_id,omitempty"`
	BoardResolutionRef   string             `json:"board_resolution_ref,omitempty"`
	// AuthorityEvaluation is the authority-sufficiency result at submission (re-evaluated at review).
	AuthorityEvaluation  *AuthorityEvaluation `json:"authority_evaluation,omitempty"`
	ExecutionDateStated  string               `json:"execution_date_stated"`
	FormalitiesSatisfied []Formality          `json:"formalities_satisfied"`
	AlternativeEvidence  []string             `json:"alternative_evidence_satisfied"`
	Note                 string               `json:"note,omitempty"`
	SubmittedBy          string               `json:"submitted_by"`
	SubmittedAt          time.Time            `json:"submitted_at"`
	Review               *ExecutionReview     `json:"review,omitempty"`
}

// ExecutionReview is the independent review of a submission.
type ExecutionReview struct {
	ReviewID   string    `json:"review_id"`
	Decision   string    `json:"decision"`
	ReviewedBy string    `json:"reviewed_by"`
	ReviewedAt time.Time `json:"reviewed_at"`
	Note       string    `json:"note,omitempty"`
}

// ReviewExecutionEvidenceRequest is the body of the review command.
type ReviewExecutionEvidenceRequest struct {
	// Decision is ACCEPT or REJECT. REJECT needs a note. ExpectedVersion rides in the body or X-Expected-Version.
	Decision   string `json:"decision"`
	Note       string `json:"note,omitempty"`
	ReviewedBy string `json:"reviewed_by,omitempty"`
}

// ExecutionRecord is how the contract came to be executed (execution provenance).
type ExecutionRecord struct {
	ExecutionMethod   ExecutionForm      `json:"execution_method"`
	PolicyID          string             `json:"policy_id"`
	PolicyKey         string             `json:"policy_key"`
	PolicyVersion     int                `json:"policy_version"`
	SubmissionID      string             `json:"submission_id,omitempty"`
	EvidenceArtefacts []EvidenceArtefact `json:"evidence_artefacts"`
	// ExecutionDateStated is the execution date stated by the evidence (external forms only). It is not the effective
	// date and not executed_at, which is when this service recorded the execution.
	ExecutionDateStated string    `json:"execution_date_stated,omitempty"`
	RecordedBy          string    `json:"recorded_by"`
	ReviewedBy          string    `json:"reviewed_by,omitempty"`
	RecordedAt          time.Time `json:"recorded_at"`
}

// SameSubject reports whether two principal ids name the same subject (the platform compares X-Principal-Id values;
// there is no role comparison).
func SameSubject(a, b string) bool {
	return a != "" && strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// ExecutionStateOf derives the execution state of a contract from its execution timestamp and whether evidence is pending.
func ExecutionStateOf(c *Contract, pending bool) string {
	switch {
	case c.ExecutedAt != nil:
		return ExecutionStateExecuted
	case pending:
		return ExecutionStateEvidenceSubmitted
	}
	return ExecutionStateNotExecuted
}

// ---- the execution-policy check of the gate ----

// Gate check codes added to the execution gate.
const (
	CheckExecutionPolicy = "execution_policy"
)

// PolicyGateResult is the outcome of looking for a policy for a contract and form.
type PolicyGateResult struct {
	Policy *ExecutionPolicy
	Block  *ExecutionError
}

// SelectPolicy finds the APPROVED policy for the contract type x jurisdiction x form in force on date. Policies are
// matched exactly: no wildcard and no default exist. No match is a block, never a pass.
func SelectPolicy(policies []ExecutionPolicy, ct ContractType, jurisdiction string, form ExecutionForm, date string) PolicyGateResult {
	if jurisdiction == "" {
		return PolicyGateResult{Block: execErr(422, CodeExecutionPolicyRequired,
			"no governing-law jurisdiction is recorded on the contract, so no execution policy can apply; verified execution is blocked", nil)}
	}
	for i := range policies {
		p := &policies[i]
		if p.Status == PolicyApproved && p.ContractType == ct && p.Jurisdiction == jurisdiction && p.ExecutionForm == form && p.Covers(date) {
			return PolicyGateResult{Policy: p}
		}
	}
	return PolicyGateResult{Block: execErr(422, CodeExecutionPolicyRequired,
		fmt.Sprintf("no APPROVED execution policy exists for %s x %s x %s in force on %s; verified execution is blocked until Legal supplies and approves one", ct, jurisdiction, form, date), nil)}
}
