package domain

import (
	"fmt"
	"math/big"
	"strings"
	"time"
	"unicode/utf8"
)

// TR-05d2 (CTO directive ZS-FIN-CTO-003 Q10, SPEC_DEVIATIONS B17): a paired
// intercompany correction. The original pair is never edited. A correction
// is an immutable record linked to the pair, naming how much principal it
// corrects (in each side's currency); each entity then books its own
// correction journal in general-ledger-svc (a TR-05d1 linked correction of
// that side's original journal), and the journal is recorded here as that
// side's leg. The correction is COMPLETE only when both legs are recorded:
// one side corrected and the other not is INCOMPLETE, stays in the recovery
// queue and shows as a break in the entry-legs control population, which
// blocks the affected close (FIN-CTRL-014).

const (
	CorrectionStatusIncomplete = "INCOMPLETE"
	CorrectionStatusComplete   = "COMPLETE"

	// CorrectionLegRecorded / CorrectionLegPending are the correction_status
	// attribute of a correction record in the entry-legs population.
	CorrectionLegRecorded = "RECORDED"
	CorrectionLegPending  = "PENDING"

	// ReciprocalStatusCorrectionIncomplete is the reciprocal-balances group
	// holding the principal of corrections that are not yet booked on both
	// sides. It is not a pair match status.
	ReciprocalStatusCorrectionIncomplete = "CORRECTION_INCOMPLETE"

	maxCorrectionRefLen  = 255
	maxEvidenceRefLen    = 512
	maxCorrectionReasonL = 2000
)

// OpenCorrectionRequest is the body of POST /v1/intercompany/entries/{id}/corrections.
type OpenCorrectionRequest struct {
	// CorrectionRef is the caller's identity for the correction (e.g.
	// treasury-return:<return_id>). The same ref with the same content
	// replays; with different content it conflicts.
	CorrectionRef string  `json:"correction_ref"`
	Principal     Decimal `json:"principal"`
	// CounterpartyPrincipal is required for a cross-currency pair. For a
	// same-currency pair it may be omitted (it is the principal) and, when
	// sent, must equal the principal.
	CounterpartyPrincipal *Decimal `json:"counterparty_principal,omitempty"`
	Reason                string   `json:"reason"`
	EvidenceRef           string   `json:"evidence_ref"`

	// AccountableActorID names the person accountable for the correction
	// (tracker TR-05d4b, ZS-FIN-CTO-003 Q12): required from a workload, which
	// names the person who asked for it; a person names only themself, or
	// nobody.
	AccountableActorID string `json:"accountable_actor_id,omitempty"`
}

// RecordCorrectionLegRequest is the body of
// POST /v1/intercompany/corrections/{correction_id}/legs.
type RecordCorrectionLegRequest struct {
	Leg                 string `json:"leg"`
	CorrectionJournalID string `json:"correction_journal_id"`
	EvidenceRef         string `json:"evidence_ref"`

	// AccountableActorID: as on OpenCorrectionRequest.
	AccountableActorID string `json:"accountable_actor_id,omitempty"`
}

// CorrectionLeg is one entity's booked correction journal.
type CorrectionLeg struct {
	Leg                   string    `json:"leg"`
	LegalEntityID         string    `json:"legal_entity_id"`
	OriginalJournalID     string    `json:"original_journal_id"`
	CorrectionJournalID   string    `json:"correction_journal_id"`
	Amount                Decimal   `json:"amount"`
	CurrencyCode          string    `json:"currency_code"`
	EvidenceRef           string    `json:"evidence_ref"`
	RecordedByPrincipalID string    `json:"recorded_by_principal_id"`
	RecordedAt            time.Time `json:"recorded_at"`

	// AccountableActorID is the person accountable for the leg, recorded
	// apart from the principal that recorded it; RecordedByWorkload is the
	// workload that recorded it under its own identity, "" for a person
	// (TR-05d4b, migration 000013).
	AccountableActorID string `json:"accountable_actor_id"`
	RecordedByWorkload string `json:"recorded_by_workload,omitempty"`
}

