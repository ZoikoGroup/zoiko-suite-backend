package handler

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/workforce-console-svc/internal/domain"
	"zoiko.io/workforce-console-svc/internal/eligibility"
	svcmiddleware "zoiko.io/workforce-console-svc/internal/middleware"
)

type fakeEligibility struct {
	n     int
	err   error
	calls int
	got   eligibility.Caller
	emp   string
}

func (f *fakeEligibility) OpenEligibilityAlerts(_ context.Context, c eligibility.Caller, employeeID string) (int, error) {
	f.calls++
	f.got, f.emp = c, employeeID
	return f.n, f.err
}

func serveWith(s *fakeStore, e EligibilityChecker, path, body string) *httptest.ResponseRecorder {
	h := New(s, fakeAuthz{}, zap.NewNop())
	if e != nil {
		h.WithEligibility(e)
	}
	h.now = func() time.Time { return time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC) }
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	RegisterRoutes(r, h)
	req := httptest.NewRequest("POST", path, bytes.NewBufferString(body))
	req.Header.Set("X-Tenant-Id", "T1")
	req.Header.Set("X-Principal-Id", "ann")
	for k, v := range idem {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func onboarding(state domain.State) *domain.Action {
	a := sample()
	a.ActionType = domain.TypeOnboarding
	a.State = state
	return a
}

const toReview = `{"expected_version":3,"next_state":"WAITING_REVIEW"}`
const toDone = `{"expected_version":3,"next_state":"COMPLETED","reason":"ok"}`

func TestOpenEligibilityAlertBlocksSubmissionAndCompletion(t *testing.T) {
	for name, tc := range map[string]struct {
		state domain.State
		body  string
	}{
		"submit for review": {domain.StateInProgress, toReview},
		"complete":          {domain.StateWaitingReview, toDone},
	} {
		s := &fakeStore{action: onboarding(tc.state)}
		e := &fakeEligibility{n: 1}
		rec := serveWith(s, e, "/v1/workforce/actions/a1/transition", tc.body)
		if rec.Code != 422 || code(t, rec) != "prerequisites_unmet" || s.transCalls != 0 {
			t.Fatalf("%s: an open alert must refuse the move and record nothing: %d %s calls=%d", name, rec.Code, rec.Body.String(), s.transCalls)
		}
		if e.emp != "11111111-1111-1111-1111-111111111111" || e.got.LegalEntityID != "E1" || e.got.TenantID != "T1" {
			t.Fatalf("%s: checked the wrong worker or scope: %+v %s", name, e.got, e.emp)
		}
	}
}

func TestNoOpenAlertLetsTheMoveThrough(t *testing.T) {
	a := onboarding(domain.StateWaitingReview)
	s := &fakeStore{action: a, result: &domain.Result{Action: *a, Receipt: domain.Receipt{ReceiptID: "r1"}}}
	rec := serveWith(s, &fakeEligibility{n: 0}, "/v1/workforce/actions/a1/transition", toDone)
	if rec.Code != 200 || s.transCalls != 1 {
		t.Fatalf("%d %s calls=%d", rec.Code, rec.Body.String(), s.transCalls)
	}
}

// Unknown is not "met": an unreadable compliance service refuses the move.
func TestUnreadablePrerequisiteFailsClosed(t *testing.T) {
	s := &fakeStore{action: onboarding(domain.StateWaitingReview)}
	rec := serveWith(s, &fakeEligibility{err: errors.New("compliance down")}, "/v1/workforce/actions/a1/transition", toDone)
	if rec.Code != 503 || code(t, rec) != "prerequisites_unavailable" || s.transCalls != 0 {
		t.Fatalf("%d %s calls=%d", rec.Code, rec.Body.String(), s.transCalls)
	}
}

func TestOnlyGuardedMovesOfOnboardingActionsAreChecked(t *testing.T) {
	// Starting, blocking and cancelling an onboarding action are never held.
	for name, body := range map[string]string{
		"block":  `{"expected_version":3,"next_state":"BLOCKED","reason":"x"}`,
		"cancel": `{"expected_version":3,"next_state":"CANCELLED","reason":"x"}`,
	} {
		a := onboarding(domain.StateInProgress)
		s := &fakeStore{action: a, result: &domain.Result{Action: *a, Receipt: domain.Receipt{ReceiptID: "r1"}}}
		e := &fakeEligibility{n: 5}
		rec := serveWith(s, e, "/v1/workforce/actions/a1/transition", body)
		if rec.Code != 200 || e.calls != 0 {
			t.Fatalf("%s must not consult the prerequisite: %d calls=%d", name, rec.Code, e.calls)
		}
	}
	// A leave action is not an onboarding action.
	leave := sample()
	leave.State = domain.StateWaitingReview
	s := &fakeStore{action: leave, result: &domain.Result{Action: *leave, Receipt: domain.Receipt{ReceiptID: "r1"}}}
	e := &fakeEligibility{n: 5}
	if rec := serveWith(s, e, "/v1/workforce/actions/a1/transition", toDone); rec.Code != 200 || e.calls != 0 {
		t.Fatalf("leave: %d calls=%d", rec.Code, e.calls)
	}
}

func TestRefusalBodiesCarryFixedTextOnly(t *testing.T) {
	s := &fakeStore{action: onboarding(domain.StateWaitingReview)}
	rec := serveWith(s, &fakeEligibility{n: 2}, "/v1/workforce/actions/a1/transition", toDone)
	if got := rec.Body.String(); bytes.Contains([]byte(got), []byte("VISA")) || bytes.Contains([]byte(got), []byte("11111111")) {
		t.Fatalf("the refusal must not carry an alert, a category or a worker id: %s", got)
	}
}
