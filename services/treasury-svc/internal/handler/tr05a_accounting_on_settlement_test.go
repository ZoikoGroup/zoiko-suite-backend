package handler_test

// T8 containment (ZS-FIN-CTO-002, tracker TR-05a): a cross-entity
// transfer's journal and intercompany pairing are recorded only once
// payment-status-svc (BNK-07) reports its payment settled. BNK-06's
// SUBMITTED is instruction evidence, not execution.

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"zoiko.io/treasury-svc/internal/domain"
)

// ledgerCallRecorder records the accounting calls Execute makes.
type ledgerCallRecorder struct {
	mockTransferClients
	journals      []string // fiscal periods posted
	pairings      []string // journals paired
	payments      int
	journalToGive string
}

func (c *ledgerCallRecorder) SubmitTreasuryPayment(ctx context.Context, tenantID, principalID, correlationID, legalEntityID, transferID, payerAccountRef, payeeRef, fingerprint string, amount domain.Decimal, currency string, executionDate time.Time) (string, error) {
	c.payments++
	return "attempt-1", nil
}

func (c *ledgerCallRecorder) PostTreasuryTransferJournal(ctx context.Context, tenantID, principalID, correlationID, legalEntityID string, period domain.PostingPeriod, transferID string, amount domain.Decimal, currency string, _ *domain.PostingLineage) (string, error) {
	c.journals = append(c.journals, period.Key)
	if c.journalToGive != "" {
		return c.journalToGive, nil
	}
	return "journal-1", nil
}

func (c *ledgerCallRecorder) PairTreasuryTransferIntercompany(ctx context.Context, tenantID, principalID, correlationID, sourceLegalEntityID, targetLegalEntityID, sourceJournalID string, amount domain.Decimal, currencyCode string) (string, error) {
	c.pairings = append(c.pairings, sourceJournalID)
	return "ic-1", nil
}

