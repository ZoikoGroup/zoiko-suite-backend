package handler_test

import (
	"context"
	"time"

	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
)

// allowDispatch stands in for the type register and the certified calendar (ZS-FIN-CTO-003 Q1, Q4), so tests written
// about what happens after dispatch can still dispatch. Without a policy nothing is dispatched (r3_containment_test.go).
type allowDispatch struct{}

// testRail is the calendar profile the stand-ins answer with.
var testRail = domain.RailCalendarEvidence{ProfileID: "rail-profile-test", ProfileDigest: "v1:sha256:test"}

func (allowDispatch) CheckDispatch(context.Context, *domain.TreasuryTransfer, *domain.BankAccount, string, time.Time) (domain.RailCalendarEvidence, error) {
	return testRail, nil
}

// eligibleRail stands in for banking-connector-svc's calendar at approval (TR-15b4b): a guaranteed 24/7 rail on UTC
// under testRail. Today and later are eligible (due today when it is the UTC date); an earlier date is refused as past,
// as the real calendar answers (TR-15b4c: the rail's today is checked).
type eligibleRail struct{}

func (eligibleRail) RailEligibility(_ context.Context, _, _, bank, ccy, date string) (*domain.RailEligibility, error) {
	today := time.Now().UTC().Format(time.DateOnly)
	d := &domain.RailEligibility{Eligible: date >= today, BankIdentifier: bank, CurrencyCode: ccy, ExecutionDate: date, LocalDate: today,
		DueToday: date == today, ValueDateGuaranteed: true, ProfileID: testRail.ProfileID, ProfileDigest: testRail.ProfileDigest}
	if !d.Eligible {
		d.Reason = "date_in_past"
	}
	return d, nil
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

// usdFunctional stands in for REF-01 (TR-17b1): every legal entity's functional currency is USD, entity record version
// 7. FX tests ask for EUR exposure, so it is foreign; tr17b1_fx_basis_test.go varies the answer.
type usdFunctional struct{}

func (usdFunctional) FunctionalCurrency(context.Context, string, string) (*domain.EntityFunctionalCurrency, error) {
	return &domain.EntityFunctionalCurrency{Currency: "USD", EntityVersion: 7}, nil
}

// newTestHandler is handler.New with those stand-ins.
func newTestHandler(store handler.Store, authz handler.AuthZClient, clients handler.Clients, tc handler.TransferClients, banking handler.BankingConnector, log *zap.Logger, currency handler.CurrencyClient) *handler.Handler {
	return handler.New(store, authz, clients, tc, banking, log, currency).WithDispatchPolicy(allowDispatch{}).WithBankValueDates(settlementAsValueDate{}).WithRailCalendar(eligibleRail{}).
		WithEntityFunctionalCurrencies(usdFunctional{})
}
