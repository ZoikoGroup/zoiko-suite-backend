package handler_test

// account-postings date window (date_from / date_to, inclusive), added for
// bank-reconciliation-svc's book-side population (BR-02a): a daily bank
// reconciliation needs the cash-account postings of one statement date, not
// the account's whole history up to month end.

import (
	"net/http"
	"testing"
)

func TestControlPopulation_DateWindow_Invalid_Returns400(t *testing.T) {
	for name, extra := range map[string]string{
		"bad date_from":           "&date_from=2026-13-01",
		"bad date_to":             "&date_to=30-11-2026",
		"date_from after date_to": "&date_from=2026-11-30&date_to=2026-11-29",
		"date_to after period":    "&period_id=2026-10&date_to=2026-11-01",
	} {
		t.Run(name, func(t *testing.T) {
			s := newStubStore()
			r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
			resp := doRequest(r, http.MethodGet, cpURL(extra), nil, "svc-1")
			if resp.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d: %s", resp.Code, resp.Body.String())
			}
			if len(s.postingsCalls) != 0 {
				t.Fatal("store must not be queried for an invalid request")
			}
		})
	}
}

func TestControlPopulation_DateWindow_ReachesStore(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	resp := doRequest(r, http.MethodGet, cpURL("&date_from=2026-11-30&date_to=2026-11-30"), nil, "svc-1")
	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.Code, resp.Body.String())
	}
	if len(s.postingsCalls) != 1 {
		t.Fatalf("expected one store call, got %d", len(s.postingsCalls))
	}
	q := s.postingsCalls[0].query
	if q.DateFrom != "2026-11-30" || q.DateTo != "2026-11-30" {
		t.Fatalf("window not passed to the store: from=%q to=%q", q.DateFrom, q.DateTo)
	}
}