// IntercompanyCorrection is one correction of a pair with the legs booked so
// far. Status and MissingLegs are derived from Legs.
type IntercompanyCorrection struct {
	CorrectionID             string          `json:"correction_id"`
	TenantID                 string          `json:"tenant_id"`
	IntercompanyEntryID      string          `json:"intercompany_entry_id"`
	SourceLegalEntityID      string          `json:"source_legal_entity_id"`
	TargetLegalEntityID      string          `json:"target_legal_entity_id"`
	CorrectionRef            string          `json:"correction_ref"`
	Principal                Decimal         `json:"principal"`
	CurrencyCode             string          `json:"currency_code"`
	CounterpartyPrincipal    Decimal         `json:"counterparty_principal"`
	CounterpartyCurrencyCode string          `json:"counterparty_currency_code"`
	Reason                   string          `json:"reason"`
	EvidenceRef              string          `json:"evidence_ref"`
	CreatedByPrincipalID     string          `json:"created_by_principal_id"`
	CreatedAt                time.Time       `json:"created_at"`
	Status                   string          `json:"status"`
	Legs                     []CorrectionLeg `json:"legs"`
	MissingLegs              []string        `json:"missing_legs"`

	// AccountableActorID and CreatedByWorkload: as on CorrectionLeg.
	AccountableActorID string `json:"accountable_actor_id"`
	CreatedByWorkload  string `json:"created_by_workload,omitempty"`
}

// Leg returns the recorded leg named leg, or nil.
func (c *IntercompanyCorrection) Leg(leg string) *CorrectionLeg {
	for i := range c.Legs {
		if c.Legs[i].Leg == leg {
			return &c.Legs[i]
		}
	}
	return nil
}

// Derive sets Status and MissingLegs from Legs. A correction is COMPLETE
// only when both the source and the target leg are recorded.
func (c *IntercompanyCorrection) Derive() {
	if c.Legs == nil {
		c.Legs = []CorrectionLeg{}
	}
	c.MissingLegs = []string{}
	for _, leg := range []string{LegSource, LegTarget} {
		if c.Leg(leg) == nil {
			c.MissingLegs = append(c.MissingLegs, leg)
		}
	}
	c.Status = CorrectionStatusComplete
	if len(c.MissingLegs) > 0 {
		c.Status = CorrectionStatusIncomplete
	}
}

// SameContent reports whether o asks for the same correction as c (a
// replay), comparing amounts exactly as numbers.
func (c *IntercompanyCorrection) SameContent(o *IntercompanyCorrection) bool {
	return c.IntercompanyEntryID == o.IntercompanyEntryID &&
		equalAmounts(c.Principal, o.Principal) &&
		equalAmounts(c.CounterpartyPrincipal, o.CounterpartyPrincipal) &&
		c.Reason == o.Reason && c.EvidenceRef == o.EvidenceRef
}

// ExpectedLeg is what a leg of c must book, from the pair's own side: its
// entity, the original journal it corrects, and the principal and currency.
// ErrCorrectionTargetNotBooked is returned for the target leg of a pair with
// no target journal: the receiver has booked nothing yet, so there is nothing
// on its side to correct until it does.
func (c *IntercompanyCorrection) ExpectedLeg(entry *IntercompanyEntry, leg string) (*CorrectionLeg, error) {
	switch leg {
	case LegSource:
		return &CorrectionLeg{Leg: LegSource, LegalEntityID: entry.SourceLegalEntityID, OriginalJournalID: entry.SourceJournalID,
			Amount: c.Principal, CurrencyCode: c.CurrencyCode}, nil
	case LegTarget:
		if entry.TargetJournalID == nil || *entry.TargetJournalID == "" {
			return nil, ErrCorrectionTargetNotBooked
		}
		return &CorrectionLeg{Leg: LegTarget, LegalEntityID: entry.TargetLegalEntityID, OriginalJournalID: *entry.TargetJournalID,
			Amount: c.CounterpartyPrincipal, CurrencyCode: c.CounterpartyCurrencyCode}, nil
	}
	return nil, fmt.Errorf("%w: leg must be source or target", ErrCorrectionInvalid)
}

// EntryCorrections is GET /v1/intercompany/entries/{id}/corrections: every
// correction of the pair and what is left to correct.
type EntryCorrections struct {
	IntercompanyEntryID              string                   `json:"intercompany_entry_id"`
	Amount                           Decimal                  `json:"amount"`
	CurrencyCode                     string                   `json:"currency_code"`
	CounterpartyAmount               Decimal                  `json:"counterparty_amount"`
	CounterpartyCurrencyCode         string                   `json:"counterparty_currency_code"`
	CorrectedPrincipal               Decimal                  `json:"corrected_principal"`
	UncorrectedPrincipal             Decimal                  `json:"uncorrected_principal"`
	CorrectedCounterpartyPrincipal   Decimal                  `json:"corrected_counterparty_principal"`
	UncorrectedCounterpartyPrincipal Decimal                  `json:"uncorrected_counterparty_principal"`
	IncompleteCount                  int                      `json:"incomplete_count"`
	Corrections                      []IntercompanyCorrection `json:"corrections"`
}

