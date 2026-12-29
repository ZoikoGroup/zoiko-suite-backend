package handler_test

// BR-02a: freezing reads the BOOK side (general-ledger postings on the run's
// cash account) and freezes it with the bank side. These tests cover the
// handler's part: which account and date it asks for, as whom, and that every
// way the book side can be missing or untrustworthy fails closed.

import (
	"context"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/bookpop"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
	"zoiko.io/bank-reconciliation-svc/internal/handler"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
)

// stubBook is a book source: it records the query and returns pop or err.
type stubBook struct {
	pop     *domain.BookPopulation
	err     error
	queries []bookpop.Query
}

func (b *stubBook) Fetch(_ context.Context, q bookpop.Query) (*domain.BookPopulation, error) {
	b.queries = append(b.queries, q)
	if b.err != nil {
		return nil, b.err
	}
	if b.pop != nil {
		return b.pop, nil
	}
	return &domain.BookPopulation{CashAccountCode: q.CashAccountCode, Watermark: "w0", Source: "stub"}, nil
}

var _ bookpop.Source = (*stubBook)(nil)

func routerWithBook(s *stubStore, book bookpop.Source) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(s, &stubAuthZ{}, &stubLedger{}, nil, &stubClose{}, zap.NewNop()).WithAccountRegistry(&stubRegistry{})
	if book != nil {
		h = h.WithBookSource(book)
	}
	handler.RegisterRoutes(r, h)
	return r
}

func freeze(r chi.Router) int {
	return doRequest(r, http.MethodPost, "/v1/reconciliation-runs/run-1/freeze", nil, "freezer-1").Code
}

func TestFreeze_ReadsBookSideForResolvedAccountAndDate_AsTheFreezer(t *testing.T) {
	s := newStubStore()
	s.cashAccount = "1000"
	book := &stubBook{pop: &domain.BookPopulation{CashAccountCode: "1000", Watermark: "gl1:n=2", Source: "q",
		Items: []domain.BookItem{{RecordID: "jl-1", JournalID: "j1", Amount: exact.Must("5000"), Currency: "EUR", TransactionDate: "2024-08-15"}}}}
	r := routerWithBook(s, book)

	if code := freeze(r); code != http.StatusCreated {
		t.Fatalf("freeze: %d", code)
	}
	if len(book.queries) != 1 {
		t.Fatalf("book side read %d times, want 1", len(book.queries))
	}
	q := book.queries[0]
	if q.CashAccountCode != "1000" || q.StatementDate != "2024-08-15" || q.LegalEntityID != "e1" ||
		q.PrincipalID != "freezer-1" || q.TenantID != testTenant {
		t.Fatalf("book query %+v: must be the run's cash account, statement date and entity, read as the freezer", q)
	}
	if s.frozenBook != book.pop {
		t.Fatal("the book side read must be the one frozen")
	}
}

// An already-frozen run is an idempotent retry: no ledger read at all.
func TestFreeze_AlreadyFrozen_DoesNotReadTheLedger(t *testing.T) {
	s := newStubStore()
	pop := "pop-1"
	s.runPopulationID = &pop
	book := &stubBook{}
	if code := freeze(routerWithBook(s, book)); code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("freeze: %d", code)
	}
	if len(book.queries) != 0 || s.resolveCalls != 0 {
		t.Fatal("a frozen run must not be re-read from the ledger")
	}
}

func TestFreeze_FailsClosed(t *testing.T) {
	cases := map[string]struct {
		book       bookpop.Source
		resolveErr error
		want       int
	}{
		"no book source configured": {nil, nil, http.StatusServiceUnavailable},
		"ledger unavailable":        {&stubBook{err: domain.ErrBookSourceUnavailable}, nil, http.StatusServiceUnavailable},
		"ledger inconsistent":       {&stubBook{err: domain.ErrBookSourceInconsistent}, nil, http.StatusBadGateway},
		"freezer not allowed":       {&stubBook{err: domain.ErrBookSourceForbidden}, nil, http.StatusForbidden},
		"cash account unknown":      {&stubBook{}, domain.ErrRunCashAccountUnknown, http.StatusUnprocessableEntity},
		"cash accounts disagree":    {&stubBook{}, domain.ErrCashAccountConflict, http.StatusConflict},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := newStubStore()
			s.resolveErr = c.resolveErr
			if code := freeze(routerWithBook(s, c.book)); code != c.want {
				t.Fatalf("got %d, want %d", code, c.want)
			}
			if s.freezeCalls != 0 {
				t.Fatal("nothing may be frozen without a trustworthy book side")
			}
		})
	}
}

// The store's own re-check (inside its transaction) surfaces as a conflict.
func TestFreeze_StoreRecheckConflict_Returns409(t *testing.T) {
	s := newStubStore()
	s.freezeErr = domain.ErrCashAccountConflict
	if code := freeze(routerWithBook(s, &stubBook{})); code != http.StatusConflict {
		t.Fatalf("got %d, want 409", code)
	}
}

func TestStartRun_CashAccountValidated(t *testing.T) {
	r := routerWithBook(newStubStore(), &stubBook{})
	for _, bad := range []string{"   ", string(make([]byte, 65))} {
		rec := doRequest(r, http.MethodPost, "/v1/reconciliation-runs/", domain.StartRunRequest{
			TenantID: testTenant, LegalEntityID: "e1", BankAccountID: "b1", StatementDate: "2024-08-15",
			CorrelationID: "c1", GLCashAccountCode: bad,
		}, "creator-1")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("gl_cash_account_code %q: got %d, want 400", bad, rec.Code)
		}
	}
}

func TestCertify_OneSidedPopulation_Returns409(t *testing.T) {
	s := newStubStore()
	s.certifyRunErr = domain.ErrBookPopulationRequired
	pop := "pop-1"
	s.runPopulationID = &pop
	rec := doRequest(routerWithBook(s, &stubBook{}), http.MethodPost, "/v1/reconciliation-runs/run-1/certify", nil, "certifier-1")
	if rec.Code != http.StatusConflict {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
}
