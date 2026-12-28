package handler

import (
	"net/http"
	"testing"

	"zoiko.io/obligation-tracking-svc/internal/domain"
)

// Q6: deciding a withdrawal review that was voided because its case was resolved first is 409 withdrawal_review_voided, on
// both decisions, and is distinct from "already decided".
func TestDecideVoidedWithdrawalReview_Is409WithItsOwnCode(t *testing.T) {
	base := "/v1/obligation-disputes/dsp-1/withdrawal-reviews/wrv-1"
	for _, path := range []string{"/approve", "/decline"} {
		h := newTestHandler().WithDisputes(&fakeDisputes{decideErr: domain.ErrWithdrawalReviewVoided})
		w := do(h, http.MethodPost, base+path, map[string]any{"note": "n"})
		if w.Code != http.StatusConflict {
			t.Fatalf("%s: got %d %s, want 409", path, w.Code, w.Body.String())
		}
		if m := bodyMap(t, w); m["code"] != "withdrawal_review_voided" {
			t.Fatalf("%s: code %v, want withdrawal_review_voided", path, m["code"])
		}
	}
}
