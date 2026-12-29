package handler_test

// BR-11b: with BANK_SIDE_SOURCE=bnk03 the BANK side of a freeze is BNK-03's
// accepted statement, read from banking-connector-svc. These tests cover the
// handler's part: what it asks BNK-03 for and as whom, that the run must name
// its cash account, that each statement problem gets its own status and
// nothing is frozen, that legacy mode never touches BNK-03, and that the
// register's ingest route is retired in bnk03 mode.

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/bankpop"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
	"zoiko.io/bank-reconciliation-svc/internal/handler"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
)

// stubBank is a bank source: it records the query and returns pop or err.
type stubBank struct {
	pop     *domain.BankPopulation
	err     error
	queries []bankpop.Query
}

func (b *stubBank) Fetch(_ context.Context, q bankpop.Query) (*domain.BankPopulation, error) {
	b.queries = append(b.queries, q)
	if b.err != nil {
		return nil, b.err
	}
	if b.pop != nil {
		return b.pop, nil
	}
	return &domain.BankPopulation{StatementID: "11111111-1111-1111-1111-111111111111", Watermark: "statements=w;lines=w", Source: "stub"}, nil
}

var _ bankpop.Source = (*stubBank)(nil)

func routerWithBankSide(s *stubStore, book *stubBook, mode string, bank bankpop.Source) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(s, &stubAuthZ{}, &stubLedger{}, nil, &stubClose{}, zap.NewNop()).
		WithAccountRegistry(&stubRegistry{}).
		WithBookSource(book).
		WithBookBalanceSource(&stubBalance{}).
		WithBankSide(mode, bank)
	handler.RegisterRoutes(r, h)
	return r
}

// bnk03Store is a stub whose run names its cash account and bank account, as
// every run frozen in bnk03 mode must.
func bnk03Store() *stubStore {
	s := newStubStore()
	acct := "1000"
	s.runCashAccount = &acct
	s.runBankAccount = "acct-1"
	return s
}

func TestFreezeBNK03_ReadsTheRunsStatementAsTheFreezer_AndFreezesBothSides(t *testing.T) {
	s := bnk03Store()
	book := &stubBook{}
	bank := &stubBank{pop: &domain.BankPopulation{StatementID: "11111111-1111-1111-1111-111111111111", Watermark: "statements=a;lines=b", Source: "q",
		Lines: []domain.BankLine{{LineID: "22222222-2222-2222-2222-222222222222", Amount: exact.Must("12.5"), Currency: "EUR", PostedDate: "2024-08-15"}}}}

	if code := freeze(routerWithBankSide(s, book, domain.BankSourceBNK03, bank)); code != http.StatusCreated {
		t.Fatalf("freeze: %d", code)
	}
	if len(bank.queries) != 1 {
		t.Fatalf("bank side read %d times, want 1", len(bank.queries))
	}
	q := bank.queries[0]
	if q.TenantID != testTenant || q.PrincipalID != "freezer-1" || q.LegalEntityID != "e1" ||
		q.BankAccountID != "acct-1" || q.StatementDate != "2024-08-15" {
		t.Fatalf("bank query %+v: must be the run's entity, account and statement date, read as the freezer", q)
	}
	if s.frozenBank != bank.pop {
		t.Fatal("the bank side read must be the one frozen")
	}
	// The book side is read on the run's own cash account; the register is
	// never consulted to derive it (there are no register lines in bnk03 mode).
	if len(book.queries) != 1 || book.queries[0].CashAccountCode != "1000" {
		t.Fatalf("book queries %+v: want one read on the run's cash account", book.queries)
	}
	if s.resolveCalls != 0 {
		t.Fatal("bnk03 mode must not derive the cash account from the register")
	}
}

// Without gl_cash_account_code a bnk03 run cannot say which GL account its
// book side is: 422, and neither side is read.
func TestFreezeBNK03_RunWithoutCashAccount_Returns422(t *testing.T) {
	for name, acct := range map[string]*string{"nil": nil, "empty": new(string)} {
		t.Run(name, func(t *testing.T) {
			s := bnk03Store()
			s.runCashAccount = acct
			book, bank := &stubBook{}, &stubBank{}
			if code := freeze(routerWithBankSide(s, book, domain.BankSourceBNK03, bank)); code != http.StatusUnprocessableEntity {
				t.Fatalf("got %d, want 422", code)
			}
			if len(bank.queries)+len(book.queries)+s.freezeCalls+s.resolveCalls != 0 {
				t.Fatal("nothing may be read or frozen for a run without a cash account")
			}
		})
	}
}

func TestFreezeBNK03_NoBankSourceConfigured_Returns503(t *testing.T) {
	s := bnk03Store()
	if code := freeze(routerWithBankSide(s, &stubBook{}, domain.BankSourceBNK03, nil)); code != http.StatusServiceUnavailable {
		t.Fatalf("got %d, want 503", code)
	}
	if s.freezeCalls != 0 {
		t.Fatal("nothing may be frozen without a bank source")
	}
}

