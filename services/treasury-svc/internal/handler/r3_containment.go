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
// route and a certified calendar confirms the cut-off and value date (ZS-FIN-CTO-003 Q1, Q4). None exists yet (TR-15b,
// banking-connector-svc's calendar); without one, nothing is dispatched.
type DispatchPolicy interface {
	CheckDispatch(ctx context.Context, transfer *domain.TreasuryTransfer, now time.Time) error
}

// WithDispatchPolicy sets the policy dispatch is checked against. Production sets none until the type register and the
// certified calendar exist and their owners enable them.
func (h *Handler) WithDispatchPolicy(p DispatchPolicy) *Handler {
	h.dispatch = p
	return h
}

// checkDispatch is the containment gate before a payment leaves: a future value date first (Q3), then the policy; with
// no policy, the transfer is untyped and the calendar unverified.
func (h *Handler) checkDispatch(ctx context.Context, transfer *domain.TreasuryTransfer, now time.Time) error {
	if domain.ValueDateNotReached(transfer.ValueDate, now) {
		return fmt.Errorf("%w: value date %s", domain.ErrValueDateNotReached, transfer.ValueDate)
	}
	if h.dispatch == nil {
		return fmt.Errorf("%w; %w", domain.ErrTransferTypeRequired, domain.ErrDispatchCutoffUnverified)
	}
	return h.dispatch.CheckDispatch(ctx, transfer, now)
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
