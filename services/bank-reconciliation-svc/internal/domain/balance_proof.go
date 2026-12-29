package domain

import (
	"time"

	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// BalanceResult is the balance proof's result (BR-02b). ZS-CONTROL-001 §7
// keeps the result orthogonal to the run's lifecycle, with these values.
type BalanceResult string

const (
	// BalancePass: closing balance = book balance, nothing to explain.
	BalancePass BalanceResult = "PASS"
	// BalancePassWithApprovedExceptions: they agree once approved, still-open
	// reconciling items are taken into account.
	BalancePassWithApprovedExceptions BalanceResult = "PASS_WITH_APPROVED_EXCEPTIONS"
	// BalanceFail: an unexplained difference remains.
	BalanceFail BalanceResult = "FAIL"
	// BalanceIndeterminate: the proof cannot be evaluated (no statement
	// balances, or an amount that can't be compared without an FX basis).
	// "never Pass" (ZS-CONTROL-001 negative path 09).
	BalanceIndeterminate BalanceResult = "INDETERMINATE"
	// BalanceNotEvaluated: the run's population isn't frozen yet.
	BalanceNotEvaluated BalanceResult = "NOT_EVALUATED"
)

// Reasons a proof is INDETERMINATE or FAIL.
const (
	BalanceReasonNoStatementBalances   = "no_statement_balances"
	BalanceReasonBookOtherCurrency     = "book_balance_in_other_currency"
	BalanceReasonItemOtherCurrency     = "reconciling_item_in_other_currency"
	BalanceReasonUnexplainedDifference = "unexplained_difference"
	BalanceReasonPopulationNotFrozen   = "population_not_frozen"
)

// Certifiable reports whether a run with this result may be certified.
func (r BalanceResult) Certifiable() bool {
	return r == BalancePass || r == BalancePassWithApprovedExceptions
}

// BalanceProof is "Statement closing balance = book cash balance +/- approved
// reconciling items" (ZS-CONTROL-001 §14) for one run, in the statement's
// currency:
//
//	UnexplainedDifference = StatementClosingBalance - BookBalance + OpenReconcilingItemAmount
//
// An approved deposit in transit (positive) is in the books but not yet at the
// bank; an approved outstanding payment (negative) likewise. Both are signed
// book amounts, so adding them back to the bank side's difference explains
// them. Unmatched bank lines explain nothing: the doc routes them through
// accounting (suspense), after which they are in the book balance.
type BalanceProof struct {
	RunID                     string            `json:"run_id"`
	Result                    BalanceResult     `json:"result"`
	Reason                    string            `json:"reason,omitempty"`
	Currency                  string            `json:"currency,omitempty"`
	StatementOpeningBalance   *exact.Decimal    `json:"statement_opening_balance,omitempty"`
	StatementClosingBalance   *exact.Decimal    `json:"statement_closing_balance,omitempty"`
	BookBalance               *exact.Decimal    `json:"book_balance,omitempty"`
	OpenReconcilingItemCount  int               `json:"open_reconciling_item_count"`
	OpenReconcilingItemAmount exact.Decimal     `json:"open_reconciling_item_amount"`
	OpenReconcilingItemIDs    []string          `json:"open_reconciling_item_ids"`
	UnexplainedDifference     *exact.Decimal    `json:"unexplained_difference,omitempty"`
	BookBalanceWatermark      string            `json:"book_balance_watermark,omitempty"`
	OtherBookBalances         map[string]string `json:"other_book_balances,omitempty"`

	// OpenItems is the evidence behind OpenReconcilingItemIDs: what each counted item was when the proof
	// counted it. BR-17e writes it into the certificate manifest; it is not part of the API response.
	OpenItems []BalanceProofItem `json:"-"`
}

// BalanceProofItem is one reconciling item as the balance proof counted it.
type BalanceProofItem struct {
	ID                     string
	Amount                 string
	Currency               string
	Status                 string
	DeclaredInPopulationID string
	DeclaredByRunID        string
	JournalID              string
	DecidedSeq             *int64
	ClearedSeq             *int64
	ClearedByRunID         *string
	// OriginCertificateID and OriginManifestSHA256 identify the certified predecessor snapshot the item is carried
	// from (CTO directive D2.2), as issued. Nil for an item declared on the run being proved.
	OriginCertificateID  *string
	OriginManifestSHA256 *string
}

var (
	// ErrBalanceNotProven: the balance proof is INDETERMINATE; the run can't
	// be certified (ZS-CONTROL-001 §1: green only when the assertion is tested).
	ErrBalanceNotProven = errorString("the balance proof cannot be evaluated for this run (no statement balances, or amounts in another currency); certify a run frozen from BNK-03")
	// ErrBalanceUnexplainedDifference: the closing balance and the book
	// balance differ by more than the approved reconciling items explain.
	ErrBalanceUnexplainedDifference = errorString("the statement closing balance does not equal the book cash balance after approved reconciling items")
	// ErrBalanceEvidenceRequired: a BNK-03 freeze was attempted without the
	// statement balances or the book balance (a wiring fault, never data).
	ErrBalanceEvidenceRequired = errorString("freezing from BNK-03 requires the statement balances and the book cash balance")
)

// CertificateManifest is the evidence a certificate was issued on (BR-17e, migration 000031): canonical JSON text
// (RFC 8785) and its SHA-256, exactly as stored. ManifestText is the text that was hashed; a client verifies by
// hashing it as UTF-8.
type CertificateManifest struct {
	CertificateID     string    `json:"certificate_id"`
	RunID             string    `json:"run_id"`
	SchemaVersion     int       `json:"schema_version"`
	ManifestSHA256    string    `json:"manifest_sha256"`
	EvidenceCutoffSeq *int64    `json:"evidence_cutoff_seq,omitempty"`
	ManifestText      string    `json:"manifest_text"`
	CreatedAt         time.Time `json:"created_at"`
}

var (
	// ErrCertificateManifestNotFound: the run has no certificate manifest (not certified, or certified before BR-17e).
	ErrCertificateManifestNotFound = errorString("no certificate manifest exists for this run")
	// ErrCertificateManifestCorrupt: the stored text does not hash to its stored digest. The database refuses to
	// store such a row, so this means the table was altered outside the service.
	ErrCertificateManifestCorrupt = errorString("the stored certificate manifest does not match its digest")
)

// AttestationBasis says what a certifier certified on (CTO directive D1.6).
type AttestationBasis string

const (
	// AttestationFingerprintVerified: the certifier sent the protected fingerprint of the preview they reviewed and it matched
	// the service's recomputation under the locks.
	AttestationFingerprintVerified AttestationBasis = "FINGERPRINT_VERIFIED"
	// AttestationNoFingerprint: certified without a fingerprint (allowed while it is not required): not bound to a reviewed snapshot.
	AttestationNoFingerprint AttestationBasis = "NO_FINGERPRINT"
)

// CertificationAttestation is the append-only record of who certified, when, on what basis, and the manifest it matched. A
// fingerprint is a hash, not a digital signature or proof of human review by itself.
type CertificationAttestation struct {
	CertificateID      string    `json:"certificate_id"`
	RunID              string    `json:"run_id"`
	AttestedBy         string    `json:"attested_by"`
	AttestedAt         time.Time `json:"attested_at"`
	ReviewBasis        string    `json:"review_basis"`
	FingerprintVersion int       `json:"fingerprint_version"`
	Fingerprint        string    `json:"fingerprint"`
	RunVersion         int64     `json:"run_version"`
	ManifestSHA256     string    `json:"manifest_sha256"`
}

// ErrCertificationAttestationNotFound: the run has no attestation (not certified, or certified before D1.6).
var ErrCertificationAttestationNotFound = errorString("no certification attestation exists for this run")
