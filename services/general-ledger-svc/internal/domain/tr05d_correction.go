package domain

import (
	"math/big"
	"strings"
)

// Linked corrections (tracker TR-05d1; CTO directive ZS-FIN-CTO-003 Q8; SPEC_DEVIATIONS B34; migration 000044).
//
// A posted journal is corrected by a new journal posted through POST /v1/postings/events with a `correction`. Each line
// of the correcting journal that reverses principal names the original line it reverses (`corrects_line_id`); it takes
// the original line's account unless it names a mapping key (a returned amount the bank withheld as a fee is reversed
// from the cash line but booked to the fee account). Other lines (a fee or FX difference that reverses nothing) name
// only a mapping key. The original journal is never changed.
//
// EXACT_REVERSAL only when every line of the original is reversed in full, to its own account, with nothing else and no
// earlier correction; anything else is an ADJUSTMENT. The type is derived here and a request that names the other one is
// refused, so the label is always true.

const (
	CorrectionTypeExactReversal = "EXACT_REVERSAL"
	CorrectionTypeAdjustment    = "ADJUSTMENT"
)

// PostingCorrection is the `correction` of a PostAccountingEventRequest.
type PostingCorrection struct {
	CorrectsJournalID string `json:"corrects_journal_id"`
	CorrectionType    string `json:"correction_type"`
	CorrectionReason  string `json:"correction_reason"`
	EvidenceRef       string `json:"evidence_ref"`

	// AccountableActorID is the person accountable for a correction a workload posts (TR-05d4b; ZS-FIN-CTO-003 Q12:
	// "persist verifier/accountable actor separately from service principal"). Required from a workload; a person
	// posting a correction is its accountable actor and may leave it empty or name themselves.
	AccountableActorID string `json:"accountable_actor_id,omitempty"`
}

// JournalCorrection is a recorded correction: the correcting journal, what it corrects, and why.
type JournalCorrection struct {
	CorrectionJournalID  string                 `json:"correction_journal_id"`
	TenantID             string                 `json:"tenant_id"`
	LegalEntityID        string                 `json:"legal_entity_id"`
	CorrectsJournalID    string                 `json:"corrects_journal_id"`
	CorrectionType       string                 `json:"correction_type"`
	CorrectionReason     string                 `json:"correction_reason"`
	EvidenceRef          string                 `json:"evidence_ref"`
	SourceEventID        string                 `json:"source_event_id"`
	CreatedByPrincipalID string                 `json:"created_by_principal_id"`
	Allocations          []CorrectionAllocation `json:"allocations"`

	// AccountableActorID is the person accountable for the correction (TR-05d4b); CreatedByWorkload names the workload
	// that posted it as CreatedByPrincipalID, empty when a person did.
	AccountableActorID string `json:"accountable_actor_id"`
	CreatedByWorkload  string `json:"created_by_workload,omitempty"`
}

// CorrectionAllocation is how much of an original line one correcting line reverses. CorrectionLineIndex is the line's
// position in the correcting journal until it is written; CorrectionLineID is set once it is.
type CorrectionAllocation struct {
	CorrectionLineIndex int    `json:"-"`
	CorrectionLineID    string `json:"correction_line_id,omitempty"`
	OriginalLineID      string `json:"original_line_id"`
	CurrencyCode        string `json:"currency_code"`
	Amount              Amount `json:"amount"`
}

// CorrectionLine is a requested line of a correcting journal, its mapping key (if any) already resolved to AccountCode.
type CorrectionLine struct {
	CorrectsLineID string
	AccountCode    string
	DebitAmount    Amount
	CreditAmount   Amount
	Description    string
}

// CorrectionPlanner turns a request into the correcting journal's lines and allocations, given the original journal (locked)
// and how much of each of its lines is already corrected.
type CorrectionPlanner func(orig *JournalHeader, origLines []JournalLine, corrected map[string]Amount) ([]JournalLine, []CorrectionAllocation, error)

// LineResidual is what remains to be corrected of one original line.
type LineResidual struct {
	JournalLineID string `json:"journal_line_id"`
	AccountCode   string `json:"account_code"`
	Side          string `json:"side"`
	Amount        Amount `json:"amount"`
	Corrected     Amount `json:"corrected"`
	Residual      Amount `json:"residual"`
}

