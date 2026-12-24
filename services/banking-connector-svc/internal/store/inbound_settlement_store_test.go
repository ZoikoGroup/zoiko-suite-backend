//go:build integration

package store_test

// D5: inbound settlement confirmation against Postgres, as the real NOSUPERUSER NOBYPASSRLS application role.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/banking-connector-svc/internal/domain"
	"zoiko.io/banking-connector-svc/internal/exact"
	"zoiko.io/banking-connector-svc/internal/middleware"
	"zoiko.io/banking-connector-svc/internal/store"
)

type settleFx struct {
	t      *testing.T
	admin  *pgxpool.Pool
	s      *store.PgStore
	tenant string
	ctx    context.Context
	conn   string
	n      int
}

func newSettleFx(t *testing.T, tenant string) *settleFx {
	admin := openAdminPool(t)
	s := store.NewPgStore(appRolePool(t, admin), store.WithEventRegion("uk"))
	ctx := middleware.WithTenant(context.Background(), tenant)
	f := &settleFx{t: t, admin: admin, s: s, tenant: tenant, ctx: ctx, conn: seedConnection(t, ctx, s, tenant)}
	if _, err := s.CreateTransactionMapping(ctx, domain.CreateTransactionMappingParams{TenantID: tenant, BankCode: "CR", Category: "CREDIT", ActorPrincipalID: "ops"}); err != nil {
		t.Fatal(err)
	}
	return f
}

// credit ingests one line (amount, raw reference), validates and accepts its statement when accept is true, and normalizes it.
func (f *settleFx) credit(amount, rawRef string, accept bool) string {
	f.t.Helper()
	return f.creditDated(amount, rawRef, accept, nil)
}

// creditDated is credit with the bank's value date on the line (nil: the bank gave none; TR-05c1).
func (f *settleFx) creditDated(amount, rawRef string, accept bool, valueDate *string) string {
	f.t.Helper()
	f.n++
	when := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	res, err := f.s.IngestStatement(f.ctx, f.tenant, domain.IngestStatementLinesRequest{
		ConnectionID: f.conn, StatementFormat: domain.FormatBAI2, StatementDate: when, ContentHash: "h-" + f.tenant + "-" + string(rune('a'+f.n)),
		OpeningBalance: exact.Must("0"), ClosingBalance: exact.Must(amount),
		Lines: []domain.StatementLineIn{{PostedDate: when, Amount: exact.Must(amount), Currency: "USD", RawReference: rawRef, BankCode: "CR", ValueDate: valueDate}},
	}, "auditor-1", "")
	if err != nil {
		f.t.Fatal(err)
	}
	if accept {
		if err := f.s.ValidateStatement(f.ctx, f.tenant, res.Statement.StatementID, "actor", "c", usd); err != nil {
			f.t.Fatal(err)
		}
		if err := f.s.AcceptStatement(f.ctx, f.tenant, res.Statement.StatementID, "actor", "c"); err != nil {
			f.t.Fatal(err)
		}
	}
	norm, err := f.s.NormalizeTransaction(f.ctx, domain.NormalizeTransactionParams{TenantID: f.tenant, StatementLineID: res.Lines[0].LineID, Counterparty: "Payer", ActorPrincipalID: "ops"})
	if err != nil || norm.Transaction == nil {
		f.t.Fatalf("normalize: %v %+v", err, norm)
	}
	return norm.Transaction.TransactionID
}

func (f *settleFx) confirm(txn, class, ref string) (*domain.InboundSettlement, bool, error) {
	return f.s.ConfirmInboundSettlement(f.ctx, domain.ConfirmInboundSettlementParams{TenantID: f.tenant, TransactionID: txn, Classification: class,
		CustomerReference: ref, ProviderAlias: "prov-1", Reason: "verified against the accepted statement", ActorPrincipalID: "treasury-1", CorrelationID: "corr-1"})
}

func (f *settleFx) events(aggregate, suffix string) int {
	f.t.Helper()
	n := 0
	for _, e := range outboxEventsFor(f.t, f.ctx, f.admin, f.tenant, aggregate) {
		if len(e.eventType) >= len(suffix) && e.eventType[len(e.eventType)-len(suffix):] == suffix {
			n++
		}
	}
	return n
}

