package events

// Cap-table certification events (directive item L20). Internal names, with their ZS-EVENT-001 types in canonical.go:
//
//	cap_table_certification.submitted   com.zoikosuite.legal.cap-table-certification.submitted
//	cap_table_certification.certified   com.zoikosuite.legal.cap-table-certification.certified
//	cap_table_certification.rejected    com.zoikosuite.legal.cap-table-certification.rejected
//	cap_table_certification.invalidated com.zoikosuite.legal.cap-table-certification.invalidated
//	cap_table_certification.revoked     com.zoikosuite.legal.cap-table-certification.revoked
//
// The payload carries ids, hashes, status and reason codes only: never a holder name or quantity, never evidence content,
// and never a free-text reason (those stay in cap_table_certification_history).
const (
	CapTableCertificationSubmitted   = "cap_table_certification.submitted"
	CapTableCertificationCertified   = "cap_table_certification.certified"
	CapTableCertificationRejected    = "cap_table_certification.rejected"
	CapTableCertificationInvalidated = "cap_table_certification.invalidated"
	CapTableCertificationRevoked     = "cap_table_certification.revoked"
	// Directive 083 E4.
	CapTableCertificationSuspended           = "cap_table_certification.suspended"
	CapTableCertificationRevocationRequested = "cap_table_certification.revocation_requested"
)

// CapTableCertificationEventTypes lists every event type above, for tests and for the catalogue step.
var CapTableCertificationEventTypes = []string{
	CapTableCertificationSubmitted, CapTableCertificationCertified, CapTableCertificationRejected,
	CapTableCertificationInvalidated, CapTableCertificationRevoked,
	CapTableCertificationSuspended, CapTableCertificationRevocationRequested,
}

// Reason codes carried by cap_table_certification.invalidated.
const (
	ReasonRegisterChange       = "REGISTER_CHANGE"
	ReasonLedgerFingerprintOff = "LEDGER_FINGERPRINT_MISMATCH"
	// ReasonRegistryRejectionConflict (directive 083 C5): a human-recorded REJECTED registry acknowledgement against holdings
	// the certification relies on. A new independent certification is required after reconciliation.
	ReasonRegistryRejectionConflict = "REGISTRY_REJECTION_CONFLICT"
	// ReasonProtectiveSuspension is carried by cap_table_certification.suspended.
	ReasonProtectiveSuspension = "PROTECTIVE_SUSPENSION"
)

// CapTableCertificationPayload is the whole payload. There is no free-form member.
type CapTableCertificationPayload struct {
	CertificationID     string `json:"certification_id"`
	LegalEntityID       string `json:"legal_entity_id"`
	AsOf                string `json:"as_of"`
	SnapshotID          string `json:"snapshot_id"`
	SnapshotContentHash string `json:"snapshot_content_hash"`
	LedgerFingerprint   string `json:"ledger_fingerprint"`
	FromStatus          string `json:"from_status,omitempty"`
	Status              string `json:"status"`
	RowVersion          int64  `json:"row_version"`
	// ReasonCode is set on invalidation; ReasonRecorded says a human reason is held in the history table.
	ReasonCode         string `json:"reason_code,omitempty"`
	ReasonRecorded     bool   `json:"reason_recorded,omitempty"`
	CausedByTxnID      string `json:"caused_by_txn_id,omitempty"`
	EvidenceCount      int    `json:"evidence_count"`
	HolderIdentity     string `json:"holder_identity"`
	RegistryAcceptance string `json:"registry_acceptance"`
}

// NewCapTableCertificationPayload is the canonical constructor: it stamps the fixed UNVERIFIED / NOT_CONNECTED statements.
func NewCapTableCertificationPayload(p CapTableCertificationPayload) CapTableCertificationPayload {
	p.HolderIdentity = "UNVERIFIED"
	p.RegistryAcceptance = "NOT_CONNECTED"
	return p
}