const (
	ErrCorrectionInvalid           = errorString("a correction needs corrects_journal_id, correction_type EXACT_REVERSAL or ADJUSTMENT, a correction_reason and an evidence_ref")
	ErrCorrectionOriginalNotFound  = errorString("the journal to correct was not found")
	ErrCorrectionOriginalNotPosted = errorString("only a FINALIZED journal can be corrected")
	ErrCorrectionScopeMismatch     = errorString("a correction is posted in the legal entity and currency of the journal it corrects")
	ErrCorrectionDateBeforeOrig    = errorString("a correction cannot be dated before the journal it corrects")
	ErrCorrectionLineUnknown       = errorString("corrects_line_id names no line of the journal being corrected")
	ErrCorrectionLineSide          = errorString("a correcting line reverses its original line: the opposite side, one positive amount")
	ErrCorrectionExceedsResidual   = errorString("the correction reverses more of a line than remains uncorrected")
	ErrCorrectionNothingReversed   = errorString("a correction reverses at least one line of the journal it corrects")
	ErrCorrectionUnallocatedLine   = errorString("a line that reverses no original line needs a mapping_key and is allowed only in an ADJUSTMENT")
	ErrCorrectionUnbalanced        = errorString("the correcting journal does not balance")
	ErrCorrectionNotExact          = errorString("EXACT_REVERSAL reverses every line of the journal in full to its own account, as its first correction; this is an ADJUSTMENT")
	ErrCorrectionIsExact           = errorString("this correction reverses every line in full as the first correction: it is an EXACT_REVERSAL")
	ErrSourceEventConflict         = errorString("this source_event_id was already posted with a different request")
	ErrJournalHasCorrections       = errorString("the journal has linked corrections and cannot be reversed whole")
)

// ValidCorrectionRequest checks the correction's own fields.
func ValidCorrectionRequest(c *PostingCorrection) bool {
	return c != nil && strings.TrimSpace(c.CorrectsJournalID) != "" &&
		(c.CorrectionType == CorrectionTypeExactReversal || c.CorrectionType == CorrectionTypeAdjustment) &&
		strings.TrimSpace(c.CorrectionReason) != "" && strings.TrimSpace(c.EvidenceRef) != ""
}

