package handler_test

// Tracker TR-05b2 (CTO directive ZS-FIN-CTO-003 Q12; SPEC_DEVIATIONS B50): a settled cross-entity transfer's journal
// carries its lineage when treasury's workload posts it, and a workload failure holds the transfer where it is.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
)

// workloadTransferClients records the lineage each posting carries, under a chosen identity.
type workloadTransferClients struct {
	ledgerCallRecorder
	identity string
	lineages []*domain.PostingLineage
	postErr  error
	pairErr  error
}

func (c *workloadTransferClients) TransferPostingIdentity(string) string { return c.identity }

func (c *workloadTransferClients) PostTreasuryTransferJournal(ctx context.Context, tenantID, principalID, correlationID, legalEntityID string, period domain.PostingPeriod, transferID string, amount domain.Decimal, currency string, lineage *domain.PostingLineage) (string, error) {
	c.lineages = append(c.lineages, lineage)
	if c.postErr != nil {
		return "", c.postErr
	}
	return c.ledgerCallRecorder.PostTreasuryTransferJournal(ctx, tenantID, principalID, correlationID, legalEntityID, period, transferID, amount, currency, lineage)
}

func (c *workloadTransferClients) PairTreasuryTransferIntercompany(ctx context.Context, tenantID, principalID, correlationID, sourceLegalEntityID, targetLegalEntityID, sourceJournalID string, amount domain.Decimal, currencyCode string) (string, error) {
	if c.pairErr != nil {
		return "", c.pairErr
	}
	return c.ledgerCallRecorder.PairTreasuryTransferIntercompany(ctx, tenantID, principalID, correlationID, sourceLegalEntityID, targetLegalEntityID, sourceJournalID, amount, currencyCode)
}

// legsStub answers the transfer's leg evidence.
type legsStub struct {
	handler.TransferLegStore
	legs  *domain.TransferLegs
	err   error
	reads int
}

func (l *legsStub) TransferLegs(context.Context, string, string) (*domain.TransferLegs, error) {
	l.reads++
	return l.legs, l.err
}

func tr05b2Settled(s *mockStore) *domain.TreasuryTransfer {
	tr := tr05aCrossEntity(s, domain.TransferSubmitted)
	settled := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	tr.SettledAt, tr.PaymentAttemptID, tr.SettlementPaymentID, tr.SubmittedByPrincipalID = &settled, "att-1", "pay-1", "executor-1"
	return tr
}

func tr05b2Router(s *mockStore, tc handler.TransferClients, legs *legsStub) chi.Router {
	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, tc, nil, zap.NewNop(), defaultMockCurrency())
	if legs != nil {
		h.WithTransferLegs(legs)
	}
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	return r
}

func tr05b2Legs() *legsStub {
	return &legsStub{legs: &domain.TransferLegs{TransferID: "t1",
		Debit:  &domain.TransferLeg{Leg: domain.LegDebit, EvidenceReference: "stmt-line-9"},
		Credit: &domain.TransferLeg{Leg: domain.LegCredit, EvidenceReference: "banking-inbound-settlement:in-4"}}}
}

func TestTR05b2_TheWorkloadsJournalCarriesTheTransfersLineage(t *testing.T) {
	s := newMockStore()
	tr05b2Settled(s)
	tc := &workloadTransferClients{identity: domain.CorrectionIdentityWorkload}
	legs := tr05b2Legs()
	r := tr05b2Router(s, tc, legs)
	if rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "ops-2"); rr.Code != http.StatusOK {
		t.Fatalf("execute: %d %s", rr.Code, rr.Body.String())
	}
	if len(tc.lineages) != 1 || tc.lineages[0] == nil || len(tc.pairings) != 1 || s.transfers["t1"].Status != domain.TransferCompleted {
		t.Fatalf("lineages %v pairings %v status %s", tc.lineages, tc.pairings, s.transfers["t1"].Status)
	}
	got := fmt.Sprintf("%v %v", tc.lineages[0].Authorizations, tc.lineages[0].Evidence)
	want := "[{MAKER maker-1} {CHECKER checker-1} {AUTHORIZER authorizer-1} {EXECUTOR executor-1}] " +
		"[{PAYMENT_ATTEMPT att-1} {SETTLED_PAYMENT pay-1} {DEBIT_LEG stmt-line-9} {CREDIT_LEG banking-inbound-settlement:in-4}]"
	if got != want {
		t.Fatalf("lineage\n got %s\nwant %s", got, want)
	}
	// The person who pressed Execute is not in it: the posting carries out what the transfer's people authorized.
	if strings.Contains(got, "ops-2") {
		t.Fatal("the caller was named in the lineage")
	}
}

