package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/obligation-tracking-svc/internal/domain"
	"zoiko.io/obligation-tracking-svc/internal/retention"
)

type fakeHolds struct {
	answer              string
	calls               int
	tenant, who, entity string
}

func (f *fakeHolds) Check(_ context.Context, tenantID, principalID, _, legalEntityID string) string {
	f.calls++
	f.tenant, f.who, f.entity = tenantID, principalID, legalEntityID
	return f.answer
}

var _ retention.Checker = (*fakeHolds)(nil)

func bodyMap(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("body %q: %v", w.Body.String(), err)
	}
	return m
}

// B9: a hold (HELD) is not a bar, and NOT_HELD proceeds: the withdrawal completes and the answer is what is stored.
func TestWithdraw_HeldAndNotHeldProceed(t *testing.T) {
	for _, answer := range []string{domain.HoldCheckHeld, domain.HoldCheckNotHeld} {
		f := &fakeDisputes{}
		hc := &fakeHolds{answer: answer}
		h := newTestHandler().WithDisputes(f).WithHoldChecker(hc)
		w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1/withdraw", domain.WithdrawDisputeRequest{WithdrawalReason: "r"})
		if w.Code != http.StatusOK {
			t.Fatalf("%s: withdrawal must proceed, got %d %s", answer, w.Code, w.Body.String())
		}
		if f.lastWithdraw.LegalHoldCheck != answer || f.reviewsRequested != 0 {
			t.Errorf("recorded %q (reviews %d), want %q and no review", f.lastWithdraw.LegalHoldCheck, f.reviewsRequested, answer)
		}
		if hc.calls != 1 || hc.entity != "le-1" || hc.who != "p1" {
			t.Errorf("checker called %d times with entity %q principal %q", hc.calls, hc.entity, hc.who)
		}
	}
}

// B9: UNAVAILABLE and NOT_CONFIGURED never complete the withdrawal: it is queued (202) for a different authorised person.
func TestWithdraw_UnavailableAndNotConfiguredQueueAReview(t *testing.T) {
	for _, tc := range []struct {
		name    string
		checker retention.Checker
		want    string
	}{
		{"UNAVAILABLE", &fakeHolds{answer: domain.HoldCheckUnavailable}, domain.HoldCheckUnavailable},
		{"NOT_CONFIGURED (no source)", nil, domain.HoldCheckNotConfigured},
	} {
		f := &fakeDisputes{}
		h := newTestHandler().WithDisputes(f)
		if tc.checker != nil {
			h.WithHoldChecker(tc.checker)
		}
		w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1/withdraw", domain.WithdrawDisputeRequest{WithdrawalReason: "r"})
		if w.Code != http.StatusAccepted {
			t.Fatalf("%s: got %d %s, want 202 (queued)", tc.name, w.Code, w.Body.String())
		}
		m := bodyMap(t, w)
		if m["code"] != "withdrawal_review_pending" {
			t.Errorf("%s: code %v", tc.name, m["code"])
		}
		if f.reviewsRequested != 1 || f.lastWithdraw.LegalHoldCheck != tc.want {
			t.Errorf("%s: reviews %d, check %q, want 1 and %q", tc.name, f.reviewsRequested, f.lastWithdraw.LegalHoldCheck, tc.want)
		}
		// the dispute in the response is still open: nothing was withdrawn
		if d, _ := m["dispute"].(map[string]any); d["status"] != "OPEN" {
			t.Errorf("%s: dispute %v, want OPEN", tc.name, d)
		}
	}
}

// A caller cannot assert its own hold answer: a body value is ignored and no source means a queued review, not a withdrawal.
func TestWithdraw_ClientCannotSupplyHoldCheck(t *testing.T) {
	f := &fakeDisputes{}
	h := newTestHandler().WithDisputes(f)
	body := map[string]any{"withdrawal_reason": "r", "LegalHoldCheck": "NOT_HELD", "legal_hold_check": "NOT_HELD"}
	if w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1/withdraw", body); w.Code != http.StatusAccepted {
		t.Fatalf("withdraw: %d, want 202", w.Code)
	}
	if f.lastWithdraw.LegalHoldCheck != domain.HoldCheckNotConfigured {
		t.Fatalf("recorded %q, a body value must be ignored", f.lastWithdraw.LegalHoldCheck)
	}
}

// An unauthorised withdrawal must not consult the hold authority at all.
func TestWithdraw_DeniedDoesNotConsultHoldAuthority(t *testing.T) {
	f := &fakeDisputes{}
	hc := &fakeHolds{answer: domain.HoldCheckHeld}
	h := newTestHandler().WithDisputes(f).WithHoldChecker(hc)
	w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1/withdraw", domain.WithdrawDisputeRequest{})
	if w.Code != http.StatusBadRequest || hc.calls != 0 {
		t.Fatalf("invalid request: code %d, hold calls %d", w.Code, hc.calls)
	}
}

// Approving and declining a queued review use the withdraw action (a different person than the requester, enforced by the
// store), need a note, and take the hold answer from the authority, never from the body.
func TestWithdrawalReview_ApproveDecline(t *testing.T) {
	base := "/v1/obligation-disputes/dsp-1/withdrawal-reviews/wrv-1"
	g := &grantAuthz{grants: map[string]bool{"p1|le-1|OBLIGATION_DISPUTE_WITHDRAW": true}}
	f := &fakeDisputes{}
	hc := &fakeHolds{answer: domain.HoldCheckNotHeld}
	h := newTestHandler().WithDisputes(f).WithHoldChecker(hc)
	h.authz = g
	if w := do(h, http.MethodPost, base+"/approve", map[string]any{"note": "  "}); w.Code != http.StatusBadRequest || codeOf(t, w) != "withdrawal_review_note_required" {
		t.Fatalf("approve without a note: %d %s", w.Code, w.Body.String())
	}
	if f.approved != 0 {
		t.Fatal("an invalid decision reached the store")
	}
	if w := do(h, http.MethodPost, base+"/approve", map[string]any{"note": "counsel cleared", "HoldCheck": "HELD"}); w.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", w.Code, w.Body.String())
	}
	if f.approved != 1 || f.lastDecide.HoldCheck != domain.HoldCheckNotHeld || f.lastDecide.Note != "counsel cleared" {
		t.Fatalf("approved=%d decide=%+v", f.approved, f.lastDecide)
	}
	if w := do(h, http.MethodPost, base+"/decline", map[string]any{"note": "keep open"}); w.Code != http.StatusOK || f.declined != 1 {
		t.Fatalf("decline: %d %s declined=%d", w.Code, w.Body.String(), f.declined)
	}
	// without the withdraw action neither is possible
	h2 := newTestHandler().WithDisputes(&fakeDisputes{})
	h2.authz = &grantAuthz{grants: map[string]bool{}}
	for _, p := range []string{"/approve", "/decline"} {
		if w := do(h2, http.MethodPost, base+p, map[string]any{"note": "n"}); w.Code != http.StatusForbidden {
			t.Fatalf("%s unauthorised: %d", p, w.Code)
		}
	}
}