// PlanCorrection turns the requested lines into the correcting journal's lines and allocations, against the original
// journal and what its lines have already been corrected by (corrected, by original line id). Called with the original
// locked, so corrected is current.
func PlanCorrection(orig *JournalHeader, origLines []JournalLine, corrected map[string]Amount, legalEntityID, currency string,
	postingDate Date, c *PostingCorrection, req []CorrectionLine) ([]JournalLine, []CorrectionAllocation, error) {
	if orig == nil {
		return nil, nil, ErrCorrectionOriginalNotFound
	}
	if orig.Status != JournalStatusFinalized {
		return nil, nil, ErrCorrectionOriginalNotPosted
	}
	if orig.LegalEntityID != legalEntityID || orig.CurrencyCode != currency {
		return nil, nil, ErrCorrectionScopeMismatch
	}
	if !orig.PostingDate.IsZero() && postingDate.Before(orig.PostingDate.Time) {
		return nil, nil, ErrCorrectionDateBeforeOrig
	}
	byID := make(map[string]*JournalLine, len(origLines))
	for i := range origLines {
		byID[origLines[i].JournalLineID] = &origLines[i]
	}
	priorAny := false
	for _, a := range corrected {
		if a.Sign() > 0 {
			priorAny = true
		}
	}

	lines := make([]JournalLine, 0, len(req))
	var allocs []CorrectionAllocation
	reversed := map[string]*big.Rat{}
	debit, credit := new(big.Rat), new(big.Rat)
	exact := !priorAny
	for i, l := range req {
		if !((l.DebitAmount.Sign() > 0 && l.CreditAmount.IsZero()) || (l.CreditAmount.Sign() > 0 && l.DebitAmount.IsZero())) {
			return nil, nil, ErrCorrectionLineSide
		}
		debit.Add(debit, l.DebitAmount.Rat())
		credit.Add(credit, l.CreditAmount.Rat())
		if l.CorrectsLineID == "" {
			if l.AccountCode == "" || c.CorrectionType != CorrectionTypeAdjustment {
				return nil, nil, ErrCorrectionUnallocatedLine
			}
			exact = false
			lines = append(lines, JournalLine{AccountCode: l.AccountCode, DebitAmount: l.DebitAmount, CreditAmount: l.CreditAmount, Description: l.Description})
			continue
		}
		o, ok := byID[l.CorrectsLineID]
		if !ok {
			return nil, nil, ErrCorrectionLineUnknown
		}
		amount := l.DebitAmount
		if o.DebitAmount.Sign() > 0 {
			if l.CreditAmount.IsZero() {
				return nil, nil, ErrCorrectionLineSide
			}
			amount = l.CreditAmount
		} else if l.DebitAmount.IsZero() {
			return nil, nil, ErrCorrectionLineSide
		}
		if reversed[o.JournalLineID] == nil {
			reversed[o.JournalLineID] = new(big.Rat)
		}
		reversed[o.JournalLineID].Add(reversed[o.JournalLineID], amount.Rat())
		total := SumAmounts(o.DebitAmount, o.CreditAmount)
		if new(big.Rat).Add(reversed[o.JournalLineID], corrected[o.JournalLineID].Rat()).Cmp(total) > 0 {
			return nil, nil, ErrCorrectionExceedsResidual
		}
		account := o.AccountCode
		line := JournalLine{DebitAmount: l.DebitAmount, CreditAmount: l.CreditAmount, Description: l.Description, Dimensions: o.Dimensions,
			CounterpartyID: o.CounterpartyID}
		if l.AccountCode != "" && l.AccountCode != o.AccountCode {
			account, exact = l.AccountCode, false
		} else {
			// Reversed to its own account: the line keeps every fact of the line it reverses.
			line.TaxCode, line.TaxLogicSnapshotID, line.TaxDetailRef = o.TaxCode, o.TaxLogicSnapshotID, o.TaxDetailRef
			line.TransactionCcy, line.RateRef, line.PostingRuleLineRef, line.SourceLineRef = o.TransactionCcy, o.RateRef, o.PostingRuleLineRef, o.SourceLineRef
		}
		line.AccountCode = account
		if line.Description == "" {
			line.Description = o.Description
		}
		allocs = append(allocs, CorrectionAllocation{CorrectionLineIndex: i, OriginalLineID: o.JournalLineID, CurrencyCode: currency, Amount: amount})
		lines = append(lines, line)
	}
	if len(allocs) == 0 {
		return nil, nil, ErrCorrectionNothingReversed
	}
	if debit.Cmp(credit) != 0 {
		return nil, nil, ErrCorrectionUnbalanced
	}
	for _, o := range origLines {
		r := reversed[o.JournalLineID]
		if r == nil || r.Cmp(SumAmounts(o.DebitAmount, o.CreditAmount)) != 0 {
			exact = false
		}
	}
	if c.CorrectionType == CorrectionTypeExactReversal && !exact {
		return nil, nil, ErrCorrectionNotExact
	}
	if c.CorrectionType == CorrectionTypeAdjustment && exact {
		return nil, nil, ErrCorrectionIsExact
	}
	return lines, allocs, nil
}

// Residuals reports, for each line of a journal, how much has been corrected and how much remains.
func Residuals(origLines []JournalLine, corrected map[string]Amount) []LineResidual {
	out := make([]LineResidual, 0, len(origLines))
	for _, o := range origLines {
		side, total := "DEBIT", o.DebitAmount
		if o.CreditAmount.Sign() > 0 {
			side, total = "CREDIT", o.CreditAmount
		}
		done := corrected[o.JournalLineID]
		rest, _ := amountOf(new(big.Rat).Sub(total.Rat(), done.Rat()))
		out = append(out, LineResidual{JournalLineID: o.JournalLineID, AccountCode: o.AccountCode, Side: side, Amount: total,
			Corrected: done, Residual: rest})
	}
	return out
}