// Residuals fills the corrected and uncorrected totals from Corrections.
func (e *EntryCorrections) Residuals() error {
	sum := func(pick func(c *IntercompanyCorrection) Decimal) (*big.Rat, error) {
		total := new(big.Rat)
		for i := range e.Corrections {
			r, err := pick(&e.Corrections[i]).Rat()
			if err != nil {
				return nil, err
			}
			total.Add(total, r)
		}
		return total, nil
	}
	residual := func(of Decimal, corrected *big.Rat) (Decimal, Decimal, error) {
		total, err := of.Rat()
		if err != nil {
			return "", "", err
		}
		c, err := ExactDecimal(corrected)
		if err != nil {
			return "", "", err
		}
		u, err := ExactDecimal(new(big.Rat).Sub(total, corrected))
		if err != nil {
			return "", "", err
		}
		return c, u, nil
	}
	p, err := sum(func(c *IntercompanyCorrection) Decimal { return c.Principal })
	if err != nil {
		return err
	}
	cp, err := sum(func(c *IntercompanyCorrection) Decimal { return c.CounterpartyPrincipal })
	if err != nil {
		return err
	}
	if e.CorrectedPrincipal, e.UncorrectedPrincipal, err = residual(e.Amount, p); err != nil {
		return err
	}
	if e.CorrectedCounterpartyPrincipal, e.UncorrectedCounterpartyPrincipal, err = residual(e.CounterpartyAmount, cp); err != nil {
		return err
	}
	e.IncompleteCount = 0
	for i := range e.Corrections {
		if e.Corrections[i].Status != CorrectionStatusComplete {
			e.IncompleteCount++
		}
	}
	return nil
}

// ValidateOpenCorrection checks a request against its pair and returns the
// correction to record (without ids, actor or time). Over-correction is
// checked by the store under the pair lock, not here.
func ValidateOpenCorrection(entry *IntercompanyEntry, req OpenCorrectionRequest) (*IntercompanyCorrection, error) {
	if !printable(req.CorrectionRef, maxCorrectionRefLen) || isBlank(req.CorrectionRef) {
		return nil, fmt.Errorf("%w: correction_ref must be 1-%d printable characters", ErrCorrectionInvalid, maxCorrectionRefLen)
	}
	if isBlank(req.Reason) || !utf8.ValidString(req.Reason) || utf8.RuneCountInString(req.Reason) > maxCorrectionReasonL {
		return nil, fmt.Errorf("%w: reason is required (at most %d characters)", ErrCorrectionInvalid, maxCorrectionReasonL)
	}
	if !printable(req.EvidenceRef, maxEvidenceRefLen) || isBlank(req.EvidenceRef) {
		return nil, fmt.Errorf("%w: evidence_ref must be 1-%d printable characters", ErrCorrectionInvalid, maxEvidenceRefLen)
	}
	principal, err := ValidatePositiveAmount(req.Principal)
	if err != nil {
		return nil, fmt.Errorf("%w: principal: %v", ErrCorrectionInvalid, err)
	}
	var counterparty *big.Rat
	sameCurrency := entry.CurrencyCode == entry.CounterpartyCurrencyCode
	switch {
	case req.CounterpartyPrincipal == nil && sameCurrency:
		counterparty = principal
	case req.CounterpartyPrincipal == nil:
		return nil, fmt.Errorf("%w: counterparty_principal is required for a cross-currency pair", ErrCorrectionInvalid)
	default:
		counterparty, err = ValidatePositiveAmount(*req.CounterpartyPrincipal)
		if err != nil {
			return nil, fmt.Errorf("%w: counterparty_principal: %v", ErrCorrectionInvalid, err)
		}
		if sameCurrency && counterparty.Cmp(principal) != 0 {
			return nil, fmt.Errorf("%w: counterparty_principal must equal principal for a same-currency pair", ErrCorrectionInvalid)
		}
	}
	return &IntercompanyCorrection{
		IntercompanyEntryID:      entry.IntercompanyEntryID,
		SourceLegalEntityID:      entry.SourceLegalEntityID,
		TargetLegalEntityID:      entry.TargetLegalEntityID,
		CorrectionRef:            req.CorrectionRef,
		Principal:                Decimal(CanonicalAmount(principal)),
		CurrencyCode:             entry.CurrencyCode,
		CounterpartyPrincipal:    Decimal(CanonicalAmount(counterparty)),
		CounterpartyCurrencyCode: entry.CounterpartyCurrencyCode,
		Reason:                   req.Reason,
		EvidenceRef:              req.EvidenceRef,
	}, nil
}