func TestTR05b2_AForwardingTenantSendsNoLineage(t *testing.T) {
	s := newMockStore()
	tr05b2Settled(s)
	tc := &workloadTransferClients{identity: domain.CorrectionIdentityForwarded}
	legs := tr05b2Legs()
	r := tr05b2Router(s, tc, legs)
	if rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "ops-2"); rr.Code != http.StatusOK {
		t.Fatalf("execute: %d %s", rr.Code, rr.Body.String())
	}
	if len(tc.lineages) != 1 || tc.lineages[0] != nil || legs.reads != 0 {
		t.Fatalf("lineages %v, leg reads %d", tc.lineages, legs.reads)
	}
}

// Without leg evidence configured the lineage still carries the payment's evidence.
func TestTR05b2_WithoutLegEvidenceTheLineageHasThePayments(t *testing.T) {
	s := newMockStore()
	tr05b2Settled(s)
	tc := &workloadTransferClients{identity: domain.CorrectionIdentityWorkload}
	r := tr05b2Router(s, tc, nil)
	if rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "ops-2"); rr.Code != http.StatusOK {
		t.Fatalf("execute: %d %s", rr.Code, rr.Body.String())
	}
	if l := tc.lineages[0]; l == nil || fmt.Sprint(l.Evidence) != "[{PAYMENT_ATTEMPT att-1} {SETTLED_PAYMENT pay-1}]" {
		t.Fatalf("lineage %+v", l)
	}
}

// Nothing is posted on a lineage that cannot be had: the leg evidence unreadable, or a value general-ledger-svc would
// refuse.
func TestTR05b2_NoLineageNoJournal(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(*domain.TreasuryTransfer, *legsStub)
		code  int
		key   string
	}{
		"leg evidence unreadable": {func(_ *domain.TreasuryTransfer, l *legsStub) { l.err = errors.New("connection reset") }, 500, "transfer_operation_failed"},
		"a padded maker":          {func(t *domain.TreasuryTransfer, _ *legsStub) { t.MakerPrincipalID = "maker-1 " }, 422, "transfer_lineage_invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newMockStore()
			tr := tr05b2Settled(s)
			tc := &workloadTransferClients{identity: domain.CorrectionIdentityWorkload}
			legs := tr05b2Legs()
			c.setup(tr, legs)
			r := tr05b2Router(s, tc, legs)
			rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "ops-2")
			if rr.Code != c.code || !strings.Contains(rr.Body.String(), c.key) {
				t.Fatalf("execute: %d %s", rr.Code, rr.Body.String())
			}
			if len(tc.lineages) != 0 || s.transfers["t1"].Status != domain.TransferSubmitted || s.transfers["t1"].SourceJournalID != "" {
				t.Fatalf("posted %v, status %s", tc.lineages, s.transfers["t1"].Status)
			}
		})
	}
}

// A workload failure is answered for what it is, and the transfer stays where it was: its journal held, or posted and
// not yet paired. Nothing is forwarded instead (the clients' own tests).
func TestTR05b2_AWorkloadFailureHoldsTheTransfer(t *testing.T) {
	for name, c := range map[string]struct {
		postErr, pairErr error
		code             int
		key              string
		status           string
	}{
		"envelope refused":      {postErr: fmt.Errorf("%w: not enrolled", domain.ErrWorkloadIdentityRefused), code: 409, key: "workload_identity_refused", status: domain.TransferSubmitted},
		"envelope unavailable":  {postErr: fmt.Errorf("%w: timeout", domain.ErrWorkloadIdentityUnavailable), code: 503, key: "workload_identity_unavailable", status: domain.TransferSubmitted},
		"ledger refused":        {postErr: fmt.Errorf("%w: 403 workload_scope", domain.ErrTransferLedgerRefused), code: 422, key: "ledger_refused", status: domain.TransferSubmitted},
		"pair refused":          {pairErr: fmt.Errorf("%w: 403 workload_scope", domain.ErrTransferIntercompanyRefused), code: 422, key: "intercompany_refused", status: domain.TransferLedgerPosted},
		"pair envelope refused": {pairErr: fmt.Errorf("%w: disabled", domain.ErrWorkloadIdentityRefused), code: 409, key: "workload_identity_refused", status: domain.TransferLedgerPosted},
	} {
		t.Run(name, func(t *testing.T) {
			s := newMockStore()
			tr05b2Settled(s)
			tc := &workloadTransferClients{identity: domain.CorrectionIdentityWorkload, postErr: c.postErr, pairErr: c.pairErr}
			r := tr05b2Router(s, tc, tr05b2Legs())
			rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "ops-2")
			if rr.Code != c.code || !strings.Contains(rr.Body.String(), `"`+c.key+`"`) {
				t.Fatalf("execute: %d %s", rr.Code, rr.Body.String())
			}
			if got := s.transfers["t1"].Status; got != c.status {
				t.Fatalf("status %s, want %s", got, c.status)
			}
		})
	}
}
