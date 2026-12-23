package domain

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// CTO directive Q5: independent attestation of registry filings (LEG-01 / LEG-02 / LEG-03).
//
// The stages of a share register filing are kept apart and never collapsed into one another:
//
//	preparation            prepared_by on the submission (and who prepared the register change itself)
//	authorization          the register change's own approval (share_transactions.approved_by)
//	submission attempt     kind SUBMISSION, outcome SUBMITTED, or PENDING when the registry did not answer
//	transport receipt      authenticated registry callbacks (TransportEvent): evidence only, never an attestation
//	acknowledgement review a second person's review of the source artifact (ShareFilingReview)
//	acceptance / rejection kind ACKNOWLEDGEMENT, outcome ACCEPTED or REJECTED
//	registration           the register change's own status (REGISTERED)
//	legal effectiveness    the register change's own status and effective date, never inferred from a filing
//
// Independence is decided on immutable human subject identities (the X-Principal-Id the gateway set from the
// verified identity envelope), never on role labels. This service does not model delegations or group grants, so a
// caller who acts under one is expected to assert the delegating subject; that assertion can only widen who is
// excluded, never narrow it.

var (
	ErrAttestationNotIndependent      = errors.New("the person who prepared or submitted this filing, or acted for them, cannot attest its answer: a different person is required")
	ErrAttestationNotHuman            = errors.New("an answer to a filing must be attested by an authenticated human subject, not by a workload or registry callback identity")
	ErrFilingCorrelation              = errors.New("the answer does not correspond to this filing submission")
	ErrAckReviewRequired              = errors.New("a second-person review of the source artifact is required before the acknowledgement can be recorded")
	ErrAckReviewMismatch              = errors.New("the acknowledgement does not match the second-person review it cites")
	ErrShareFilingNotPending          = errors.New("only a submission whose outcome is unknown (PENDING) can be resolved as not received")
	ErrFilingSourceUnverified         = errors.New("the source artifact could not be verified against the document vault")
	ErrCallbackNotConfigured          = errors.New("registry callbacks are not configured")
	ErrCallbackWorkloadsNotConfigured = errors.New("no registry callback workload is authorised (REGISTRY_CALLBACK_WORKLOADS is empty)")
	ErrCallbackWorkloadNotAllowed     = errors.New("this workload identity is not authorised to make registry callbacks")
	ErrCallbackUnsigned               = errors.New("the registry callback is not signed, or its signature does not verify")
	ErrCallbackCorrelation            = errors.New("the registry callback does not correspond to this filing submission")
)

const (
	FilingKindSubmission      = "SUBMISSION"
	FilingKindAcknowledgement = "ACKNOWLEDGEMENT"
	FilingKindResolution      = "RESOLUTION"

	// FilingNotReceived closes a PENDING submission as never received by the registry, so that it can be filed again.
	FilingNotReceived = "NOT_RECEIVED"

	// ExternalStatusPendingUnknown is what the registry's answer is when a submission timed out: unknown, not failed.
	ExternalStatusPendingUnknown = "PENDING_UNKNOWN"
	ExternalStatusAwaiting       = "AWAITING_ANSWER"
)

// Filing stages as shown on reads. They describe a recorded fact; none of them is legal effectiveness.
const (
	StageSubmissionAttempt   = "SUBMISSION_ATTEMPT"
	StageSubmissionUnknown   = "SUBMISSION_OUTCOME_UNKNOWN"
	StageSubmissionNotRecvd  = "SUBMISSION_RESOLVED_NOT_RECEIVED"
	StageAcceptance          = "ACCEPTANCE"
	StageRejection           = "REJECTION"
	StageResolution          = "RESOLUTION"
	StageAcknowledgementDone = "ACKNOWLEDGEMENT"
)

