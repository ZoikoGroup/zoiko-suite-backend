package handler_test

// Tracker PC-02 (financial-close A6, ACC-14 §17 "close certifier independent from preparers"): a reclose is
// prepared by whoever asked for the reopen, so that person cannot certify it; and a close whose preparers are
// not on record is refused instead of skipping the check.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"zoiko.io/financial-close-svc/internal/domain"
)

// pc02Reopened hard-closes fp-1 (accountant-1 prepares, controller-1 certifies) and reopens it at the request of
// requester, approved by approver. The reperformed controls are in place, so only independence decides a reclose.
func pc02Reopened(t *testing.T, requester, approver string) (*stubStore, *stubClients) {
	t.Helper()
	s := newStubStore()
	newOpenPeriod(s, "fp-1")
	cl := closeClients()
	r := newGatedRouter(s, &stubAuthZ{}, cl)
	doReq(r, http.MethodPost, "/v1/close/periods/fp-1/soft-close", nil, "accountant-1")
	doReq(r, http.MethodPost, "/v1/close/periods/fp-1/close-review", nil, "accountant-1")
	if rr := doReq(r, http.MethodPost, "/v1/close/periods/fp-1/hard-close", nil, "controller-1"); rr.Code != http.StatusOK {
		t.Fatalf("hard close: %d %s", rr.Code, rr.Body.String())
	}
	pc02Reopen(t, s, cl, requester, approver)
	return s, cl
}

func pc02Reopen(t *testing.T, s *stubStore, cl *stubClients, requester, approver string) {
	t.Helper()
	r := newGatedRouter(s, &stubAuthZ{}, cl)
	rrReq := doReq(r, http.MethodPost, "/v1/close/periods/fp-1/reopen-requests",
		domain.RequestReopenRequest{Reason: "misposting found", ReopenUntil: time.Now().UTC().Add(48 * time.Hour)}, requester)
	var req domain.ReopenRequest
	if err := json.Unmarshal(rrReq.Body.Bytes(), &req); err != nil || req.RequestID == "" {
		t.Fatalf("reopen request: %d %s", rrReq.Code, rrReq.Body.String())
	}
	if rr := doReq(r, http.MethodPost, "/v1/close/reopen-requests/"+req.RequestID+"/approve", nil, approver); rr.Code != http.StatusOK {
		t.Fatalf("approve reopen: %d %s", rr.Code, rr.Body.String())
	}
	at := s.periods["fp-1"].ReopenedAt.Add(time.Hour)
	bothMatchedAt(s, at)
	cl.bankRecon = []domain.BankAccountReconStatus{certifiedAt("acct-barclays", "2026-10-30", at)}
}

func pc02Reclose(s *stubStore, cl *stubClients, principal string) (int, string) {
	rr := doReq(newGatedRouter(s, &stubAuthZ{}, cl), http.MethodPost, "/v1/close/periods/fp-1/reclose", nil, principal)
	return rr.Code, rr.Body.String()
}

// The person who asked for the reopen drives the corrections it was for: they cannot certify the reclose.
func TestPC02_RecloseByTheReopenRequesterIsRefused(t *testing.T) {
	s, cl := pc02Reopened(t, "accountant-1", "controller-2")

	code, body := pc02Reclose(s, cl, "accountant-1")
	if code != http.StatusForbidden || !strings.Contains(body, "certifier_not_independent") {
		t.Fatalf("reclose by the reopen requester: want 403 certifier_not_independent, got %d %s", code, body)
	}
	if s.periods["fp-1"].CloseStatus != domain.PeriodAuthorizedReopen {
		t.Fatal("a refused reclose must not move the period")
	}
	// Neither requester nor approver: allowed.
	if code, body := pc02Reclose(s, cl, "controller-3"); code != http.StatusOK || s.periods["fp-1"].CloseStatus != domain.PeriodReclosed {
		t.Fatalf("an independent reclose must succeed: %d %s", code, body)
	}
}

