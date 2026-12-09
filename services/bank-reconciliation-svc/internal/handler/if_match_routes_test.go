package handler_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// BR-13: every command that changes an existing aggregate the certification depends on is behind If-Match; the
// append-only creates are not. Requests are built by hand: the shared helpers add a well-formed If-Match.
func TestIfMatch_EveryProtectedCommandRoute(t *testing.T) {
	protected := []string{
		"/v1/reconciliation-runs/r1/freeze", "/v1/reconciliation-runs/r1/certify", "/v1/reconciliation-runs/r1/reperform",
		"/v1/reconciliation-runs/r1/bind-policy", "/v1/match-groups/g1/confirm", "/v1/match-groups/g1/reject",
		"/v1/match-groups/g1/reverse", "/v1/reconciling-items/i1/approve", "/v1/reconciling-items/i1/reject",
	}
	exempt := []string{"/v1/reconciliation-runs/", "/v1/match-groups/", "/v1/reconciliation-runs/r1/reconciling-items"}
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{}, &stubLedger{})
	send := func(path, ifMatch string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Tenant-Id", testTenant)
		req.Header.Set("X-Principal-Id", "p1")
		req.Header.Set("Idempotency-Key", "k-"+path)
		if ifMatch != "" {
			req.Header.Set("If-Match", ifMatch)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	for _, path := range protected {
		if rec := send(path, ""); rec.Code != http.StatusPreconditionRequired {
			t.Errorf("%s without If-Match: got %d, want 428 (%s)", path, rec.Code, rec.Body.String())
		}
		if rec := send(path, `W/"1"`); rec.Code != http.StatusPreconditionFailed {
			t.Errorf("%s with a weak If-Match: got %d, want 412", path, rec.Code)
		}
	}
	for _, path := range exempt {
		if rec := send(path, ""); rec.Code == http.StatusPreconditionRequired {
			t.Errorf("%s is append-only and must not require If-Match", path)
		}
	}
}

// A store that finds the caller's version stale answers 412 stale_version on every protected command.
func TestStaleVersion_Returns412(t *testing.T) {
	s := newStubStore()
	s.bindPolicyErr = domain.ErrStaleVersion
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, &stubLedger{})
	rec := doRequest(r, http.MethodPost, "/v1/reconciliation-runs/run-1/bind-policy", map[string]string{"policy_id": "pol-1"}, "principal-1")
	if rec.Code != http.StatusPreconditionFailed || !strings.Contains(rec.Body.String(), "stale_version") {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
	s2 := newStubStore()
	groupLines(s2)
	s2.matchGroup = proposedGroup(domain.MatchGroupProposed)
	s2.group.decideErr = domain.ErrStaleVersion
	rec = doRequest(newRouter(s2, &stubPublisher{}, &stubAuthZ{}, twoJournals()), http.MethodPost, "/v1/match-groups/g-1/confirm", nil, "checker-1")
	if rec.Code != http.StatusPreconditionFailed || !strings.Contains(rec.Body.String(), "stale_version") {
		t.Fatalf("group confirm: got %d: %s", rec.Code, rec.Body.String())
	}
}
