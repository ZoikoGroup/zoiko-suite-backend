package handler

import (
	"context"
	"net/http"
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

// The hold check is record-only: whatever the authority says, the withdrawal succeeds, and the answer is what is stored.
func TestWithdraw_HoldCheckIsRecordedAndNeverBlocks(t *testing.T) {
	for _, answer := range []string{domain.HoldCheckHeld, domain.HoldCheckNotHeld, domain.HoldCheckUnavailable} {
		f := &fakeDisputes{}
		hc := &fakeHolds{answer: answer}
		h := newTestHandler().WithDisputes(f).WithHoldChecker(hc)
		w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1/withdraw", domain.WithdrawDisputeRequest{WithdrawalReason: "r"})
		if w.Code != http.StatusOK {
			t.Fatalf("%s: withdrawal must proceed, got %d %s", answer, w.Code, w.Body.String())
		}
		if f.lastWithdraw.LegalHoldCheck != answer {
			t.Errorf("recorded %q, want %q", f.lastWithdraw.LegalHoldCheck, answer)
		}
		if hc.calls != 1 || hc.entity != "le-1" || hc.who != "p1" {
			t.Errorf("checker called %d times with entity %q principal %q", hc.calls, hc.entity, hc.who)
		}
	}
}

func TestWithdraw_NoHoldSourceIsNotConnected(t *testing.T) {
	f := &fakeDisputes{}
	h := newTestHandler().WithDisputes(f)
	if w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1/withdraw", domain.WithdrawDisputeRequest{WithdrawalReason: "r"}); w.Code != http.StatusOK {
		t.Fatalf("withdraw: %d", w.Code)
	}
	if f.lastWithdraw.LegalHoldCheck != domain.HoldCheckNotConnected {
		t.Fatalf("recorded %q, want NOT_CONNECTED (never NOT_HELD)", f.lastWithdraw.LegalHoldCheck)
	}
}

// A caller cannot assert its own hold answer.
func TestWithdraw_ClientCannotSupplyHoldCheck(t *testing.T) {
	f := &fakeDisputes{}
	h := newTestHandler().WithDisputes(f)
	body := map[string]any{"withdrawal_reason": "r", "LegalHoldCheck": "NOT_HELD", "legal_hold_check": "NOT_HELD"}
	if w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1/withdraw", body); w.Code != http.StatusOK {
		t.Fatalf("withdraw: %d", w.Code)
	}
	if f.lastWithdraw.LegalHoldCheck != domain.HoldCheckNotConnected {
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