// NormalizeSubject is how subject ids are compared: trimmed and case-folded, so that a case variant of the same id
// cannot pass as a second person.
func NormalizeSubject(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// Identity is who acted: the authenticated subject, and the subject they say they acted for (a delegation), if any.
type Identity struct {
	Subject   string
	ActingFor string
}

// Subjects are the distinct, normalised subject ids the identity stands for.
func (i Identity) Subjects() []string {
	var out []string
	for _, s := range []string{i.Subject, i.ActingFor} {
		if n := NormalizeSubject(s); n != "" && (len(out) == 0 || out[0] != n) {
			out = append(out, n)
		}
	}
	return out
}

// InvolvedParty is a person already on the filing at some stage.
type InvolvedParty struct {
	Stage    string
	Identity Identity
}

// CheckIndependentAttestation refuses an attestor who shares any subject with a person already involved. The error
// names the stage that conflicts, never the subject.
func CheckIndependentAttestation(attestor Identity, involved []InvolvedParty) error {
	mine := map[string]bool{}
	for _, s := range attestor.Subjects() {
		mine[s] = true
	}
	for _, p := range involved {
		for _, s := range p.Identity.Subjects() {
			if mine[s] {
				return fmt.Errorf("%w (same person as the %s)", ErrAttestationNotIndependent, p.Stage)
			}
		}
	}
	return nil
}

// FilingContext is what the store knows about the people on a submission, for the independence check.
type FilingContext struct {
	Submission ShareFiling
	// SubjectPreparedBy is who created the register change the filing is about (its proposer, or a class's creator).
	SubjectPreparedBy string
	Review            *ShareFilingReview
	// CallbackWorkloads are the registry callback identities recorded against the submission.
	CallbackWorkloads []string
}

// Involved lists everyone an answer's attestor must be independent of.
func (c FilingContext) Involved() []InvolvedParty {
	out := []InvolvedParty{
		{"submitter", Identity{Subject: c.Submission.RecordedBy, ActingFor: c.Submission.OnBehalfOf}},
	}
	if c.Submission.PreparedBy != "" {
		out = append(out, InvolvedParty{"preparer", Identity{Subject: c.Submission.PreparedBy}})
	}
	if c.SubjectPreparedBy != "" {
		out = append(out, InvolvedParty{"preparer of the register change", Identity{Subject: c.SubjectPreparedBy}})
	}
	for _, w := range c.CallbackWorkloads {
		out = append(out, InvolvedParty{"registry callback identity", Identity{Subject: w}})
	}
	return out
}

// ShareFilingReview is a second person's review of the artifact an acknowledgement is based on.
type ShareFilingReview struct {
	ReviewID           string    `json:"review_id"`
	TenantID           string    `json:"tenant_id"`
	LegalEntityID      string    `json:"legal_entity_id"`
	FilingID           string    `json:"filing_id"`
	SubjectType        string    `json:"subject_type"`
	SubjectID          string    `json:"subject_id"`
	SubmissionID       string    `json:"submission_id"`
	Scope              string    `json:"scope"`
	AuthorityReference string    `json:"authority_reference"`
	ReceivedAt         time.Time `json:"received_at"`
	DocumentHash       string    `json:"document_hash"`
	SourceArtifactRef  string    `json:"source_artifact_ref"`
	DocumentCheck      string    `json:"document_check"`
	ReviewedBy         string    `json:"reviewed_by"`
	OnBehalfOf         string    `json:"on_behalf_of,omitempty"`
	RecordedAt         time.Time `json:"recorded_at"`
}

// ReviewShareFilingRequest is the second person's review. The artifact must be verified against the vault.
type ReviewShareFilingRequest struct {
	SubmissionID       string `json:"submission_id"`
	Scope              string `json:"scope"`
	AuthorityReference string `json:"authority_reference"`
	ReceivedAt         string `json:"received_at"`
	DocumentHash       string `json:"document_hash"`
	SourceArtifactRef  string `json:"source_artifact_ref"`

	// ActingFor is the subject the reviewer says they act for. Set from the request header, never from the body.
	ActingFor string `json:"-"`
}

// ParsedReceivedAt is received_at as a time (valid after Validate).
func parseReceivedAt(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(s))
	if err != nil {
		return time.Time{}, errors.New("received_at must be an RFC3339 timestamp")
	}
	if t.After(time.Now().Add(5 * time.Minute)) {
		return time.Time{}, errors.New("received_at cannot be in the future")
	}
	return t.Truncate(time.Microsecond), nil
}

