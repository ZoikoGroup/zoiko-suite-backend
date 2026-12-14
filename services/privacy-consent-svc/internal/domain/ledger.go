package domain

import "time"

// Ledger view for the Privacy & Consent console ("Consent Ledger").
//
// One row per (subject_ref, purpose_id): the latest receipt and the status derived from
// it by the same rule ResolveConsentStatus uses. Free-text evidence fields on the
// receipt (affirmative and representative evidence) are deliberately not returned in a
// list; the subject is only the pseudonymous reference already stored.
//
// Withdrawal propagation is NOT tracked by this service: it records the withdrawal
// receipt and a correlation id, and nothing records which downstream systems have
// confirmed the effect. PropagationState therefore never says "confirmed".

const (
	// PropagationNotApplicable: the consent was never withdrawn.
	PropagationNotApplicable = "NOT_APPLICABLE"
	// PropagationUnconfirmed: withdrawn, with no downstream acknowledgement tracked here.
	PropagationUnconfirmed = "UNCONFIRMED"
)

// LedgerFilter selects ledger rows. Zero values mean "no filter".
type LedgerFilter struct {
	Status         ConsentStatus
	PurposeID      string
	CaptureChannel string
	Limit          int
	AfterCreatedAt *time.Time
	AfterReceiptID string
}

// LedgerEntry is one ledger row.
type LedgerEntry struct {
	ConsentReceiptID string        `json:"consent_receipt_id"`
	SubjectRef       string        `json:"subject_ref"`
	PurposeID        string        `json:"purpose_id"`
	Status           ConsentStatus `json:"status"`
	// CapturedAction is what the receipt itself recorded (GRANTED or DENIED).
	CapturedAction  ConsentAction `json:"captured_action"`
	CaptureChannel  string        `json:"capture_channel"`
	NoticeVersionID *string       `json:"notice_version_id"`
	CapturedAt      time.Time     `json:"captured_at"`
	ExpiresAt       *time.Time    `json:"expires_at"`
	IsProxy         bool          `json:"is_proxy"`
	IsOfflineImport bool          `json:"is_offline_import"`
	EvidenceHash    string        `json:"evidence_hash"`

	WithdrawnAt              *time.Time `json:"withdrawn_at"`
	WithdrawalReceiptID      *string    `json:"withdrawal_receipt_id"`
	PropagationCorrelationID *string    `json:"propagation_correlation_id"`
	PropagationState         string     `json:"propagation_state"`
	InvalidatedAt            *time.Time `json:"invalidated_at"`
}

// LedgerPage is one page plus the cursor for the next, empty when there is none.
type LedgerPage struct {
	Data       []LedgerEntry `json:"data"`
	NextCursor string        `json:"next_cursor,omitempty"`
}

// LedgerSummary counts subject/purpose pairs by derived status. Each counter counts
// what exists; none is derived from another.
type LedgerSummary struct {
	AsOf                           time.Time      `json:"as_of"`
	Total                          int            `json:"subject_purpose_pairs"`
	ByStatus                       map[string]int `json:"by_status"`
	WithdrawnNoPropagationEvidence int            `json:"withdrawn_with_unconfirmed_propagation"`
	PropagationNote                string         `json:"propagation_note"`
}
