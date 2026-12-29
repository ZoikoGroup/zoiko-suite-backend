package domain

// Tracker TR-05d3 (CTO directive ZS-FIN-CTO-003 Q8-Q11; SPEC_DEVIATIONS B47; migration 000035): a verified transfer
// return becomes its accounting correction.
//
//   - Q9: "Use original journal lines for reversal ... separate fee mapping TREASURY_TRANSFER_RETURN_FEE per entity/book
//     and actual fee bearer ... no assumption that credited net amount is gross return. If a mapping is missing, retain
//     evidence and CORRECTION_PENDING; alert and block affected close." Example: original Cr cash 1,000 / Dr intercompany
//     receivable 1,000; verified gross return 400, fee withheld 10 borne by the payer: Dr cash 390, Dr fee 10, Cr
//     receivable 400.
//   - Q8: one linked general-ledger correction, identity treasury-return:<return_id>; EXACT_REVERSAL only when every
//     original line is reversed in full, otherwise ADJUSTMENT.
//   - Q10: the paired intercompany correction, its source leg recorded with that journal. The receiving entity's leg is
//     its own (Q10: "Do not manufacture recipient-bank cash entry from payer bank evidence").
//   - Q11: posted in the period of the bank's value date; a closed period refuses, and the return waits for the
//     Controller, never moved into another period.
//
// Interim (B47): a person runs the correction and their principal is forwarded, as transfers do today, until the
// treasury workload identity of Q12 (TR-05d4) replaces it. Only a fee of 0 or one the paying entity bears is posted;
// any other bearer stays CORRECTION_PENDING for Accounting.

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// Who bears a fee the bank withheld from a return: the entity that paid the transfer, or the one that received it.
const (
	FeeBearerPayer    = "PAYER"
	FeeBearerReceiver = "RECEIVER"
)

// ReturnFeeMappingKey is general-ledger-svc's mapping key for a withheld return fee (Q9).
const ReturnFeeMappingKey = "TREASURY_TRANSFER_RETURN_FEE"

// general-ledger-svc's correction types (TR-05d1).
const (
	CorrectionTypeExactReversal = "EXACT_REVERSAL"
	CorrectionTypeAdjustment    = "ADJUSTMENT"
)

// Why a return is still CORRECTION_PENDING. Each is retried by running the correction again once its cause is fixed.
const (
	PendingBreakdownMissing     = "BREAKDOWN_MISSING"        // the gross/net/fee breakdown is not recorded, or not verified
	PendingFeeBearerUnsupported = "FEE_BEARER_NOT_SUPPORTED" // a fee another party bears: Accounting decides its treatment
	PendingFeeWithoutJournal    = "FEE_WITHOUT_JOURNAL"      // a same-entity transfer posted no journal, so a fee has none to correct
	PendingNoOriginalJournal    = "NO_ORIGINAL_JOURNAL"      // a cross-entity transfer with no recorded journal or intercompany pair
	PendingOriginalUnrecognised = "ORIGINAL_UNRECOGNISED"    // the original journal is not the transfer's cash/receivable pair
	PendingPeriodClosed         = "PERIOD_CLOSED"            // the value date's period refuses postings: the Controller decides
	PendingPeriodUnavailable    = "PERIOD_UNAVAILABLE"       // accounting-period-svc did not answer
	PendingMappingMissing       = "MAPPING_MISSING"          // general-ledger-svc has no mapping for the fee key
	PendingGLRefused            = "GL_REFUSED"               // general-ledger-svc refused the correction
	PendingGLUnavailable        = "GL_UNAVAILABLE"           // general-ledger-svc did not answer
	PendingICRefused            = "IC_REFUSED"               // intercompany-accounting-svc refused the correction or its leg
	PendingICUnavailable        = "IC_UNAVAILABLE"           // intercompany-accounting-svc did not answer
)

var (
	// ErrInvalidReturnBreakdown: the breakdown is incomplete or malformed.
	ErrInvalidReturnBreakdown = errorString("invalid return fee breakdown")
	// ErrReturnBreakdownMismatch: net plus fee is not the gross amount returned (Q9: never inferred).
	ErrReturnBreakdownMismatch = errorString("the net amount credited plus the fee withheld must equal the gross amount returned")
	// ErrReturnBreakdownChanged: the breakdown was recorded again after the verifier read it.
	ErrReturnBreakdownChanged = errorString("the return's fee breakdown changed since it was read; review the current breakdown")
	// ErrOriginalJournalUnrecognised: the transfer's journal is not the cash/receivable pair a correction reverses.
	ErrOriginalJournalUnrecognised = errorString("the transfer's journal is not the cash and receivable pair it posted")
	// ErrLedgerJournalNotFound: general-ledger-svc has no such journal.
	ErrLedgerJournalNotFound = errorString("general-ledger-svc has no such journal")
	// ErrLedgerMappingMissing: general-ledger-svc could not resolve the fee mapping key.
	ErrLedgerMappingMissing = errorString("general-ledger-svc has no effective mapping for the return fee")
	// ErrLedgerRefused: general-ledger-svc refused the correction (other than its period or a mapping).
	ErrLedgerRefused = errorString("general-ledger-svc refused the correction")
	// ErrIntercompanyRefused: intercompany-accounting-svc refused the correction or its leg.
	ErrIntercompanyRefused = errorString("intercompany-accounting-svc refused the correction")
	// ErrReturnCorrectionConflict: an attempt got a journal or intercompany correction other than the one recorded.
	ErrReturnCorrectionConflict = errorString("the return's recorded correction differs from the one this attempt got")
)

