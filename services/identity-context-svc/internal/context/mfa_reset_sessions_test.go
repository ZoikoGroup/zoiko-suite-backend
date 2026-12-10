package context_test

import (
	"context"
	"errors"
	"testing"
	"time"

	identityctx "zoiko.io/identity-context-svc/internal/context"
	"zoiko.io/identity-context-svc/internal/domain"
)

// An administrator's second-factor reset ends the person's sessions.
//
// Found live on 10 Dec 2026: an administrator reset Priya Test's second factor
// from the Identity Context console (a lost device). The TOTP factor was
// retired, but Priya's two login sessions — both proven with that factor —
// stayed live, and the console renewed one of them 47 s later. Whoever holds
// the lost device keeps an MFA session. A password reset already ends every
// session (PASSWORD_CHANGED); a second-factor reset is the same kind of
// credential recovery.
//
// A reset that retired nothing changes nothing, so it ends nothing.

type sessionEnd struct{ tenantID, principalID, reason, actor string }

func TestMFA_AdminResetEndsTheSubjectsSessions(t *testing.T) {
	ctx := context.Background()
	fx := newMFAFixture(t)
	var ended []sessionEnd
	fx.svc.WithSessionEnder(func(_ context.Context, tenantID, principalID, reason, actor, _ string) (int, error) {
		ended = append(ended, sessionEnd{tenantID, principalID, reason, actor})
		return 2, nil
	})
	fx.enrolAndActivate(t, alice)

	// Refused for want of a step-up: nothing retired, nothing ended.
	if _, err := fx.svc.ResetFactors(ctx, fx.caller(t, fx.session(admin, time.Minute, false)), alice, "LOST_DEVICE", "", "c"); !errors.Is(err, identityctx.ErrMFAStepUpRequired) {
		t.Fatalf("reset without step-up: %v", err)
	}
	if len(ended) != 0 {
		t.Fatalf("a refused reset ended sessions: %+v", ended)
	}

	n, err := fx.svc.ResetFactors(ctx, fx.caller(t, fx.session(admin, time.Minute, true)), alice, "LOST_DEVICE", "ticket 42", "c")
	if err != nil || n != 1 {
		t.Fatalf("admin reset: n=%d %v", n, err)
	}
	want := sessionEnd{mfaTenant, alice, domain.SessionEndMFAReset, admin}
	if len(ended) != 1 || ended[0] != want {
		t.Fatalf("the reset must end the person's sessions %+v, got %+v", want, ended)
	}

	// Again, with no factor left: nothing retired, nothing more ended.
	n, err = fx.svc.ResetFactors(ctx, fx.caller(t, fx.session(admin, 2*time.Minute, true)), alice, "LOST_DEVICE", "", "c")
	if err != nil || n != 0 {
		t.Fatalf("second reset: n=%d %v", n, err)
	}
	if len(ended) != 1 {
		t.Fatalf("a reset that retired nothing ended sessions again: %+v", ended)
	}
}
