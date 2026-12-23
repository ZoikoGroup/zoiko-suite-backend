package handler

import (
	"errors"
	"fmt"
	"net/http"

	"zoiko.io/treasury-svc/internal/domain"
)

// postTransferJournal posts a settled cross-entity transfer's journal into the accounting period REF-05 assigns to
// its settlement date (tracker TR-16b, SPEC_DEVIATIONS B40):
//
//   - The posting date is the settlement's date (T8: cash moves on settlement; interim until TR-05c carries the
//     bank's booking/value date). accounting-period-svc names the period that covers it for the paying entity.
//   - A period that is missing, ambiguous or not accepting postings refuses (409 accounting_period_not_open): the
//     journal is never moved into another period. Only the Controller's authorized reopen lets it post (directive
//     ZS-FIN-CTO-002 T8: "No mutation of closed-period journals").
//   - Except when general-ledger-svc already committed this transfer's journal (posted, then the period closed
//     before the transfer recorded it): that journal is recorded, not refused and not posted twice.
//   - accounting-period-svc not answering refuses too (503 accounting_period_unavailable); it never defaults to open.
func (h *Handler) postTransferJournal(r *http.Request, tenantID, principalID, correlationID, legalEntityID string, transfer *domain.TreasuryTransfer) (string, error) {
	if _, ok := domain.TransferPostingDate(transfer); !ok {
		return "", fmt.Errorf("%w: the transfer has no settlement date", domain.ErrTransferAwaitingSettlement)
	}
	// ZS-FIN-CTO-003 Q18: BNK-07's status date is not a posting date. Until the bank's value date is evidenced (TR-05c)
	// the journal is held; one general-ledger-svc already committed for the transfer is still recorded.
	if h.bankValueDates == nil {
		journalID, found, err := h.transferClients.FindTreasuryTransferJournal(r.Context(), tenantID, principalID, correlationID, transfer.TransferID)
		if err != nil {
			return "", err
		}
		if found {
			return journalID, nil
		}
		return "", domain.ErrBankValueDateRequired
	}
	valueDate, ok, err := h.bankValueDates.BankValueDate(r.Context(), transfer)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", domain.ErrBankValueDateRequired
	}
	postingDate := domain.UTCDate(valueDate)
	period, err := h.transferClients.ResolvePostingPeriod(r.Context(), tenantID, legalEntityID, postingDate)
	if err == nil && !period.PostingAllowed {
		err = fmt.Errorf("%w: period %s is %s (%s)", domain.ErrAccountingPeriodNotOpen, period.Key, period.State, period.Reason)
	}
	if errors.Is(err, domain.ErrAccountingPeriodNotOpen) {
		journalID, found, ferr := h.transferClients.FindTreasuryTransferJournal(r.Context(), tenantID, principalID, correlationID, transfer.TransferID)
		if ferr != nil {
			return "", ferr
		}
		if found {
			return journalID, nil
		}
		return "", err
	}
	if err != nil {
		return "", err
	}
	return h.transferClients.PostTreasuryTransferJournal(r.Context(), tenantID, principalID, correlationID,
		legalEntityID, period, transfer.TransferID, transfer.Amount, transfer.CurrencyCode)
}