// ReturnBreakdown is the evidence of how the gross return reached the bank account: the net amount credited, the fee
// the bank withheld (0 stated, never assumed) and, when there is a fee, who bears it.
type ReturnBreakdown struct {
	NetCreditedAmount Decimal
	FeeWithheldAmount Decimal
	FeeBearer         string
	EvidenceRef       string
}

// ValidateReturnBreakdown checks a breakdown against the gross amount returned: a positive net, a fee of zero or more,
// net + fee = gross exactly, a bearer for a fee (and none without one), and a reference.
func ValidateReturnBreakdown(b ReturnBreakdown, gross Decimal) (ReturnBreakdown, error) {
	b.FeeBearer, b.EvidenceRef = strings.ToUpper(strings.TrimSpace(b.FeeBearer)), strings.TrimSpace(b.EvidenceRef)
	if b.EvidenceRef == "" || len(b.EvidenceRef) > 255 {
		return b, fmt.Errorf("%w: the breakdown's evidence_ref is required (at most 255 characters)", ErrInvalidReturnBreakdown)
	}
	net, err := ValidatePositiveMoney(b.NetCreditedAmount)
	if err != nil {
		return b, fmt.Errorf("%w: net_credited_amount must be a positive amount", ErrInvalidReturnBreakdown)
	}
	if b.FeeWithheldAmount == "" {
		return b, fmt.Errorf("%w: fee_withheld_amount is required (0 when the bank withheld nothing)", ErrInvalidReturnBreakdown)
	}
	fee, err := ValidateNonNegativeMoney(b.FeeWithheldAmount)
	if err != nil {
		return b, fmt.Errorf("%w: fee_withheld_amount must be zero or a positive amount", ErrInvalidReturnBreakdown)
	}
	switch {
	case fee.Sign() > 0 && b.FeeBearer != FeeBearerPayer && b.FeeBearer != FeeBearerReceiver:
		return b, fmt.Errorf("%w: a fee names its bearer, %s or %s", ErrInvalidReturnBreakdown, FeeBearerPayer, FeeBearerReceiver)
	case fee.Sign() == 0 && b.FeeBearer != "":
		return b, fmt.Errorf("%w: a zero fee has no bearer", ErrInvalidReturnBreakdown)
	}
	g, err := gross.Rat()
	if err != nil {
		return b, fmt.Errorf("%w: the gross amount returned is not recorded", ErrInvalidReturnBreakdown)
	}
	if new(big.Rat).Add(net, fee).Cmp(g) != 0 {
		return b, fmt.Errorf("%w: %s + %s is not %s", ErrReturnBreakdownMismatch, CanonicalAmount(net), CanonicalAmount(fee), CanonicalAmount(g))
	}
	b.NetCreditedAmount, b.FeeWithheldAmount = Decimal(CanonicalAmount(net)), Decimal(CanonicalAmount(fee))
	return b, nil
}

// RecordReturnBreakdownParams records the breakdown of a return verified without one (before migration 000035).
type RecordReturnBreakdownParams struct {
	TenantID         string
	TransferID       string
	ReturnID         string
	Breakdown        ReturnBreakdown
	ActorPrincipalID string
}

// VerifyReturnBreakdownParams verifies one recording of the breakdown (BreakdownVersion), by someone other than who
// recorded it.
type VerifyReturnBreakdownParams struct {
	TenantID         string
	TransferID       string
	ReturnID         string
	BreakdownVersion int
	ActorPrincipalID string
}

// CanCorrectReturn: a verified return is corrected, and a pending one retried.
func CanCorrectReturn(status string) bool {
	return status == ReturnVerified || status == ReturnCorrectionPending
}

// CanRecordReturnBreakdown: after verification, the breakdown is recorded (or replaced) until it is verified.
func CanRecordReturnBreakdown(r *TransferReturn) bool {
	return CanCorrectReturn(r.Status) && r.BreakdownVerifiedBy == nil
}