func TestInboundSettlement_ConfirmsOnceAndAnnouncesOnce(t *testing.T) {
	f := newSettleFx(t, "tenant-d5-a")
	txn := f.credit("250.50", "INV-77", true)
	s, created, err := f.confirm(txn, domain.ClassCustomerReceipt, "INV-77")
	if err != nil || !created {
		t.Fatalf("%v %v", created, err)
	}
	if s.Status != domain.SettlementConfirmed || !s.Identified || s.Amount.String() != "250.5" && s.Amount.String() != "250.50" || s.Currency != "USD" ||
		s.ValueDate != "2026-11-30" || s.LegalEntityID != "le-x" || s.BankAccountID != "acct-x" || s.SettlementKey == "" {
		t.Fatalf("%+v", s)
	}
	if n := f.events(s.SettlementID, "inbound-settlement.confirmed"); n != 1 {
		t.Fatalf("one confirmed event, got %d", n)
	}
	// A retry returns the same record and announces nothing more.
	again, created, err := f.confirm(txn, domain.ClassCustomerReceipt, "INV-77")
	if err != nil || created || again.SettlementID != s.SettlementID {
		t.Fatalf("%v %v %+v", created, err, again)
	}
	if n := f.events(s.SettlementID, "inbound-settlement.confirmed"); n != 1 {
		t.Fatalf("a retry must not announce again, got %d", n)
	}
	// Another classification or reference for the same transaction is a conflict, never a second settlement.
	if _, _, err := f.confirm(txn, domain.ClassTransfer, "INV-77"); !errors.Is(err, domain.ErrSettlementConflict) {
		t.Fatalf("%v", err)
	}
	if _, _, err := f.confirm(txn, domain.ClassCustomerReceipt, "OTHER"); !errors.Is(err, domain.ErrSettlementConflict) {
		t.Fatalf("%v", err)
	}
}