// ValidateLegRequest checks the shape of a record-leg request.
func ValidateLegRequest(req RecordCorrectionLegRequest) error {
	if req.Leg != LegSource && req.Leg != LegTarget {
		return fmt.Errorf("%w: leg must be source or target", ErrCorrectionInvalid)
	}
	if isBlank(req.CorrectionJournalID) {
		return fmt.Errorf("%w: correction_journal_id is required", ErrCorrectionInvalid)
	}
	if !printable(req.EvidenceRef, maxEvidenceRefLen) || isBlank(req.EvidenceRef) {
		return fmt.Errorf("%w: evidence_ref must be 1-%d printable characters", ErrCorrectionInvalid, maxEvidenceRefLen)
	}
	return nil
}

// CheckCorrectionMovement checks that a correction journal reverses the
// original journal's intercompany position by exactly amount: the net
// movement (debits minus credits) on the lines general-ledger-svc classifies
// as intercompany has the opposite sign to the original's, and its size is
// the leg's principal. originalNet and correctionNet come from
// IntercompanyNet. Anything else (no intercompany movement, same direction,
// a different amount) is refused, never adjusted.
func CheckCorrectionMovement(originalNet, correctionNet, amount *big.Rat) error {
	if originalNet.Sign() == 0 {
		return fmt.Errorf("%w: the original journal has no net intercompany position to correct", ErrCorrectionLegMismatch)
	}
	if correctionNet.Sign() == 0 {
		return fmt.Errorf("%w: the correction journal moves no intercompany balance", ErrCorrectionLegMismatch)
	}
	if correctionNet.Sign() == originalNet.Sign() {
		return fmt.Errorf("%w: the correction journal moves the intercompany balance in the same direction as the original", ErrCorrectionLegMismatch)
	}
	if new(big.Rat).Abs(correctionNet).Cmp(amount) != 0 {
		return fmt.Errorf("%w: the correction journal reverses %s of intercompany balance, the leg's principal is %s",
			ErrCorrectionLegMismatch, CanonicalAmount(new(big.Rat).Abs(correctionNet)), CanonicalAmount(amount))
	}
	return nil
}

// IntercompanyNet is the exact net movement (debits minus credits) over the
// given lines that are intercompany-designated. found is false when no line
// is.
func IntercompanyNet(lines []NetLine) (net *big.Rat, found bool, err error) {
	net = new(big.Rat)
	for _, l := range lines {
		if !l.Intercompany {
			continue
		}
		found = true
		if l.Debit != "" {
			d, err := l.Debit.Rat()
			if err != nil {
				return nil, true, err
			}
			net.Add(net, d)
		}
		if l.Credit != "" {
			c, err := l.Credit.Rat()
			if err != nil {
				return nil, true, err
			}
			net.Sub(net, c)
		}
	}
	return net, found, nil
}

// NetLine is the part of a general-ledger journal line IntercompanyNet reads.
type NetLine struct {
	Debit, Credit Decimal
	Intercompany  bool
}

func equalAmounts(a, b Decimal) bool {
	ra, errA := a.Rat()
	rb, errB := b.Rat()
	return errA == nil && errB == nil && ra.Cmp(rb) == 0
}

func isBlank(s string) bool { return strings.TrimSpace(s) == "" }

var (
	ErrCorrectionInvalid = errorString("invalid intercompany correction")
	// ErrCorrectionExceedsPrincipal: the corrections of a pair together may
	// not correct more than the pair's principal on either side, whatever
	// the pair's match status.
	ErrCorrectionExceedsPrincipal = errorString("correction exceeds the pair's uncorrected principal")
	// ErrCorrectionRefConflict: the correction_ref is already used for a
	// different correction (another pair, or different content).
	ErrCorrectionRefConflict = errorString("correction_ref is already used for a different correction")
	ErrCorrectionNotFound    = errorString("intercompany correction not found")
	// ErrCorrectionLegConflict: the leg is already recorded with a different
	// journal or evidence.
	ErrCorrectionLegConflict = errorString("this correction leg is already recorded with a different journal")
	// ErrCorrectionJournalInUse: a general-ledger journal corrects at most
	// one leg of one correction.
	ErrCorrectionJournalInUse = errorString("the correction journal is already recorded for another correction leg")
	// ErrCorrectionTargetNotBooked: the pair has no target journal yet, so
	// its target leg cannot be corrected; the correction stays INCOMPLETE
	// until the receiver books (and the pair is matched) and then corrects.
	ErrCorrectionTargetNotBooked = errorString("the pair has no target journal yet; the target leg cannot be corrected until the receiver books")
	// ErrCorrectionLegMismatch: the general-ledger journal is not this leg's
	// correction (wrong entity, status, currency, link or amount).
	ErrCorrectionLegMismatch = errorString("the journal is not a valid correction of this leg")
	// ErrCorrectionPairChanged: the pair no longer matches what the leg was
	// verified against (e.g. its target journal changed) — re-read and retry.
	ErrCorrectionPairChanged = errorString("the pair changed while the correction leg was being verified")
)
