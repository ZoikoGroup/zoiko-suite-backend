package domain

// Tracker TR-05e (CTO directive ZS-FIN-CTO-002 T10): "Preserve COMPLETED as immutable original lifecycle; create linked
// return aggregate with proposed states REPORTED, VERIFIED, CORRECTION_PENDING, RECONCILED or DISPUTED. Model child
// amount/currency, event IDs, reason, evidenced dates and residual. Distinguish payment finality from
// accounting/reconciliation status. Maintain original completion and net economic position as separate fields.
// Quarantine contradictory events; retry correction commands, not bank payment."
//
// BNK-07 says only that the settled payment came back: no amount, value date or reason. So a return starts REPORTED
// with no amount; a person records the evidence (amount, currency, value date, reference, reason) and a different
// person verifies it. Only a VERIFIED return changes the transfer's net economic position. CORRECTION_PENDING and
// RECONCILED are the accounting side (TR-05d).

import (
	"fmt"
	"strings"
	"time"
)

// Transfer return states.
const (
	ReturnReported          = "REPORTED"
	ReturnVerified          = "VERIFIED"
	ReturnCorrectionPending = "CORRECTION_PENDING"
	ReturnReconciled        = "RECONCILED"
	ReturnDisputed          = "DISPUTED"
)

// ReturnCountsAgainstTransfer: a return whose amount has been verified reduces the transfer's net economic position.
func ReturnCountsAgainstTransfer(status string) bool {
	return status == ReturnVerified || status == ReturnCorrectionPending || status == ReturnReconciled
}

// CanRecordReturnEvidence: evidence is recorded, or replaced, only before verification.
func CanRecordReturnEvidence(status string) bool { return status == ReturnReported }

// CanVerifyReturn: only reported evidence is verified.
func CanVerifyReturn(status string) bool { return status == ReturnReported }

// CanDisputeReturn: a return is disputed before its correction starts; after that, the correction (TR-05d) owns it.
func CanDisputeReturn(status string) bool {
	return status == ReturnReported || status == ReturnVerified
}

