package domain

import (
	"encoding/json"
	"errors"
	"time"
)

// QueryEventsParams holds filter criteria for listing audit events.
type QueryEventsParams struct {
	TenantID      string
	LegalEntityID string
	PrincipalID   string
	EventType     string
	CorrelationID string
	FromTime      *time.Time
	ToTime        *time.Time
	Limit         int
	Offset        int
}

// AuditEventRecord is the API representation of an audit event, matching both
// Doc 03 specifications and the frontend AuditEvent contract.
type AuditEventRecord struct {
	ID             string                 `json:"id"`
	EventID        string                 `json:"event_id"`
	EventType      string                 `json:"event_type"`
	Action         string                 `json:"action"`
	TenantID       string                 `json:"tenant_id"`
	LegalEntityID  string                 `json:"legal_entity_id"`
	PrincipalID    string                 `json:"principal_id"`
	PrincipalName  string                 `json:"principal_name,omitempty"`
	Domain         string                 `json:"domain,omitempty"`
	Resource       string                 `json:"resource,omitempty"`
	ResourceID     string                 `json:"resource_id,omitempty"`
	Status         string                 `json:"status,omitempty"`
	SourceService  string                 `json:"source_service"`
	SchemaVersion  string                 `json:"schema_version"`
	Payload        json.RawMessage        `json:"payload"`
	StoredAt       time.Time              `json:"stored_at"`
	Timestamp      string                 `json:"timestamp"`
	CorrelationID  string                 `json:"correlation_id"`
	CausationID    string                 `json:"causation_id,omitempty"`
	SequenceNumber int64                  `json:"sequence_number"`
	PayloadHash    string                 `json:"payload_hash"`
	HashSignature  string                 `json:"hash_signature"`
	PreviousHash   string                 `json:"previous_hash"`
	Metadata       map[string]interface{} `json:"metadata,omitempty"`
	// IntegrityStatus is this event's own verdict (VERIFIED, LINKED_ONLY or
	// FAILED), computed at read time. Empty for an event that predates the hash
	// chain (no sequence number), about which nothing is claimed.
	IntegrityStatus EventIntegrityStatus `json:"integrity_status,omitempty"`
}

// QueryEventsResult wraps the queried audit events along with total count
// and hash-chain validity.
type QueryEventsResult struct {
	Events         []AuditEventRecord `json:"events"`
	Total          int64              `json:"total"`
	HashChainValid bool               `json:"hash_chain_valid"`
}

// ErrEventNotFound is returned when no event with the requested id exists for
// the caller's tenant. An event that exists under ANOTHER tenant is reported the
// same way, so the response never confirms that another tenant's event exists.
var ErrEventNotFound = errors.New("event not found")

// EventIntegrityStatus is the verdict on one stored event.
type EventIntegrityStatus string

const (
	// IntegrityVerified: the stored payload still hashes to its payload_hash AND
	// the event links to its predecessor in the chain.
	IntegrityVerified EventIntegrityStatus = "VERIFIED"
	// IntegrityLinkedOnly: the link to the predecessor holds, but the payload
	// cannot be re-hashed because the row predates payload_hash_scheme
	// (migration 000006): its hash was taken over the producer's raw bytes,
	// which the JSONB column no longer holds. This is NOT a failure, and it is
	// deliberately not reported as VERIFIED either.
	IntegrityLinkedOnly EventIntegrityStatus = "LINKED_ONLY"
	// IntegrityFailed: the payload no longer matches its hash, or the link to the
	// predecessor is broken. Either one is evidence of alteration or loss.
	IntegrityFailed EventIntegrityStatus = "FAILED"
)

// EventIntegrity is the per-event result behind the summary verdict on
// GET /v1/events (hash_chain_valid) — which says only "every event in this page
// is intact" — so an investigator can see WHICH check passed or failed.
type EventIntegrity struct {
	Status            EventIntegrityStatus `json:"status"`
	PayloadHashScheme string               `json:"payload_hash_scheme,omitempty"`
	// PayloadHashMatches is nil (JSON null) when the row's scheme does not allow
	// the payload to be re-derived (see IntegrityLinkedOnly).
	PayloadHashMatches  *bool     `json:"payload_hash_matches"`
	PreviousLinkMatches bool      `json:"previous_link_matches"`
	PredecessorSequence *int64    `json:"predecessor_sequence"`
	CheckedAt           time.Time `json:"checked_at"`
}

// EventDetail is one event plus its integrity result.
type EventDetail struct {
	AuditEventRecord
	Integrity EventIntegrity `json:"integrity"`
}

// EventsSummaryParams selects the tenant, optional legal entity and the
// [From, To] window (by stored_at) a summary covers. The handler always sets
// both bounds.
type EventsSummaryParams struct {
	TenantID      string
	LegalEntityID string
	From          time.Time
	To            time.Time
}

// DayCount is the number of events stored on one UTC calendar day.
type DayCount struct {
	Date  string `json:"date"` // YYYY-MM-DD, UTC
	Count int64  `json:"count"`
}

// SourceCount and EventTypeCount are the busiest producers and event types in
// the window.
type SourceCount struct {
	SourceService string `json:"source_service"`
	Count         int64  `json:"count"`
}

type EventTypeCount struct {
	EventType string `json:"event_type"`
	Count     int64  `json:"count"`
}

// IntegritySummary counts the per-event verdicts over the window's newest
// events. Checked is capped (see store.summaryIntegrityCap); Truncated is true
// when the window held more events than were checked, so a caller never reads a
// partial check as a complete one.
type IntegritySummary struct {
	Checked    int64 `json:"checked"`
	Verified   int64 `json:"verified"`
	LinkedOnly int64 `json:"linked_only"`
	Failed     int64 `json:"failed"`
	Truncated  bool  `json:"truncated"`
}

// EventsSummary is the aggregate behind the console's Audit Event Store page. It
// is tenant-scoped and read-only; it never returns another tenant's counts.
type EventsSummary struct {
	From            time.Time        `json:"from"`
	To              time.Time        `json:"to"`
	LegalEntityID   string           `json:"legal_entity_id,omitempty"`
	Total           int64            `json:"total"`
	FirstStoredAt   *time.Time       `json:"first_stored_at"`
	LastStoredAt    *time.Time       `json:"last_stored_at"`
	ByDay           []DayCount       `json:"by_day"`
	BySourceService []SourceCount    `json:"by_source_service"`
	ByEventType     []EventTypeCount `json:"by_event_type"`
	Integrity       IntegritySummary `json:"integrity"`
}
