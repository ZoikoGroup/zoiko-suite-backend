package handler

import (
	"net/http"
	"testing"

	"zoiko.io/obligation-tracking-svc/internal/domain"
)

// Q8 (PROPOSED): the decision on a queued withdrawal review (approve or decline) is gated like the E5 split actions:
// LEGAL_SPLIT_ACTIONS_ENFORCED unset/false enforces OBLIGATION_DISPUTE_WITHDRAW exactly as before; true enforces the distinct
// OBLIGATION_DISPUTE_WITHDRAWAL_REVIEW_DECIDE INSTEAD (no OR fallback). The maker-checker rule is unchanged.

const (
	q8Legacy = "OBLIGATION_DISPUTE_WITHDRAW"
	q8Split  = "OBLIGATION_DISPUTE_WITHDRAWAL_REVIEW_DECIDE"
	q8Base   = "/v1/obligation-disputes/dsp-1/withdrawal-reviews/wrv-1"
)

func q8Handler(grants map[string]bool, f *fakeDisputes, splitOn bool) (*Handler, *grantAuthz) {
	g := &grantAuthz{grants: grants}
	h := newTestHandler().WithDisputes(f).WithHoldChecker(&fakeHolds{answer: domain.HoldCheckNotHeld})
	h.authz = g
	h.WithSplitActions(splitOn)
	return h, g
}

func TestQ8_FlagOff_LegacyActionUnchanged(t *testing.T) {
	for _, p := range []string{"/approve", "/decline"} {
		f := &fakeDisputes{}
		h, g := q8Handler(map[string]bool{"p1|le-1|" + q8Legacy: true}, f, false)
		if w := do(h, http.MethodPost, q8Base+p, map[string]any{"note": "n"}); w.Code != http.StatusOK {
			t.Fatalf("%s legacy holder, flag off: %d %s", p, w.Code, w.Body.String())
		}
		if len(g.asked) != 1 || g.asked[0] != "p1|le-1|"+q8Legacy {
			t.Fatalf("%s asked %v", p, g.asked)
		}
		// a holder of only the proposed action is refused while the flag is off
		f = &fakeDisputes{}
		h, _ = q8Handler(map[string]bool{"p1|le-1|" + q8Split: true}, f, false)
		if w := do(h, http.MethodPost, q8Base+p, map[string]any{"note": "n"}); w.Code != http.StatusForbidden {
			t.Fatalf("%s split-only holder, flag off: %d, want 403", p, w.Code)
		}
		if f.approved+f.declined != 0 {
			t.Fatal("a refused decision reached the store")
		}
	}
}

func TestQ8_FlagOn_SplitActionRequiredInsteadOfLegacy(t *testing.T) {
	for _, p := range []string{"/approve", "/decline"} {
		f := &fakeDisputes{}
		h, g := q8Handler(map[string]bool{"p1|le-1|" + q8Split: true}, f, true)
		if w := do(h, http.MethodPost, q8Base+p, map[string]any{"note": "n"}); w.Code != http.StatusOK {
			t.Fatalf("%s split holder, flag on: %d %s", p, w.Code, w.Body.String())
		}
		if len(g.asked) != 1 || g.asked[0] != "p1|le-1|"+q8Split {
			t.Fatalf("%s asked %v (must be only the split action)", p, g.asked)
		}
		if f.approved+f.declined != 1 {
			t.Fatalf("%s: decisions reaching the store = %d", p, f.approved+f.declined)
		}
		// a caller holding only the old action is refused (403): no OR fallback
		f = &fakeDisputes{}
		h, g = q8Handler(map[string]bool{"p1|le-1|" + q8Legacy: true}, f, true)
		if w := do(h, http.MethodPost, q8Base+p, map[string]any{"note": "n"}); w.Code != http.StatusForbidden {
			t.Fatalf("%s legacy-only holder, flag on: %d, want 403", p, w.Code)
		}
		if len(g.asked) != 1 || g.asked[0] != "p1|le-1|"+q8Split {
			t.Fatalf("%s asked %v", p, g.asked)
		}
		if f.approved+f.declined != 0 {
			t.Fatal("a refused decision reached the store")
		}
	}
}

// The requesting (withdraw) route is not part of Q8: it keeps OBLIGATION_DISPUTE_WITHDRAW with the flag on, so the two duties stay distinct.
func TestQ8_RequestRouteKeepsWithdrawAction(t *testing.T) {
	f := &fakeDisputes{}
	h, g := q8Handler(map[string]bool{"p1|le-1|" + q8Legacy: true}, f, true)
	if w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1/withdraw", domain.WithdrawDisputeRequest{WithdrawalReason: "r"}); w.Code != http.StatusOK {
		t.Fatalf("withdraw, flag on: %d %s", w.Code, w.Body.String())
	}
	if len(g.asked) != 1 || g.asked[0] != "p1|le-1|"+q8Legacy {
		t.Fatalf("asked %v", g.asked)
	}
}

// Maker-checker is independent of the action: with the split action held, the requester is still refused (the store reports it).
func TestQ8_SamePersonStillRefused_BothFlagStates(t *testing.T) {
	for _, on := range []bool{false, true} {
		action := q8Legacy
		if on {
			action = q8Split
		}
		for _, p := range []string{"/approve", "/decline"} {
			f := &fakeDisputes{decideErr: domain.ErrDisputeSegregationOfDuties}
			h, _ := q8Handler(map[string]bool{"p1|le-1|" + action: true}, f, on)
			w := do(h, http.MethodPost, q8Base+p, map[string]any{"note": "n"})
			if w.Code != http.StatusForbidden || codeOf(t, w) != "segregation_of_duties" {
				t.Fatalf("flag %v %s same person: %d %s", on, p, w.Code, w.Body.String())
			}
		}
	}
}
