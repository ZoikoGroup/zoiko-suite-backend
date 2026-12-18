// Package domain defines canonical types for evidence-manifest-svc.
//
// Purpose (docs/architecture/03-microservices.md §14.4): builds structured
// evidence sets for audit, regulator, legal-discovery, and compliance-review
// scenarios — assembling records that are already, individually, evidence
// (01-backend.md, Diagram 7 "Every governance decision is itself evidence")
// into one coherent, checksummed, retrievable package.
//
// IMPORTANT — a real constraint that shapes this service's v1 scope, found
// while building it, documented rather than hidden:
//   - governance-decision-log-svc exposes a real list/filter query
//     (GET /v1/decisions?entity=...&from=...&to=...) — this is the only
//     source service with genuine discovery. Manifests can auto-populate
//     from it.
//   - authorization-svc exposes ONLY GET /v1/access-decisions/{id} — no list,
//     no filter. A manifest can only include an access decision if the
//     caller already knows its ID.
//   - workflow-svc exposes ONLY GET /v1/workflows/{id}, and even that returns
//     the instance + stages, NOT the transition history itself (there is no
//     endpoint exposing workflow_transitions at all).
//   - UPDATE: workflow-history-svc exists specifically to expose that
//     missing transition history (GET /v1/workflows/{id}/history), and its
//     own "v1 Known Gap" comment named this exact service as the caller
//     that was never wired to it. Every WorkflowInstanceID requested now
//     automatically pulls that instance's full transition history too —
//     one ManifestRecord per real transition event (SourceWorkflowHistory),
//     not just the workflow-svc snapshot. This is not a new opt-in field:
//     an instance's own history is intrinsically part of its evidence, the
//     same way a governance decision's evidence was never optional either.
//   - UPDATE 2: the "distinct, broader discovery surface" the first UPDATE
//     deliberately left unfabricated — workflow-history-svc's
//     cross-workflow query (GET /v1/workflows/history) — is now wired too,
//     via WorkflowHistoryFrom/To on GenerateManifestRequest. The per-
//     instance wiring above also had a real, separate bug found while
//     adding this: X-Principal-Id was never forwarded to ANY aggregator
//     client, so calls to workflow-history-svc (which requires it on
//     every route) were silently 401ing against the real service despite
//     passing tests, because the only tests covering them used a stub
//     that never checked for the header. Both fixed together — see
//     internal/aggregator's forwardIdentity doc comment.
//   - audit-event-store-svc exposes NO query API whatsoever (health probes
//     only) — it is a pure Kafka consumer. It is NOT included in v1 manifests;
//     this is a deferred gap, not an oversight (see ManifestSection below).
package domain

import (
	"errors"
	"time"
)

type ScenarioType string

const (
	ScenarioAudit            ScenarioType = "AUDIT"
	ScenarioRegulator        ScenarioType = "REGULATOR"
	ScenarioLegalDiscovery   ScenarioType = "LEGAL_DISCOVERY"
	ScenarioComplianceReview ScenarioType = "COMPLIANCE_REVIEW"
)

func (s ScenarioType) Valid() bool {
	switch s {
	case ScenarioAudit, ScenarioRegulator, ScenarioLegalDiscovery, ScenarioComplianceReview:
		return true
	}
	return false
}

type ManifestStatus string

const (
	StatusPending   ManifestStatus = "PENDING"
	StatusGenerated ManifestStatus = "GENERATED"
	StatusFailed    ManifestStatus = "FAILED"
)

// EvidenceManifest is the top-level, immutable-once-generated record. Per the
// doctrine shared with every other evidential store in this platform
// (01-backend.md, "Required Properties of Every Evidential Record"): once
// status is GENERATED, this row and its included_records are never mutated —
// a re-run produces a NEW manifest, never edits an old one.
type EvidenceManifest struct {
	ManifestID     string         `json:"manifest_id"`
	TenantID       string         `json:"tenant_id"`
	LegalEntityID  string         `json:"legal_entity_id"`
	ScenarioType   ScenarioType   `json:"scenario_type"`
	RequestedBy    string         `json:"requested_by"`
	Status         ManifestStatus `json:"status"`
	ChecksumSHA256 *string        `json:"checksum_sha256,omitempty"`
	FailureReason  *string        `json:"failure_reason,omitempty"`
	RequestedAt    time.Time      `json:"requested_at"`
	GeneratedAt    *time.Time     `json:"generated_at,omitempty"`

	// Legal evidence manifest kind (scenario_type LEGAL_EVIDENCE) only; nil/absent
	// for every other manifest. Immutable once set (migration 000009).
	SubjectType     *string    `json:"subject_type,omitempty"`
	SubjectID       *string    `json:"subject_id,omitempty"`
	Purpose         *string    `json:"purpose,omitempty"`
	AccessExpiresAt *time.Time `json:"access_expires_at,omitempty"`

	// Idempotency of a legal manifest seal (migration 000010). Request-side
	// inputs and a result flag, never serialised: IdempotencyKey/RequestHash are
	// what the caller asked with; Replayed is set by the store when the seal was
	// answered from an earlier identical request (nothing was written).
	IdempotencyKey string `json:"-"`
	RequestHash    string `json:"-"`
	Replayed       bool   `json:"-"`
}