// CanVerifyReturnBreakdown: a recorded, unverified breakdown of a verified return.
func CanVerifyReturnBreakdown(r *TransferReturn) bool {
	return CanRecordReturnBreakdown(r) && r.NetCreditedAmount != ""
}

// ReturnCorrectionBlocker is why the return cannot be corrected yet from what treasury holds, "" when nothing does.
func ReturnCorrectionBlocker(t *TreasuryTransfer, r *TransferReturn) (reason, detail string) {
	if r.NetCreditedAmount == "" {
		return PendingBreakdownMissing, "record the net amount credited, the fee withheld and its bearer"
	}
	if r.BreakdownVerifiedBy == nil {
		return PendingBreakdownMissing, "the fee breakdown is recorded but not verified"
	}
	hasFee := !r.FeeWithheldAmount.IsZero()
	if hasFee && r.FeeBearer != FeeBearerPayer {
		return PendingFeeBearerUnsupported, fmt.Sprintf("the fee of %s is borne by %s; Accounting decides its treatment",
			r.FeeWithheldAmount.MoneyText(), r.FeeBearer)
	}
	if !t.IsCrossEntity {
		if hasFee {
			return PendingFeeWithoutJournal, "a same-entity transfer posted no journal; the fee has none to correct"
		}
		return "", ""
	}
	if t.SourceJournalID == "" || t.IntercompanyEntryID == "" {
		return PendingNoOriginalJournal, "the transfer has no recorded journal or intercompany pair"
	}
	return "", ""
}

// LedgerJournal is the part of a general-ledger-svc journal a correction is planned from.
type LedgerJournal struct {
	JournalID     string
	TenantID      string
	LegalEntityID string
	Status        string
	CurrencyCode  string
	Lines         []LedgerJournalLine
}

// LedgerJournalLine is one line of a LedgerJournal.
type LedgerJournalLine struct {
	JournalLineID string
	DebitAmount   Decimal
	CreditAmount  Decimal
}

// ReturnCorrectionLine is one line of the correction: the original line it reverses, and for the fee its mapping key.
type ReturnCorrectionLine struct {
	CorrectsLineID string
	MappingKey     string
	DebitAmount    Decimal
	CreditAmount   Decimal
}

// ReturnCorrectionPosting is the linked correction posted to general-ledger-svc.
type ReturnCorrectionPosting struct {
	SourceEventID     string
	LegalEntityID     string
	Period            PostingPeriod
	CurrencyCode      string
	CorrectsJournalID string
	CorrectionType    string
	Reason            string
	EvidenceRef       string
	Lines             []ReturnCorrectionLine
}

// ReturnCorrectionRef is the correction's identity in general-ledger-svc (source_event_id) and
// intercompany-accounting-svc (correction_ref): Q8 "Unique identity treasury-return:<return_id>".
func ReturnCorrectionRef(returnID string) string { return "treasury-return:" + returnID }

// ReturnCorrectionReason is the reason both corrections carry.
func ReturnCorrectionReason(r *TransferReturn) string {
	return "Treasury transfer " + r.TransferID + " returned (return " + r.ReturnID + "): " + r.Reason
}

// ReturnCorrectionEvidenceRef is the evidence both corrections carry: the return's, and the breakdown's when that is
// another document.
func ReturnCorrectionEvidenceRef(r *TransferReturn) string {
	if r.BreakdownEvidenceRef == "" || r.BreakdownEvidenceRef == r.EvidenceRef {
		return r.EvidenceRef
	}
	return r.EvidenceRef + "|" + r.BreakdownEvidenceRef
}

