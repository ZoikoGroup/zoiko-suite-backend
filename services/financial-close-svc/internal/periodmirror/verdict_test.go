package periodmirror

import (
	"errors"
	"testing"

	"zoiko.io/financial-close-svc/internal/domain"
)

func TestVerdict(t *testing.T) {
	applied := domain.MirrorActionResult{Command: "SOFT_CLOSE", Outcome: OutcomeApplied}
	skipped := domain.MirrorActionResult{Command: "HARD_CLOSE", Outcome: OutcomeSkipped}
	for name, tc := range map[string]struct {
		in          []domain.MirrorActionResult
		accepted    bool
		unavailable bool
	}{
		"all applied or already in place": {in: []domain.MirrorActionResult{applied, skipped}, accepted: true},
		"no results is no decision":       {in: nil, unavailable: true},
		"refused by a rule":               {in: []domain.MirrorActionResult{applied, {Command: "HARD_CLOSE", Outcome: OutcomeFailed, Reason: ReasonSoDDenied}}},
		"forbidden is a refusal":          {in: []domain.MirrorActionResult{{Command: "SOFT_CLOSE", Outcome: OutcomeFailed, Reason: ReasonForbidden}}},
		"unreachable is unavailable":      {in: []domain.MirrorActionResult{{Command: "SOFT_CLOSE", Outcome: OutcomeFailed, Reason: ReasonUnreachable}}, unavailable: true},
		"timeout is unavailable":          {in: []domain.MirrorActionResult{{Command: "SOFT_CLOSE", Outcome: OutcomeFailed, Reason: ReasonTimeout}}, unavailable: true},
		"a failure without a reason":      {in: []domain.MirrorActionResult{{Command: "SOFT_CLOSE", Outcome: OutcomeFailed}}},
	} {
		err := Verdict(tc.in)
		if tc.accepted {
			if err != nil {
				t.Errorf("%s: want accepted, got %v", name, err)
			}
			continue
		}
		var ae *AuthorityError
		if !errors.As(err, &ae) {
			t.Errorf("%s: want an AuthorityError, got %v", name, err)
			continue
		}
		if ae.Unavailable != tc.unavailable {
			t.Errorf("%s: unavailable=%v, want %v (%v)", name, ae.Unavailable, tc.unavailable, ae)
		}
	}
}