// TransferReturn is the linked return aggregate of a COMPLETED transfer.
type TransferReturn struct {
	ReturnID          string `json:"return_id"`
	TenantID          string `json:"tenant_id"`
	LegalEntityID     string `json:"legal_entity_id"`
	TransferID        string `json:"transfer_id"`
	PaymentID         string `json:"payment_id"`
	PaymentGeneration int    `json:"payment_generation"`
	Status            string `json:"status"`

	// What BNK-07 reported, and the event that carried it.
	ReportedPaymentStatus string    `json:"reported_payment_status"`
	FinalitySource        string    `json:"finality_source"`
	SourceEventID         string    `json:"source_event_id"`
	SourcePayloadHash     string    `json:"source_payload_hash"`
	ReportedAt            time.Time `json:"reported_at"`

	// The evidence, empty until recorded. EvidenceVersion counts recordings; a verifier names the one verified.
	ReturnedAmount     Decimal    `json:"returned_amount,omitempty"`
	CurrencyCode       string     `json:"currency_code,omitempty"`
	ValueDate          string     `json:"value_date,omitempty"`
	EvidenceRef        string     `json:"evidence_ref,omitempty"`
	Reason             string     `json:"reason,omitempty"`
	EvidenceVersion    int        `json:"evidence_version"`
	EvidenceRecordedBy string     `json:"evidence_recorded_by,omitempty"`
	EvidenceRecordedAt *time.Time `json:"evidence_recorded_at,omitempty"`

	VerifiedBy *string    `json:"verified_by,omitempty"`
	VerifiedAt *time.Time `json:"verified_at,omitempty"`
	// Residual is what the transfer still delivered once this return is counted: the transfer amount less every
	// verified return, this one included. Never negative.
	Residual Decimal `json:"residual,omitempty"`

	DisputeReason string     `json:"dispute_reason,omitempty"`
	DisputedBy    *string    `json:"disputed_by,omitempty"`
	DisputedAt    *time.Time `json:"disputed_at,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	// The fee breakdown and the accounting correction (TR-05d3, migration 000035). ReturnedAmount is the gross amount.
	NetCreditedAmount        Decimal    `json:"net_credited_amount,omitempty"`
	FeeWithheldAmount        Decimal    `json:"fee_withheld_amount,omitempty"`
	FeeBearer                string     `json:"fee_bearer,omitempty"`
	BreakdownEvidenceRef     string     `json:"breakdown_evidence_ref,omitempty"`
	BreakdownVersion         int        `json:"breakdown_version"`
	BreakdownRecordedBy      string     `json:"breakdown_recorded_by,omitempty"`
	BreakdownRecordedAt      *time.Time `json:"breakdown_recorded_at,omitempty"`
	BreakdownVerifiedBy      *string    `json:"breakdown_verified_by,omitempty"`
	BreakdownVerifiedAt      *time.Time `json:"breakdown_verified_at,omitempty"`
	CorrectionJournalID      string     `json:"correction_journal_id,omitempty"`
	IntercompanyCorrectionID string     `json:"intercompany_correction_id,omitempty"`
	CorrectionPendingReason  string     `json:"correction_pending_reason,omitempty"`
	CorrectionPendingDetail  string     `json:"correction_pending_detail,omitempty"`
	CorrectionAttempts       int        `json:"correction_attempts"`
	CorrectionAttemptedBy    string     `json:"correction_attempted_by,omitempty"`
	CorrectionAttemptedAt    *time.Time `json:"correction_attempted_at,omitempty"`
	ReconciledBy             *string    `json:"reconciled_by,omitempty"`
	ReconciledAt             *time.Time `json:"reconciled_at,omitempty"`

	// CorrectionAccountableBy is the person accountable for the latest attempt (TR-05b3): who made it, or, when the
	// posting resumer retried it, the person whose correction it repeated.
	CorrectionAccountableBy string `json:"correction_accountable_by,omitempty"`
}

// TransferReturns is a transfer's original completion kept apart from its net economic position (T10).
type TransferReturns struct {
	TransferID string `json:"transfer_id"`
	// The payment's finality and the transfer's own lifecycle, unchanged by any return.
	OriginalStatus      string     `json:"original_status"`
	OriginalAmount      Decimal    `json:"original_amount"`
	CurrencyCode        string     `json:"currency_code"`
	SettledAt           *time.Time `json:"settled_at,omitempty"`
	SettlementPaymentID string     `json:"settlement_payment_id,omitempty"`
	// The economic position: the amount less verified returns. Unverified returns are listed, not deducted.
	VerifiedReturnedAmount Decimal          `json:"verified_returned_amount"`
	NetEconomicAmount      Decimal          `json:"net_economic_amount"`
	UnverifiedReturns      int              `json:"unverified_returns"`
	Returns                []TransferReturn `json:"returns"`
}

// SummarizeTransferReturns derives the economic position from the returns.
func SummarizeTransferReturns(t *TreasuryTransfer, returns []TransferReturn) (*TransferReturns, error) {
	out := &TransferReturns{TransferID: t.TransferID, OriginalStatus: t.Status, OriginalAmount: t.Amount, CurrencyCode: t.CurrencyCode,
		SettledAt: t.SettledAt, SettlementPaymentID: t.SettlementPaymentID, VerifiedReturnedAmount: "0", Returns: returns}
	if out.Returns == nil {
		out.Returns = []TransferReturn{}
	}
	var err error
	for _, r := range returns {
		switch {
		case ReturnCountsAgainstTransfer(r.Status):
			if out.VerifiedReturnedAmount, err = out.VerifiedReturnedAmount.Add(r.ReturnedAmount); err != nil {
				return nil, err
			}
		case r.Status == ReturnReported:
			out.UnverifiedReturns++
		}
	}
	if out.NetEconomicAmount, err = t.Amount.Sub(out.VerifiedReturnedAmount); err != nil {
		return nil, err
	}
	return out, nil
}

// RecordReturnEvidenceParams records (or, before verification, replaces) a return's evidence.
type RecordReturnEvidenceParams struct {
	TenantID         string
	TransferID       string
	ReturnID         string
	ReturnedAmount   Decimal
	CurrencyCode     string
	ValueDate        string // YYYY-MM-DD, the bank's value date of the returned funds
	EvidenceRef      string // the bank statement line, advice or message the amount comes from
	Reason           string
	ActorPrincipalID string

	// Breakdown (TR-05d3), optional: when given, recorded with the evidence and verified with it. Unknown is not 0.
	Breakdown *ReturnBreakdown
}

// VerifyReturnParams verifies one recording of the evidence (EvidenceVersion), by someone other than who recorded it.
type VerifyReturnParams struct {
	TenantID         string
	TransferID       string
	ReturnID         string
	EvidenceVersion  int
	ActorPrincipalID string
}

// DisputeReturnParams records that the report or its evidence is contested; the return then changes nothing.
type DisputeReturnParams struct {
	TenantID         string
	TransferID       string
	ReturnID         string
	Reason           string
	ActorPrincipalID string
}

var (
	ErrTransferReturnNotFound = errorString("transfer return not found")
	// ErrInvalidReturnTransition: the return is not in a state that allows the command.
	ErrInvalidReturnTransition = errorString("the transfer return is not in a state that allows this")
	// ErrReturnSelfVerification: the evidence is verified by someone other than who recorded it.
	ErrReturnSelfVerification = errorString("a return's evidence is verified by someone other than who recorded it")
	// ErrReturnEvidenceChanged: the evidence was recorded again after the verifier read it.
	ErrReturnEvidenceChanged = errorString("the return's evidence changed since it was read; review the current evidence")
	// ErrReturnExceedsTransfer: the verified returns would exceed what the transfer paid (a negative residual).
	ErrReturnExceedsTransfer = errorString("the verified returns would exceed the transfer amount")
	// ErrReturnCurrencyMismatch: a return in another currency is an FX difference, handled separately (T9).
	ErrReturnCurrencyMismatch = errorString("a return is recorded in the transfer's currency; an FX difference is handled separately")
	// ErrInvalidReturnEvidence: the evidence is incomplete or malformed.
	ErrInvalidReturnEvidence = errorString("invalid return evidence")
)

// ValidateReturnEvidence checks the evidence against the transfer it returns: positive amount, same currency, a value
// date not before the settlement day and not in the future, a reference and a reason.
func ValidateReturnEvidence(p RecordReturnEvidenceParams, t *TreasuryTransfer, now time.Time) (RecordReturnEvidenceParams, error) {
	p.CurrencyCode = strings.ToUpper(strings.TrimSpace(p.CurrencyCode))
	p.EvidenceRef, p.Reason, p.ValueDate = strings.TrimSpace(p.EvidenceRef), strings.TrimSpace(p.Reason), strings.TrimSpace(p.ValueDate)
	if p.EvidenceRef == "" || p.Reason == "" {
		return p, fmt.Errorf("%w: evidence_ref and reason are required", ErrInvalidReturnEvidence)
	}
	if len(p.EvidenceRef) > 255 || len(p.Reason) > 1000 {
		return p, fmt.Errorf("%w: evidence_ref is at most 255 characters and reason at most 1000", ErrInvalidReturnEvidence)
	}
	amt, err := ParseAmount(string(p.ReturnedAmount))
	if err != nil || amt.Sign() <= 0 {
		return p, fmt.Errorf("%w: returned_amount must be a positive decimal", ErrInvalidReturnEvidence)
	}
	p.ReturnedAmount = Decimal(CanonicalAmount(amt))
	if p.CurrencyCode != t.CurrencyCode {
		return p, fmt.Errorf("%w: the transfer is in %s, the return in %q", ErrReturnCurrencyMismatch, t.CurrencyCode, p.CurrencyCode)
	}
	vd, err := time.Parse("2006-01-02", p.ValueDate)
	if err != nil {
		return p, fmt.Errorf("%w: value_date must be YYYY-MM-DD", ErrInvalidReturnEvidence)
	}
	if t.SettledAt != nil {
		settled := t.SettledAt.UTC()
		if vd.Before(time.Date(settled.Year(), settled.Month(), settled.Day(), 0, 0, 0, 0, time.UTC)) {
			return p, fmt.Errorf("%w: value_date %s is before the transfer settled (%s)", ErrInvalidReturnEvidence, p.ValueDate, settled.Format("2006-01-02"))
		}
	}
	if today := now.UTC().Format("2006-01-02"); p.ValueDate > today {
		return p, fmt.Errorf("%w: value_date %s is in the future", ErrInvalidReturnEvidence, p.ValueDate)
	}
	return p, nil
}