func tr05aCrossEntity(s *mockStore, status string) *domain.TreasuryTransfer {
	s.bankAccounts["src-1"] = &domain.BankAccount{BankAccountID: "src-1", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.bankAccounts["tgt-2"] = &domain.BankAccount{BankAccountID: "tgt-2", LegalEntityID: "ent-456", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	tr := &domain.TreasuryTransfer{
		TransferID: "t1", TenantID: "tenant-abc", Status: status, IsCrossEntity: true,
		Amount: "100", CurrencyCode: "USD", SourceBankAccountID: "src-1", TargetBankAccountID: "tgt-2",
		MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1", AuthorizerPrincipalID: "authorizer-1",
		ValueDate: time.Now().UTC().Format(time.DateOnly), Purpose: "fund subsidiary", PaymentGeneration: 1,
	}
	s.transfers["t1"] = tr
	return tr
}

func tr05aActions(t *testing.T, h http.Handler) map[string]bool {
	t.Helper()
	rr := doTransferJSONRequest(t, h, http.MethodGet, "/v1/treasury/transfers/t1/available-actions", nil, "viewer-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("available actions: %d %s", rr.Code, rr.Body.String())
	}
	var got map[string]bool
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

// Submitted is not settled: Execute sends the payment and records nothing
// in the ledger, however often it is called, until BNK-07's settlement is
// on file. Then it posts once, in the settlement's month, and pairs.
func TestTR05a_NoJournalUntilThePaymentSettles(t *testing.T) {
	s := newMockStore()
	tr05aCrossEntity(s, domain.TransferAuthorized)
	tc := &ledgerCallRecorder{}
	r := newTransferRouter(s, &mockAuthz{allowed: true}, tc)

	for i := 0; i < 3; i++ {
		rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
		if rr.Code != http.StatusOK {
			t.Fatalf("execute %d: %d %s", i, rr.Code, rr.Body.String())
		}
	}
	if tc.payments != 1 || len(tc.journals) != 0 || len(tc.pairings) != 0 {
		t.Fatalf("before settlement: %d payments, journals %v, pairings %v; want 1 payment and no accounting", tc.payments, tc.journals, tc.pairings)
	}
	if got := s.transfers["t1"]; got.Status != domain.TransferSubmitted || got.SourceJournalID != "" {
		t.Fatalf("before settlement: %+v", got)
	}
	if a := tr05aActions(t, r); !a["awaiting_settlement"] {
		t.Fatalf("available actions must say the transfer awaits settlement: %v", a)
	}

	// Settled at 23:30 UTC on 30 November: the journal belongs to November,
	// whatever day Execute runs.
	settled := time.Date(2026, 11, 30, 23, 30, 0, 0, time.UTC)
	s.transfers["t1"].SettledAt = &settled
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-2")
	if rr.Code != http.StatusOK {
		t.Fatalf("execute after settlement: %d %s", rr.Code, rr.Body.String())
	}
	if len(tc.journals) != 1 || tc.journals[0] != "2026-11" || len(tc.pairings) != 1 || tc.payments != 1 {
		t.Fatalf("after settlement: journals %v pairings %v payments %d; want one 2026-11 journal, one pairing, no new payment", tc.journals, tc.pairings, tc.payments)
	}
	got := s.transfers["t1"]
	if got.Status != domain.TransferCompleted || got.AccountingBasis != domain.AccountingBasisSettlement {
		t.Fatalf("after settlement: status %s basis %q, want COMPLETED on the SETTLEMENT basis", got.Status, got.AccountingBasis)
	}
	if a := tr05aActions(t, r); a["awaiting_settlement"] {
		t.Fatalf("a completed transfer does not await settlement: %v", a)
	}
}

// A journal posted at submission before this rule is not paired until the
// payment settles either; then pairing and completion proceed, with no
// second journal.
func TestTR05a_ALegacyJournalWaitsForSettlementBeforePairing(t *testing.T) {
	s := newMockStore()
	tr := tr05aCrossEntity(s, domain.TransferLedgerPosted)
	tr.SourceJournalID = "journal-legacy"
	tr.AccountingBasis = domain.AccountingBasisSubmission
	tc := &ledgerCallRecorder{}
	r := newTransferRouter(s, &mockAuthz{allowed: true}, tc)

	if rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1"); rr.Code != http.StatusOK {
		t.Fatalf("execute: %d %s", rr.Code, rr.Body.String())
	}
	if len(tc.pairings) != 0 || s.transfers["t1"].Status != domain.TransferLedgerPosted {
		t.Fatalf("an unsettled legacy journal was paired: %v, status %s", tc.pairings, s.transfers["t1"].Status)
	}

	settled := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	s.transfers["t1"].SettledAt = &settled
	if rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1"); rr.Code != http.StatusOK {
		t.Fatalf("execute after settlement: %d %s", rr.Code, rr.Body.String())
	}
	got := s.transfers["t1"]
	if len(tc.journals) != 0 || len(tc.pairings) != 1 || tc.pairings[0] != "journal-legacy" || got.Status != domain.TransferCompleted {
		t.Fatalf("after settlement: journals %v pairings %v status %s", tc.journals, tc.pairings, got.Status)
	}
	if got.AccountingBasis != domain.AccountingBasisSubmission {
		t.Fatalf("the legacy journal must keep its SUBMISSION basis, got %q", got.AccountingBasis)
	}
}

// The execution view reports the settlement, the accounting basis and
// whether the transfer is still waiting for the bank.
func TestTR05a_ExecutionViewShowsTheAccountingBasis(t *testing.T) {
	s := newMockStore()
	tr := tr05aCrossEntity(s, domain.TransferLedgerPosted)
	tr.SourceJournalID = "journal-legacy"
	tr.AccountingBasis = domain.AccountingBasisSubmission
	r := newTransferRouter(s, &mockAuthz{allowed: true}, &ledgerCallRecorder{})
	rr := doTransferJSONRequest(t, r, http.MethodGet, "/v1/treasury/transfers/t1/execution", nil, "viewer-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("execution view: %d %s", rr.Code, rr.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["accounting_basis"] != "SUBMISSION" || got["awaiting_settlement"] != true || got["settled_at"] != nil {
		t.Fatalf("execution view: %v", got)
	}
}