// SourceType identifies which source service a ManifestRecord came from.
type SourceType string

const (
	SourceGovernanceDecision SourceType = "GOVERNANCE_DECISION"
	SourceAccessDecision     SourceType = "ACCESS_DECISION"
	SourceWorkflowInstance   SourceType = "WORKFLOW_INSTANCE"
	SourceWorkflowHistory    SourceType = "WORKFLOW_HISTORY"
)

// ManifestRecord is one append-only reference to a source-of-truth record
// included in a manifest. It stores a pointer + a snapshot (RecordSnapshot,
// JSON) of what that record looked like AT MANIFEST GENERATION TIME — the
// manifest must remain reconstructable even if the source record's service
// is unavailable later, or evolves. This is what makes a manifest genuinely
// "retrievable" evidence, not just a list of foreign keys.
type ManifestRecord struct {
	ManifestRecordID string     `json:"manifest_record_id"`
	ManifestID       string     `json:"manifest_id"`
	SourceType       SourceType `json:"source_type"`
	SourceRecordID   string     `json:"source_record_id"`
	RecordSnapshot   []byte     `json:"record_snapshot"` // raw JSON from the source service
	FetchedAt        time.Time  `json:"fetched_at"`
}

// ---------------------------------------------------------------------------
// Wire types
// ---------------------------------------------------------------------------

// GenerateManifestRequest is deliberately explicit about the real discovery
// constraint above: governance decisions can be auto-discovered by entity +
// date range; access decisions and workflow instances cannot be discovered at
// all from their own services and MUST be supplied by reference ID.
type GenerateManifestRequest struct {
	TenantID      string       `json:"tenant_id"`
	LegalEntityID string       `json:"legal_entity_id"`
	ScenarioType  ScenarioType `json:"scenario_type"`
	RequestedBy   string       `json:"requested_by,omitempty"`

	// GovernanceDecisionsFrom/To scope an auto-discovery query against
	// governance-decision-log-svc's real list endpoint. Both optional; if
	// both empty, no governance decisions are auto-discovered (the caller
	// must supply GovernanceDecisionIDs explicitly instead).
	GovernanceDecisionsFrom *time.Time `json:"governance_decisions_from,omitempty"`
	GovernanceDecisionsTo   *time.Time `json:"governance_decisions_to,omitempty"`

	// Explicit reference IDs — required for these two sources because
	// authorization-svc and workflow-svc expose no discovery query.
	GovernanceDecisionIDs []string `json:"governance_decision_ids,omitempty"`
	AccessDecisionIDs     []string `json:"access_decision_ids,omitempty"`
	WorkflowInstanceIDs   []string `json:"workflow_instance_ids,omitempty"`

	// WorkflowHistoryFrom/To scope an auto-discovery query against
	// workflow-history-svc's cross-workflow endpoint (GET
	// /v1/workflows/history) — the same "list produces many records"
	// shape as GovernanceDecisionsFrom/To, closing the gap
	// workflow-history-svc's own package doc named directly (see
	// internal/aggregator.WorkflowHistoryClient's doc comment). Unlike
	// the governance fields, both must be set together or not at all —
	// that endpoint requires both from and to, not either.
	WorkflowHistoryFrom *time.Time `json:"workflow_history_from,omitempty"`
	WorkflowHistoryTo   *time.Time `json:"workflow_history_to,omitempty"`
}

// ---------------------------------------------------------------------------
// Sentinel errors
// ---------------------------------------------------------------------------

var (
	ErrManifestNotFound         = errors.New("evidence manifest not found")
	ErrInvalidScenarioType      = errors.New("invalid scenario_type")
	ErrNoRecordsRequested       = errors.New("no evidence records requested — supply governance_decisions_from/to, or explicit record IDs")
	ErrStoreUnavailable         = errors.New("evidence manifest store unavailable")
	ErrSourceServiceUnavailable = errors.New("a required source service is unavailable — manifest generation fails closed")
)