// Only the current reopen's requester is excluded: who asked for an earlier, already reclosed reopen prepared
// nothing in this one.
func TestPC02_OnlyTheCurrentReopensRequesterIsExcluded(t *testing.T) {
	s, cl := pc02Reopened(t, "accountant-1", "controller-2")
	if code, body := pc02Reclose(s, cl, "controller-3"); code != http.StatusOK {
		t.Fatalf("first reclose: %d %s", code, body)
	}
	pc02Reopen(t, s, cl, "accountant-2", "controller-3")

	if code, body := pc02Reclose(s, cl, "accountant-2"); code != http.StatusForbidden {
		t.Fatalf("the second reopen's requester: want 403, got %d %s", code, body)
	}
	if code, body := pc02Reclose(s, cl, "accountant-1"); code != http.StatusOK || s.periods["fp-1"].CloseStatus != domain.PeriodReclosed {
		t.Fatalf("the first reopen's requester may reclose the second: %d %s", code, body)
	}
}

// A close whose preparer is not on record cannot show its certifier is independent: refused, not waved through.
func TestPC02_ACloseWithNoRecordedPreparerIsRefused(t *testing.T) {
	for name, seed := range map[string]func(s *stubStore){
		"no transition at all": func(s *stubStore) {},
		"no soft close on record": func(s *stubStore) {
			s.transitions = append(s.transitions, domain.PeriodTransition{FiscalPeriodID: "fp-1", FromState: domain.PeriodSoftClose,
				ToState: domain.PeriodCloseReview, PrincipalID: "accountant-1", OccurredAt: time.Now().UTC()})
		},
		"no close review on record": func(s *stubStore) {
			s.transitions = append(s.transitions, domain.PeriodTransition{FiscalPeriodID: "fp-1", FromState: domain.PeriodOpen,
				ToState: domain.PeriodSoftClose, PrincipalID: "accountant-1", OccurredAt: time.Now().UTC()})
		},
	} {
		s := newStubStore()
		s.strictTransitions = true
		newOpenPeriod(s, "fp-1").CloseStatus = domain.PeriodCloseReview
		seed(s)
		rr := doReq(newGatedRouter(s, &stubAuthZ{}, closeClients()), http.MethodPost, "/v1/close/periods/fp-1/hard-close", nil, "controller-1")
		if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "preparer_not_recorded") {
			t.Errorf("%s: want 409 preparer_not_recorded, got %d %s", name, rr.Code, rr.Body.String())
		}
		if s.periods["fp-1"].CloseStatus != domain.PeriodCloseReview {
			t.Errorf("%s: the period moved", name)
		}
	}
}

func TestPC02_ARecloseWithNoRecordedReopenIsRefused(t *testing.T) {
	for name, seed := range map[string]func(s *stubStore){
		"no transition at all": func(s *stubStore) {},
		"reopen not linked to its request": func(s *stubStore) {
			s.transitions = append(s.transitions, domain.PeriodTransition{FiscalPeriodID: "fp-1", FromState: domain.PeriodHardClosed,
				ToState: domain.PeriodAuthorizedReopen, PrincipalID: "controller-2", OccurredAt: time.Now().UTC()})
		},
		"linked request missing": func(s *stubStore) {
			s.transitions = append(s.transitions, domain.PeriodTransition{FiscalPeriodID: "fp-1", FromState: domain.PeriodHardClosed,
				ToState: domain.PeriodAuthorizedReopen, PrincipalID: "controller-2", ReopenRequestID: "no-such-request", OccurredAt: time.Now().UTC()})
		},
	} {
		s := newStubStore()
		s.strictTransitions = true
		fp := newOpenPeriod(s, "fp-1")
		reopened := time.Now().UTC().Add(-2 * time.Hour)
		until := reopened.Add(48 * time.Hour)
		fp.CloseStatus, fp.ReopenedAt, fp.ReopenExpiresAt = domain.PeriodAuthorizedReopen, &reopened, &until
		seed(s)
		cl := closeClients()
		bothMatchedAt(s, reopened.Add(time.Hour))
		cl.bankRecon = []domain.BankAccountReconStatus{certifiedAt("acct-barclays", "2026-10-30", reopened.Add(time.Hour))}
		code, body := pc02Reclose(s, cl, "controller-3")
		if code != http.StatusConflict || !strings.Contains(body, "preparer_not_recorded") {
			t.Errorf("%s: want 409 preparer_not_recorded, got %d %s", name, code, body)
		}
		if s.periods["fp-1"].CloseStatus != domain.PeriodAuthorizedReopen {
			t.Errorf("%s: the period moved", name)
		}
	}
}
