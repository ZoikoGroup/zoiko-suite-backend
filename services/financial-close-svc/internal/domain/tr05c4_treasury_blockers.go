package domain

// Tracker TR-05c4 (CTO directive ZS-FIN-CTO-002 T8: "Without approved in-transit policy, hold accounting exception and
// block affected close"; SPEC_DEVIATIONS B48): a close asks treasury-svc which settled cross-entity transfers keep the
// legal entity's books from closing through the period's last day (treasury B49, GET /v1/treasury/close-blockers).

import (
	"fmt"
	"strings"
)

// TreasuryCloseBlocker is one transfer treasury-svc reports as blocking an entity's close.
type TreasuryCloseBlocker struct {
	Kind                string  `json:"kind"`
	TransferID          string  `json:"transfer_id"`
	SourceLegalEntityID string  `json:"source_legal_entity_id"`
	TargetLegalEntityID string  `json:"target_legal_entity_id"`
	Amount              string  `json:"amount"`
	CurrencyCode        string  `json:"currency_code"`
	AffectsFrom         string  `json:"affects_from"`
	DebitValueDate      *string `json:"debit_value_date,omitempty"`
	CreditValueDate     *string `json:"credit_value_date,omitempty"`
	Reason              string  `json:"reason"`
}

// Treasury's blocker kinds (treasury B49).
const (
	TreasuryBlockerJournalHeld    = "JOURNAL_HELD"
	TreasuryBlockerLegDatesDiffer = "LEG_VALUE_DATES_DIFFER"
	TreasuryBlockerCreditReversed = "CREDIT_EVIDENCE_REVERSED"
)

const maxNamedTreasuryCloseBlockers = 10

// ErrTreasuryCloseBlockersForbidden: treasury-svc refused this principal its close blockers (TREASURY_POSITIONS_VIEW on
// the legal entity). The close cannot prove no transfer blocks it, so it does not proceed; the caller is told it is a
// permission, not an outage.
const ErrTreasuryCloseBlockersForbidden = errorString("not permitted to read treasury-svc's close blockers (TREASURY_POSITIONS_VIEW on the legal entity)")

// TreasuryCloseBlockerIssues renders treasury's blockers as close issues: one line naming the count and up to ten
// transfers (kind, first affected day, amount and treasury's reason), so whoever closes can act without opening treasury.
// Empty when nothing blocks.
func TreasuryCloseBlockerIssues(blockers []TreasuryCloseBlocker) []string {
	if len(blockers) == 0 {
		return nil
	}
	named := make([]string, 0, maxNamedTreasuryCloseBlockers)
	for i, b := range blockers {
		if i == maxNamedTreasuryCloseBlockers {
			break
		}
		named = append(named, fmt.Sprintf("transfer %s %s from %s, %s %s: %s", b.TransferID, b.Kind, b.AffectsFrom,
			b.Amount, b.CurrencyCode, b.Reason))
	}
	msg := fmt.Sprintf("treasury_transfer_blocked: %d cross-entity treasury %s blocking the close: %s",
		len(blockers), pluralWord(len(blockers), "transfer", "transfers"), strings.Join(named, "; "))
	if len(blockers) > len(named) {
		msg += fmt.Sprintf("; and %d more", len(blockers)-len(named))
	}
	return []string{msg}
}

func pluralWord(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
