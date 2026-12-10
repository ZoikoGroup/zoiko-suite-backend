package handler_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/bookpop"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/handler"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
)

type windowStoreStub struct {
	specErr, getErr, freezeErr error
	existing                   *domain.CandidateWindowSummary
	freezes                    int
	lastWindow                 *domain.CandidateWindow
}

func (s *windowStoreStub) CandidateWindowSpec(_ context.Context, _, runID string) (*domain.CandidateWindowSpec, error) {
	if s.specErr != nil {
		return nil, s.specErr
	}
	return &domain.CandidateWindowSpec{RunID: runID, LegalEntityID: "e1", CashAccountCode: "1000", DateFrom: "2026-11-27", DateTo: "2026-11-30", ToleranceDays: 3}, nil
}
func (s *windowStoreStub) GetCandidateWindow(_ context.Context, _, _ string) (*domain.CandidateWindowSummary, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	if s.existing == nil {
		return nil, domain.ErrCandidateWindowNotFrozen
	}
	return s.existing, nil
}
func (s *windowStoreStub) FreezeCandidateWindow(_ context.Context, _, runID, _, _ string, w *domain.CandidateWindow) (*domain.CandidateWindowSummary, bool, error) {
	s.freezes++
	s.lastWindow = w
	if s.freezeErr != nil {
		return nil, false, s.freezeErr
	}
	return &domain.CandidateWindowSummary{RunID: runID, WindowHash: "h"}, true, nil
}

// windowBook is a book source that can read windows.
type windowBook struct {
	stubBook
	err   error
	calls int
	last  bookpop.WindowQuery
}

func (b *windowBook) FetchWindow(_ context.Context, q bookpop.WindowQuery) (*domain.CandidateWindow, error) {
	b.calls++
	b.last = q
	if b.err != nil {
		return nil, b.err
	}
	return &domain.CandidateWindow{CashAccountCode: q.CashAccountCode, DateFrom: q.DateFrom, DateTo: q.DateTo}, nil
}

func windowRouter(a handler.AuthZClient, ws handler.CandidateWindowStore, book bookpop.Source) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(newStubStore(), a, &stubLedger{}, nil, &stubClose{}, zap.NewNop()).WithBookSource(book)
	if ws != nil {
		h.WithCandidateWindows(ws)
	}
	handler.RegisterRoutes(r, h)
	return r
}

const freezeWindowPath = "/v1/reconciliation-runs/run-1/freeze-candidate-window"
const getWindowPath = "/v1/reconciliation-runs/run-1/candidate-window"

func TestWindowRoutes_OffUnlessEnabled(t *testing.T) {
	r := windowRouter(&stubAuthZ{}, nil, &windowBook{})
	if rr := doRequest(r, http.MethodPost, freezeWindowPath, nil, "p1"); rr.Code != http.StatusNotFound {
		t.Fatalf("freeze: %d", rr.Code)
	}
	if rr := doRequest(r, http.MethodGet, getWindowPath, nil, "p1"); rr.Code != http.StatusNotFound {
		t.Fatalf("get: %d", rr.Code)
	}
}

func TestFreezeWindow_ReadsTheLedgerForExactlyTheSpecAndStoresIt(t *testing.T) {
	ws, bk := &windowStoreStub{}, &windowBook{}
	r := windowRouter(&stubAuthZ{}, ws, bk)
	rr := doRequest(r, http.MethodPost, freezeWindowPath, nil, "p1")
	if rr.Code != http.StatusCreated {
		t.Fatalf("got %d %s", rr.Code, rr.Body.String())
	}
	if bk.calls != 1 || bk.last.DateFrom != "2026-11-27" || bk.last.DateTo != "2026-11-30" || bk.last.CashAccountCode != "1000" || bk.last.PrincipalID != "p1" {
		t.Fatalf("%+v", bk.last)
	}
	if ws.freezes != 1 || ws.lastWindow == nil {
		t.Fatal("the answer must be stored")
	}
}

func TestFreezeWindow_AlreadyFrozenReadsNothing(t *testing.T) {
	ws, bk := &windowStoreStub{existing: &domain.CandidateWindowSummary{RunID: "run-1", WindowHash: "h"}}, &windowBook{}
	r := windowRouter(&stubAuthZ{}, ws, bk)
	if rr := doRequest(r, http.MethodPost, freezeWindowPath, nil, "p1"); rr.Code != http.StatusOK {
		t.Fatalf("got %d", rr.Code)
	}
	if bk.calls != 0 || ws.freezes != 0 {
		t.Fatalf("a repeat must not touch the ledger or the evidence: %d %d", bk.calls, ws.freezes)
	}
}

func TestFreezeWindow_FailsClosed(t *testing.T) {
	cases := []struct {
		name string
		ws   *windowStoreStub
		bk   bookpop.Source
		az   handler.AuthZClient
		want int
	}{
		{"no tolerance", &windowStoreStub{specErr: domain.ErrCandidateWindowNotNeeded}, &windowBook{}, &stubAuthZ{}, http.StatusConflict},
		{"not frozen", &windowStoreStub{specErr: domain.ErrRunPopulationNotFrozen}, &windowBook{}, &stubAuthZ{}, http.StatusConflict},
		{"not pinned", &windowStoreStub{specErr: domain.ErrRunMatchingRulesNotPinned}, &windowBook{}, &stubAuthZ{}, http.StatusNotFound},
		{"source cannot read a window", &windowStoreStub{}, &stubBook{}, &stubAuthZ{}, http.StatusServiceUnavailable},
		{"ledger unavailable", &windowStoreStub{}, &windowBook{err: domain.ErrBookSourceUnavailable}, &stubAuthZ{}, http.StatusServiceUnavailable},
		{"ledger inconsistent", &windowStoreStub{}, &windowBook{err: domain.ErrBookSourceInconsistent}, &stubAuthZ{}, http.StatusBadGateway},
		{"store refuses the answer", &windowStoreStub{freezeErr: domain.ErrBookSourceInconsistent}, &windowBook{}, &stubAuthZ{}, http.StatusBadGateway},
		{"not authorised", &windowStoreStub{}, &windowBook{}, &stubAuthZ{err: errors.New("denied")}, 0},
	}
	for _, c := range cases {
		r := windowRouter(c.az, c.ws, c.bk)
		rr := doRequest(r, http.MethodPost, freezeWindowPath, nil, "p1")
		if c.want == 0 {
			if rr.Code == http.StatusOK || rr.Code == http.StatusCreated || c.ws.freezes != 0 {
				t.Errorf("%s: %d", c.name, rr.Code)
			}
			continue
		}
		if rr.Code != c.want {
			t.Errorf("%s: got %d want %d (%s)", c.name, rr.Code, c.want, rr.Body.String())
		}
	}
}

func TestGetWindow(t *testing.T) {
	r := windowRouter(&stubAuthZ{}, &windowStoreStub{}, &windowBook{})
	if rr := doRequest(r, http.MethodGet, getWindowPath, nil, "p1"); rr.Code != http.StatusNotFound {
		t.Fatalf("not frozen: %d", rr.Code)
	}
	r = windowRouter(&stubAuthZ{}, &windowStoreStub{existing: &domain.CandidateWindowSummary{RunID: "run-1"}}, &windowBook{})
	if rr := doRequest(r, http.MethodGet, getWindowPath, nil, "p1"); rr.Code != http.StatusOK {
		t.Fatalf("frozen: %d", rr.Code)
	}
}