func TestInboundSettlement_UnidentifiedAndNonReceiptClassifications(t *testing.T) {
	f := newSettleFx(t, "tenant-d5-b")
	un, _, err := f.confirm(f.credit("10", "", true), domain.ClassCustomerReceipt, "  ")
	if err != nil || un.Status != domain.SettlementUnidentified || un.Identified || un.CustomerReference != "" {
		t.Fatalf("a customer receipt with no reference is unidentified, never a fictitious customer: %v %+v", err, un)
	}
	tr, _, err := f.confirm(f.credit("20", "TRF-1", true), domain.ClassTransfer, "")
	if err != nil || tr.Status != domain.SettlementConfirmed || tr.Classification != domain.ClassTransfer {
		t.Fatalf("%v %+v", err, tr)
	}
	// The event carries the classification so each consumer acts only on its own; both are announced.
	if f.events(un.SettlementID, "inbound-settlement.confirmed") != 1 || f.events(tr.SettlementID, "inbound-settlement.confirmed") != 1 {
		t.Fatal("each confirmed settlement is announced once")
	}
	// DUPLICATE is never a caller's classification.
	for _, bad := range []string{domain.ClassDuplicate, "", "RECEIPT", "customer_receipt"} {
		if _, _, err := f.confirm(f.credit("30", "", true), bad, ""); !errors.Is(err, domain.ErrSettlementClassification) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
}

func TestInboundSettlement_OnlyFinalCreditsConfirm(t *testing.T) {
	f := newSettleFx(t, "tenant-d5-c")
	// A statement not accepted is not final.
	if _, _, err := f.confirm(f.credit("5", "R1", false), domain.ClassCustomerReceipt, "R1"); !errors.Is(err, domain.ErrSettlementNotFinal) {
		t.Fatalf("%v", err)
	}
	// A superseded canonical transaction is not final.
	old := f.credit("6", "R2", true)
	if _, err := f.s.ReNormalizeTransaction(f.ctx, domain.ReNormalizeTransactionParams{TenantID: f.tenant, PriorTransactionID: old, Category: "CREDIT2", Counterparty: "P", ActorPrincipalID: "ops"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.confirm(old, domain.ClassCustomerReceipt, "R2"); !errors.Is(err, domain.ErrSettlementNotFinal) {
		t.Fatalf("%v", err)
	}
	// A debit is not an inbound settlement.
	if _, _, err := f.confirm(f.credit("-7", "R3", true), domain.ClassCustomerReceipt, "R3"); !errors.Is(err, domain.ErrSettlementNotACredit) {
		t.Fatalf("%v", err)
	}
	// An unknown transaction, and another tenant's, do not exist.
	if _, _, err := f.confirm("no-such-txn", domain.ClassCustomerReceipt, "x"); !errors.Is(err, domain.ErrTransactionNotFound) {
		t.Fatalf("%v", err)
	}
	if n := f.count(`SELECT COUNT(*) FROM bank_inbound_settlements WHERE tenant_id = $1`, f.tenant); n != 0 {
		t.Fatalf("nothing may be recorded: %d", n)
	}
}

func (f *settleFx) count(sql string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.admin.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func TestInboundSettlement_TheSameBankEventConfirmsOnce(t *testing.T) {
	f := newSettleFx(t, "tenant-d5-d")
	// Two statements (a re-sent overlapping file) carry the same credit: same account, amount, value date and bank reference.
	first := f.credit("100", "BANKREF-9", true)
	second := f.credit("100", " bankref-9 ", true)
	a, created, err := f.confirm(first, domain.ClassCustomerReceipt, "BANKREF-9")
	if err != nil || !created || a.Status != domain.SettlementConfirmed {
		t.Fatalf("%v %v %+v", created, err, a)
	}
	b, created, err := f.confirm(second, domain.ClassCustomerReceipt, "BANKREF-9")
	if err != nil || !created {
		t.Fatalf("%v %v", created, err)
	}
	if b.Status != domain.SettlementDuplicate || b.Classification != domain.ClassDuplicate || b.DuplicateOf != a.SettlementID || b.SettlementKey != a.SettlementKey {
		t.Fatalf("recorded beside the original as a duplicate: %+v", b)
	}
	if f.events(b.SettlementID, "inbound-settlement.confirmed") != 0 {
		t.Fatal("a duplicate announces nothing")
	}
	// A duplicate is not a settlement: it cannot be reversed.
	if _, _, err := f.s.ReverseInboundSettlement(f.ctx, domain.ReverseInboundSettlementParams{TenantID: f.tenant, SettlementID: b.SettlementID,
		Reason: "r", EvidenceReference: "e", ActorPrincipalID: "other"}); !errors.Is(err, domain.ErrSettlementNotReversible) {
		t.Fatalf("%v", err)
	}
	// Same reference, different amount; and no reference at all: not duplicates.
	if c, _, err := f.confirm(f.credit("101", "BANKREF-9", true), domain.ClassCustomerReceipt, "BANKREF-9"); err != nil || c.Status != domain.SettlementConfirmed {
		t.Fatalf("%v %+v", err, c)
	}
	n1, n2 := f.credit("55", "", true), f.credit("55", "", true)
	x, _, err1 := f.confirm(n1, domain.ClassCustomerReceipt, "")
	y, _, err2 := f.confirm(n2, domain.ClassCustomerReceipt, "")
	if err1 != nil || err2 != nil || x.Status == domain.SettlementDuplicate || y.Status == domain.SettlementDuplicate {
		t.Fatalf("equal credits with no bank reference are not evidently one event: %v %v", err1, err2)
	}
}

func TestInboundSettlement_ConcurrentConfirmationOfOneEventRecordsOneSettlement(t *testing.T) {
	f := newSettleFx(t, "tenant-d5-e")
	txns := []string{f.credit("42", "RACE-1", true), f.credit("42", "RACE-1", true), f.credit("42", "RACE-1", true)}
	var wg sync.WaitGroup
	res := make([]*domain.InboundSettlement, len(txns))
	errs := make([]error, len(txns))
	for i, tx := range txns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res[i], _, errs[i] = f.confirm(tx, domain.ClassCustomerReceipt, "RACE-1")
		}()
	}
	wg.Wait()
	confirmed := 0
	for i := range txns {
		if errs[i] != nil {
			t.Fatalf("%d: %v", i, errs[i])
		}
		if res[i].Status == domain.SettlementConfirmed {
			confirmed++
		}
	}
	if confirmed != 1 {
		t.Fatalf("exactly one settlement may be confirmed for one bank event, got %d", confirmed)
	}
	if n := f.count(`SELECT COUNT(*) FROM eventing_outbox WHERE tenant_id = $1 AND event_type LIKE '%inbound-settlement.confirmed'`, f.tenant); n != 1 {
		t.Fatalf("one announcement, got %d", n)
	}
}

func TestInboundSettlement_ReversalIsALinkedCompensatingRecord(t *testing.T) {
	f := newSettleFx(t, "tenant-d5-f")
	s, _, err := f.confirm(f.credit("80", "REV-1", true), domain.ClassCustomerReceipt, "REV-1")
	if err != nil {
		t.Fatal(err)
	}
	rev := domain.ReverseInboundSettlementParams{TenantID: f.tenant, SettlementID: s.SettlementID, Reason: "returned by the payer's bank",
		EvidenceReference: "bank-return-77", ActorPrincipalID: "treasury-2", CorrelationID: "c"}
	self := rev
	self.ActorPrincipalID = "treasury-1" // the confirmer
	if _, _, err := f.s.ReverseInboundSettlement(f.ctx, self); !errors.Is(err, domain.ErrSettlementSelfReversal) {
		t.Fatalf("%v", err)
	}
	for name, mut := range map[string]func(*domain.ReverseInboundSettlementParams){
		"no reason":   func(p *domain.ReverseInboundSettlementParams) { p.Reason = " " },
		"no evidence": func(p *domain.ReverseInboundSettlementParams) { p.EvidenceReference = "" },
	} {
		p := rev
		mut(&p)
		if _, _, err := f.s.ReverseInboundSettlement(f.ctx, p); !errors.Is(err, domain.ErrSettlementInvalid) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	r, created, err := f.s.ReverseInboundSettlement(f.ctx, rev)
	if err != nil || !created || r.SettlementID != s.SettlementID {
		t.Fatalf("%v %v %+v", created, err, r)
	}
	if f.events(s.SettlementID, "inbound-settlement.reversed") != 1 {
		t.Fatal("the reversal is announced once")
	}
	again, created, err := f.s.ReverseInboundSettlement(f.ctx, rev)
	if err != nil || created || again.ReversalID != r.ReversalID || f.events(s.SettlementID, "inbound-settlement.reversed") != 1 {
		t.Fatalf("a retry returns the same reversal and announces nothing: %v %v", created, err)
	}
	got, err := f.s.GetInboundSettlement(f.ctx, f.tenant, s.SettlementID)
	if err != nil || got.Reversal == nil || got.Reversal.ReversalID != r.ReversalID || got.Status != domain.SettlementConfirmed {
		t.Fatalf("the settlement is never edited; the reversal sits beside it: %v %+v", err, got)
	}
	if _, _, err := f.s.ReverseInboundSettlement(f.ctx, domain.ReverseInboundSettlementParams{TenantID: f.tenant, SettlementID: "nope", Reason: "r", EvidenceReference: "e", ActorPrincipalID: "x"}); !errors.Is(err, domain.ErrSettlementNotFound) {
		t.Fatalf("%v", err)
	}
}

func TestInboundSettlement_EvidenceIsAppendOnlyAndTenantIsolated(t *testing.T) {
	f := newSettleFx(t, "tenant-d5-g")
	s, _, err := f.confirm(f.credit("9", "ISO-1", true), domain.ClassCustomerReceipt, "ISO-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{`UPDATE bank_inbound_settlements SET reason = 'x'`, `DELETE FROM bank_inbound_settlements`} {
		if _, err := f.admin.Exec(context.Background(), sql); err == nil {
			t.Fatalf("%s must be refused", sql)
		}
	}
	// Another tenant sees nothing and confirms nothing.
	other := middleware.WithTenant(context.Background(), "tenant-d5-other")
	if _, err := f.s.GetInboundSettlement(other, "tenant-d5-other", s.SettlementID); !errors.Is(err, domain.ErrSettlementNotFound) {
		t.Fatalf("%v", err)
	}
	if _, _, err := f.s.ConfirmInboundSettlement(other, domain.ConfirmInboundSettlementParams{TenantID: "tenant-d5-other", TransactionID: s.TransactionID,
		Classification: domain.ClassCustomerReceipt, Reason: "r", ActorPrincipalID: "x"}); !errors.Is(err, domain.ErrTransactionNotFound) {
		t.Fatalf("%v", err)
	}
}