func validateAttestationFields(submissionID, scope, authority, receivedAt, hash, artifact *string) error {
	*submissionID, *scope = strings.TrimSpace(*submissionID), strings.TrimSpace(*scope)
	*authority, *artifact = strings.TrimSpace(*authority), strings.TrimSpace(*artifact)
	*hash = strings.ToLower(strings.TrimSpace(*hash))
	switch {
	case *submissionID == "":
		return errors.New("submission_id is required (the submission being answered)")
	case *scope == "":
		return errors.New("scope is required (what the registry's answer covers)")
	case *authority == "":
		return errors.New("authority_reference is required (the original authority's reference)")
	case !digestRe.MatchString(*hash):
		return errors.New("document_hash is required: 64 hexadecimal characters (SHA-256 of the source artifact)")
	case *artifact == "":
		return errors.New("source_artifact_ref is required (the stored source artifact)")
	}
	_, err := parseReceivedAt(*receivedAt)
	return err
}

func (r *ReviewShareFilingRequest) Validate() error {
	return validateAttestationFields(&r.SubmissionID, &r.Scope, &r.AuthorityReference, &r.ReceivedAt, &r.DocumentHash, &r.SourceArtifactRef)
}

// ReceivedTime is received_at as a time; call after Validate.
func (r ReviewShareFilingRequest) ReceivedTime() time.Time {
	t, _ := parseReceivedAt(r.ReceivedAt)
	return t
}

// Matches reports whether an acknowledgement states exactly what the review verified.
func (rv ShareFilingReview) Matches(a AcknowledgeShareFilingRequest) bool {
	t, err := parseReceivedAt(a.ReceivedAt)
	return err == nil && rv.ReceivedAt.Equal(t) && rv.SubmissionID == a.SubmissionID && rv.Scope == a.Scope &&
		rv.AuthorityReference == a.AuthorityReference && rv.DocumentHash == a.DocumentHash && rv.SourceArtifactRef == a.SourceArtifactRef
}

// ResolveShareFilingRequest closes a PENDING (outcome unknown) submission as never received, which is what allows
// the change to be filed again. A submission the registry did receive is answered with an acknowledgement instead.
type ResolveShareFilingRequest struct {
	Outcome     string `json:"outcome"` // NOT_RECEIVED
	Reason      string `json:"reason"`
	RegistryRef string `json:"registry_ref,omitempty"`
	ResolvedOn  string `json:"resolved_on"`

	ActingFor string `json:"-"`
}

func (r *ResolveShareFilingRequest) Validate() error {
	r.Reason, r.RegistryRef = strings.TrimSpace(r.Reason), strings.TrimSpace(r.RegistryRef)
	switch {
	case r.Outcome != FilingNotReceived:
		return errors.New("outcome must be NOT_RECEIVED")
	case r.Reason == "":
		return errors.New("reason is required (how it was established that the registry never received the submission)")
	case !validDate(r.ResolvedOn):
		return errors.New("resolved_on must be a date (YYYY-MM-DD)")
	}
	return nil
}

// Registry callbacks.

const (
	TransportDelivered      = "DELIVERED"
	TransportReceived       = "RECEIVED"
	TransportDeliveryFailed = "DELIVERY_FAILED"
	TransportStatusReported = "STATUS_REPORTED"
)

var transportStatuses = map[string]bool{TransportDelivered: true, TransportReceived: true, TransportDeliveryFailed: true, TransportStatusReported: true}

