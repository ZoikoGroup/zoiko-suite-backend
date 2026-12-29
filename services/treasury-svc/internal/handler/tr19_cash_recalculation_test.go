package handler_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
)

// TR-19 (treasury A35): the event-driven recompute records the new cash
// position in one store call. Since TR-09 its restricted amount is the
// governed restrictions, never a figure carried from an earlier snapshot.

func tr19Handler(s *mockStore, c *mockClients) *handler.Handler {
	return newTestHandler(s, &mockAuthz{allowed: true}, c, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
}

func tr19Seed(s *mockStore) {
	s.bankAccounts["acct-1"] = &domain.BankAccount{BankAccountID: "acct-1", TenantID: "tenant-abc", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: domain.BankAccountActive}
	s.cashBalances["acct-1"] = &domain.CashBalance{BalanceID: "bal-1", BankAccountID: "acct-1", AvailableBalance: "1000", AsOfTimestamp: time.Now().UTC()}
}

func TestTR19_RecomputeDeductsTheGovernedRestrictions(t *testing.T) {
	s := newMockStore()
	tr19Seed(s)
	s.restricted = domain.EntityRestrictions{RestrictedAmount: "500"}
	c := &mockClients{apCommitments: "100", payroll: "50", tax: "25"}
	h := tr19Handler(s, c)
	ctx := context.Background()

	// An operator's published position declared 900 restricted; the
	// governed records say 500.
	operator, err := s.CreateCashPositionSnapshot(ctx, domain.CalculateCashPositionParams{TenantID: "tenant-abc", LegalEntityID: "ent-123", ReportingCurrency: "USD", DeclaredRestrictedAmount: "900"},
		domain.CashPositionCalculation{BankBalance: "1000", AvailableCash: "325"})
	if err != nil {
		t.Fatal(err)
	}
	operator.CreatedAt = time.Now().UTC().Add(-time.Minute)
	if _, err := s.PublishCashPositionSnapshot(ctx, domain.PublishCashPositionParams{TenantID: "tenant-abc", SnapshotID: operator.SnapshotID}); err != nil {
		t.Fatal(err)
	}

	snap, err := h.RecalculateAndPublishCashPosition(ctx, "tenant-abc", "ent-123", "USD", "stmt-1", "system")
	if err != nil {
		t.Fatal(err)
	}
	if snap.RestrictedAmount != "500" || snap.AvailableCash != "325" || snap.Status != domain.CashPositionPublished {
		t.Fatalf("recomputed: restricted %s available %s status %s; want 500, 325, PUBLISHED", snap.RestrictedAmount, snap.AvailableCash, snap.Status)
	}
	if operator.Status != domain.CashPositionSuperseded {
		t.Fatalf("operator's position is %s, want SUPERSEDED", operator.Status)
	}
}

// TR-09: a recompute over an account whose restrictions are unknown is
// recorded but never published.
func TestTR19_RecomputeWithUnknownRestrictionsIsNotPublished(t *testing.T) {
	s := newMockStore()
	tr19Seed(s)
	s.restricted = domain.EntityRestrictions{RestrictedAmount: "0", UnknownAccounts: []string{"acct-1"}}
	h := tr19Handler(s, &mockClients{apCommitments: "0", payroll: "0", tax: "0"})
	snap, err := h.RecalculateAndPublishCashPosition(context.Background(), "tenant-abc", "ent-123", "USD", "stmt-1", "system")
	if err != nil {
		t.Fatal(err)
	}
	if !snap.RestrictionsUnknown || snap.Status != domain.CashPositionCalculated {
		t.Fatalf("recomputed: restrictions_unknown %v status %s; want true, CALCULATED", snap.RestrictionsUnknown, snap.Status)
	}
}

// A source that cannot be read records nothing.
func TestTR19_RecomputeWithAnUnreadableSourceRecordsNothing(t *testing.T) {
	s := newMockStore()
	tr19Seed(s)
	h := tr19Handler(s, &mockClients{apErr: errors.New("accounts-payable-svc down")})
	if _, err := h.RecalculateAndPublishCashPosition(context.Background(), "tenant-abc", "ent-123", "USD", "stmt-1", "system"); err == nil {
		t.Fatal("an unreadable AP source did not fail the recompute")
	}
	if len(s.cashPositions) != 0 {
		t.Fatalf("%d snapshots recorded from an incomplete composition", len(s.cashPositions))
	}
}
