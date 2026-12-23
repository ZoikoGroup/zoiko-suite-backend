package handler_test

import (
	"context"
	"time"

	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
)

// allowDispatch stands in for the type register and certified calendar that do not exist yet (ZS-FIN-CTO-003 Q1, Q4),
// so tests written about what happens after dispatch can still dispatch. Production wires no policy and dispatches
// nothing (r3_containment_test.go).
type allowDispatch struct{}

func (allowDispatch) CheckDispatch(context.Context, *domain.TreasuryTransfer, time.Time) error {
	return nil
}

// settlementAsValueDate stands in for evidenced bank value dates (TR-05c): the settlement time, as TR-16b posted on
// before ZS-FIN-CTO-003 Q18.
type settlementAsValueDate struct{}

func (settlementAsValueDate) BankValueDate(_ context.Context, t *domain.TreasuryTransfer) (time.Time, bool, error) {
	if t.SettledAt == nil {
		return time.Time{}, false, nil
	}
	return *t.SettledAt, true, nil
}

// newTestHandler is handler.New with those two stand-ins.
func newTestHandler(store handler.Store, authz handler.AuthZClient, clients handler.Clients, tc handler.TransferClients, banking handler.BankingConnector, log *zap.Logger, currency handler.CurrencyClient) *handler.Handler {
	return handler.New(store, authz, clients, tc, banking, log, currency).WithDispatchPolicy(allowDispatch{}).WithBankValueDates(settlementAsValueDate{})
}