// RegistryCallback is what an authenticated registry callback may say. It records transport evidence only.
// ReportedOutcome is what the registry claims about the filing; it is kept as received and never acted on.
type RegistryCallback struct {
	CallbackID      string `json:"callback_id"`
	FilingID        string `json:"filing_id"`
	SubjectID       string `json:"subject_id"`
	RegistryRef     string `json:"registry_ref,omitempty"`
	TransportStatus string `json:"transport_status"`
	ReportedOutcome string `json:"reported_outcome,omitempty"`
	OccurredAt      string `json:"occurred_at"`
}

func (c *RegistryCallback) Validate() error {
	c.CallbackID, c.FilingID, c.SubjectID = strings.TrimSpace(c.CallbackID), strings.TrimSpace(c.FilingID), strings.TrimSpace(c.SubjectID)
	c.RegistryRef, c.ReportedOutcome = strings.TrimSpace(c.RegistryRef), strings.TrimSpace(c.ReportedOutcome)
	switch {
	case c.CallbackID == "":
		return errors.New("callback_id is required (the registry's unique id for this callback)")
	case c.FilingID == "" || c.SubjectID == "":
		return errors.New("filing_id and subject_id are required")
	case !transportStatuses[c.TransportStatus]:
		return errors.New("transport_status must be one of DELIVERED, RECEIVED, DELIVERY_FAILED, STATUS_REPORTED")
	}
	if _, err := time.Parse(time.RFC3339, c.OccurredAt); err != nil {
		return errors.New("occurred_at must be an RFC3339 timestamp")
	}
	return nil
}

// TransportEvent is the transport evidence a callback recorded.
type TransportEvent struct {
	TransportEventID string    `json:"transport_event_id"`
	TenantID         string    `json:"tenant_id"`
	LegalEntityID    string    `json:"legal_entity_id"`
	FilingID         string    `json:"filing_id"`
	CallbackID       string    `json:"callback_id"`
	RegistryRef      string    `json:"registry_ref,omitempty"`
	TransportStatus  string    `json:"transport_status"`
	ReportedOutcome  string    `json:"reported_outcome,omitempty"`
	OccurredAt       time.Time `json:"occurred_at"`
	PayloadDigest    string    `json:"payload_digest"`
	SourceWorkload   string    `json:"source_workload"`
	CorrelationID    string    `json:"correlation_id,omitempty"`
	RecordedAt       time.Time `json:"recorded_at"`
}

// DescribeFilings sets Stage and ExternalStatus on each filing from the whole history, which is where they are
// known: a submission's stage depends on the row that answered it. Nothing here is stored.
func DescribeFilings(fs []ShareFiling) {
	answer := map[string]*ShareFiling{}
	for i := range fs {
		if fs[i].AnswersFilingID != "" {
			answer[fs[i].AnswersFilingID] = &fs[i]
		}
	}
	for i := range fs {
		f := &fs[i]
		f.RuleCheck = "NOT_CHECKED"
		if f.RulePackRef != "" {
			f.RuleCheck = "UNVERIFIED"
		}
		switch f.Kind {
		case FilingKindSubmission:
			a := answer[f.FilingID]
			switch {
			case a == nil && f.Outcome == FilingPending:
				f.Stage, f.ExternalStatus = StageSubmissionUnknown, ExternalStatusPendingUnknown
			case a == nil:
				f.Stage, f.ExternalStatus = StageSubmissionAttempt, ExternalStatusAwaiting
			case a.Outcome == FilingAccepted:
				f.Stage, f.ExternalStatus = StageAcceptance, FilingAccepted
			case a.Outcome == FilingRejected:
				f.Stage, f.ExternalStatus = StageRejection, FilingRejected
			default:
				f.Stage, f.ExternalStatus = StageSubmissionNotRecvd, FilingNotReceived
			}
		case FilingKindAcknowledgement:
			f.Stage, f.ExternalStatus = StageAcknowledgementDone, f.Outcome
		default:
			f.Stage, f.ExternalStatus = StageResolution, f.Outcome
		}
	}
}
