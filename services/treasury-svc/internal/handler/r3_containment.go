package handler

// CTO directive ZS-FIN-CTO-003 P0 containment in treasury: nothing is dispatched before its value date, without a
// governed transfer type, or without a certified bank and rail calendar; no cross-entity journal is posted on BNK-07's
// status date. See domain/r3_containment.go.

import (
	"context"
	"fmt"
	"time"

	"zoiko.io/treasury-svc/internal/domain"
)

// DispatchPolicy decides whether an approved transfer may be sent to BNK-06 now: its governed type is enabled for the
// route and the certified bank and rail calendar confirms the value date is due today and before the cut-off
// (ZS-FIN-CTO-003 Q1, Q4). It returns the calendar profile that decided, which the release records (TR-15b4b).
type DispatchPolicy interface {
	CheckDispatch(ctx context.Context, transfer *domain.TreasuryTransfer, source *domain.BankAccount, correlationID string, now time.Time) (domain.RailCalendarEvidence, error)
}

// WithDispatchPolicy sets the policy dispatch is checked against. Production sets none until the type register and the
// certified calendar exist and their owners enable them.
func (h *Handler) WithDispatchPolicy(p DispatchPolicy) *Handler {
	h.dispatch = p
	return h
}

// checkDispatch is the containment gate before a payment leaves: a value date not yet today in any time zone first (Q3,
// TR-15b4c: refused without asking; whether it is today in the paying rail's zone is the calendar's answer, through the
// policy), then the policy; with no policy, the transfer is untyped and the calendar unverified.
func (h *Handler) checkDispatch(ctx context.Context, transfer *domain.TreasuryTransfer, source *domain.BankAccount, correlationID string, now time.Time) (domain.RailCalendarEvidence, error) {
	if domain.ValueDateNotReachedAnywhere(transfer.ValueDate, now) {
		return domain.RailCalendarEvidence{}, fmt.Errorf("%w: value date %s", domain.ErrValueDateNotReached, transfer.ValueDate)
	}
	if h.dispatch == nil {
		return domain.RailCalendarEvidence{}, fmt.Errorf("%w; %w", domain.ErrTransferTypeRequired, domain.ErrDispatchCutoffUnverified)
	}
	return h.dispatch.CheckDispatch(ctx, transfer, source, correlationID, now)
}

// BankValueDates is the evidenced bank value date of a transfer's settlement: since TR-05c3 the store's leg evidence,
// both legs on the same bank value date (BNK-07's status date is never one: ZS-FIN-CTO-003 Q18). ok=false holds the
// journal; domain.ErrLegValueDatesDiffer holds it as an accounting exception.
type BankValueDates interface {
	BankValueDate(ctx context.Context, transfer *domain.TreasuryTransfer) (time.Time, bool, error)
}

// WithBankValueDates sets the source of bank value dates cross-entity journals are posted on. Without one, journals are
// held (only one general-ledger-svc already committed is recorded).
func (h *Handler) WithBankValueDates(s BankValueDates) *Handler {
	h.bankValueDates = s
	return h
}