// Every way BNK-03 can refuse or be untrustworthy fails closed with its own
// status, and nothing is frozen (the bank side is read before the book side,
// so the ledger is not read either).
func TestFreezeBNK03_StatementProblems_FailClosed(t *testing.T) {
	cases := map[string]struct {
		err  error
		want int
		code string
	}{
		"no statement for the day":        {domain.ErrStatementMissing, http.StatusUnprocessableEntity, "statement_missing"},
		"statement still being validated": {domain.ErrStatementNotAccepted, http.StatusConflict, "statement_not_accepted"},
		"two accepted statements":         {domain.ErrStatementAmbiguous, http.StatusConflict, "statement_ambiguous"},
		"freezer may not read BNK-03":     {domain.ErrBankSourceForbidden, http.StatusForbidden, "bank_source_forbidden"},
		"BNK-03 inconsistent":             {domain.ErrBankSourceInconsistent, http.StatusBadGateway, "bank_source_inconsistent"},
		"BNK-03 unavailable":              {domain.ErrBankSourceUnavailable, http.StatusServiceUnavailable, "bank_source_unavailable"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := bnk03Store()
			book := &stubBook{}
			rec := doRequest(routerWithBankSide(s, book, domain.BankSourceBNK03, &stubBank{err: c.err}),
				http.MethodPost, "/v1/reconciliation-runs/run-1/freeze", nil, "freezer-1")
			if rec.Code != c.want {
				t.Fatalf("got %d, want %d: %s", rec.Code, c.want, rec.Body.String())
			}
			var body struct {
				Error string `json:"error"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if body.Error != c.code {
				t.Fatalf("body %s: want code %q", rec.Body.String(), c.code)
			}
			if s.freezeCalls != 0 || len(book.queries) != 0 {
				t.Fatal("nothing may be frozen (or the ledger read) without a trustworthy bank side")
			}
		})
	}
}

// The store's projection check (a line BNK-03 now reports differently from
// the one already projected) surfaces as a conflict.
func TestFreezeBNK03_ProjectionConflict_Returns409(t *testing.T) {
	s := bnk03Store()
	s.freezeErr = domain.ErrBankProjectionConflict
	if code := freeze(routerWithBankSide(s, &stubBook{}, domain.BankSourceBNK03, &stubBank{})); code != http.StatusConflict {
		t.Fatalf("got %d, want 409", code)
	}
}

// An already-frozen run is an idempotent retry in either mode: BNK-03 is not
// read again (a run frozen under legacy before cutover keeps its population).
func TestFreezeBNK03_AlreadyFrozen_DoesNotReadBNK03(t *testing.T) {
	s := bnk03Store()
	pop := "pop-1"
	s.runPopulationID = &pop
	bank := &stubBank{}
	if code := freeze(routerWithBankSide(s, &stubBook{}, domain.BankSourceBNK03, bank)); code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("freeze: %d", code)
	}
	if len(bank.queries) != 0 {
		t.Fatal("a frozen run must not be re-read from BNK-03")
	}
}

// Legacy mode never reads BNK-03, even when a source is wired, and hands the
// store no bank side (the register is the bank side).
func TestFreezeLegacy_NeverReadsBNK03(t *testing.T) {
	s := bnk03Store()
	bank := &stubBank{}
	if code := freeze(routerWithBankSide(s, &stubBook{}, domain.BankSourceLegacy, bank)); code != http.StatusCreated {
		t.Fatalf("freeze: %d", code)
	}
	if len(bank.queries) != 0 || s.frozenBank != nil {
		t.Fatal("legacy mode must not read or freeze a BNK-03 bank side")
	}
	if s.resolveCalls != 1 {
		t.Fatal("legacy mode derives the cash account as before")
	}
}

// In bnk03 mode BNK-03 owns statement lines: the register's ingest route is
// gone (410), before any validation, registry call or write.
func TestCreateStatementLine_BNK03Mode_Returns410(t *testing.T) {
	s := bnk03Store()
	rec := doRequest(routerWithBankSide(s, &stubBook{}, domain.BankSourceBNK03, &stubBank{}),
		http.MethodPost, "/v1/statement-lines/", validCreateReq(), "principal-1")
	if rec.Code != http.StatusGone {
		t.Fatalf("got %d, want 410: %s", rec.Code, rec.Body.String())
	}
	if len(s.lines) != 0 {
		t.Fatal("no register line may be written in bnk03 mode")
	}
	// Legacy mode keeps the route.
	rec = doRequest(routerWithBankSide(newStubStore(), &stubBook{}, domain.BankSourceLegacy, &stubBank{}),
		http.MethodPost, "/v1/statement-lines/", validCreateReq(), "principal-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("legacy: got %d, want 201: %s", rec.Code, rec.Body.String())
	}
}