// PlanReturnCorrection is the correction of the transfer's journal for a verified return. The original is the
// transfer's own pair: one cash line credited and one receivable line debited, each the transfer amount, posted
// FINALIZED in the paying entity and the transfer's currency. Anything else is ErrOriginalJournalUnrecognised, never
// guessed at. The cash line is reversed by the net amount and by the fee (to the fee mapping); the receivable by the
// gross amount.
func PlanReturnCorrection(t *TreasuryTransfer, r *TransferReturn, orig *LedgerJournal, period PostingPeriod) (*ReturnCorrectionPosting, error) {
	if orig == nil || orig.JournalID != t.SourceJournalID || orig.TenantID != t.TenantID || orig.LegalEntityID != r.LegalEntityID ||
		orig.Status != "FINALIZED" || orig.CurrencyCode != t.CurrencyCode || len(orig.Lines) != 2 {
		return nil, fmt.Errorf("%w: journal %s", ErrOriginalJournalUnrecognised, t.SourceJournalID)
	}
	var cash, receivable *LedgerJournalLine
	for i := range orig.Lines {
		l := &orig.Lines[i]
		debitMatches, err1 := sameAmount(l.DebitAmount, t.Amount)
		creditMatches, err2 := sameAmount(l.CreditAmount, t.Amount)
		if err1 != nil || err2 != nil || l.JournalLineID == "" {
			return nil, fmt.Errorf("%w: an unreadable line in journal %s", ErrOriginalJournalUnrecognised, orig.JournalID)
		}
		switch {
		case creditMatches && l.DebitAmount.IsZero() && cash == nil:
			cash = l
		case debitMatches && l.CreditAmount.IsZero() && receivable == nil:
			receivable = l
		}
	}
	if cash == nil || receivable == nil {
		return nil, fmt.Errorf("%w: journal %s has no cash credit and receivable debit of %s", ErrOriginalJournalUnrecognised,
			orig.JournalID, t.Amount.MoneyText())
	}
	gross, err := r.ReturnedAmount.Cmp(t.Amount)
	if err != nil {
		return nil, err
	}
	correctionType := CorrectionTypeAdjustment
	if gross == 0 && r.FeeWithheldAmount.IsZero() {
		correctionType = CorrectionTypeExactReversal
	}
	lines := []ReturnCorrectionLine{{CorrectsLineID: cash.JournalLineID, DebitAmount: r.NetCreditedAmount}}
	if !r.FeeWithheldAmount.IsZero() {
		lines = append(lines, ReturnCorrectionLine{CorrectsLineID: cash.JournalLineID, MappingKey: ReturnFeeMappingKey, DebitAmount: r.FeeWithheldAmount})
	}
	lines = append(lines, ReturnCorrectionLine{CorrectsLineID: receivable.JournalLineID, CreditAmount: r.ReturnedAmount})
	return &ReturnCorrectionPosting{
		SourceEventID: ReturnCorrectionRef(r.ReturnID), LegalEntityID: r.LegalEntityID, Period: period, CurrencyCode: t.CurrencyCode,
		CorrectsJournalID: orig.JournalID, CorrectionType: correctionType, Reason: ReturnCorrectionReason(r),
		EvidenceRef: ReturnCorrectionEvidenceRef(r), Lines: lines,
	}, nil
}

func sameAmount(a, b Decimal) (bool, error) {
	if a == "" {
		return false, nil
	}
	c, err := a.Cmp(b)
	return c == 0, err
}

// ReturnCorrectionOutcome records one correction attempt: RECONCILED when PendingReason is empty, otherwise
// CORRECTION_PENDING with the reason. The journal and intercompany correction are kept from any attempt that got them.
type ReturnCorrectionOutcome struct {
	TenantID                 string
	TransferID               string
	ReturnID                 string
	ActorPrincipalID         string
	CorrectionJournalID      string
	IntercompanyCorrectionID string
	PendingReason            string
	PendingDetail            string

	// CorrectionIdentity is how this attempt reached general-ledger-svc and intercompany-accounting-svc
	// (CorrectionIdentityWorkload or CorrectionIdentityForwarded, TR-05d4c); empty when it reached neither.
	CorrectionIdentity string

	// AccountableActorID is the person accountable for the attempt when ActorPrincipalID is treasury itself (the
	// posting resumer's retry, TR-05b3): the person whose correction it repeats. Empty for a person's own attempt,
	// who is then accountable.
	AccountableActorID string
}

// Accountable is the person accountable for the attempt: AccountableActorID, or the person who made it; empty when
// neither is a person.
func (o ReturnCorrectionOutcome) Accountable() string {
	if o.AccountableActorID != "" {
		return o.AccountableActorID
	}
	if IsSystemActor(o.ActorPrincipalID) {
		return ""
	}
	return o.ActorPrincipalID
}

// PendingReasonFor classifies a failed step: what general-ledger-svc, intercompany-accounting-svc or
// accounting-period-svc answered.
func PendingReasonFor(err error) string {
	switch {
	case errors.Is(err, ErrWorkloadIdentityRefused):
		return PendingWorkloadIdentityRefused
	case errors.Is(err, ErrWorkloadIdentityUnavailable):
		return PendingWorkloadIdentityUnavailable
	case errors.Is(err, ErrAccountingPeriodNotOpen):
		return PendingPeriodClosed
	case errors.Is(err, ErrAccountingPeriodUnavailable):
		return PendingPeriodUnavailable
	case errors.Is(err, ErrLedgerMappingMissing):
		return PendingMappingMissing
	case errors.Is(err, ErrOriginalJournalUnrecognised), errors.Is(err, ErrLedgerJournalNotFound):
		return PendingOriginalUnrecognised
	case errors.Is(err, ErrLedgerRefused):
		return PendingGLRefused
	case errors.Is(err, ErrIntercompanyRefused):
		return PendingICRefused
	case errors.Is(err, ErrIntercompanyServiceUnavailable):
		return PendingICUnavailable
	default:
		return PendingGLUnavailable
	}
}
