package context_test

import (
	"context"
	"errors"
	"testing"
	"time"

	identityctx "zoiko.io/identity-context-svc/internal/context"
	"zoiko.io/identity-context-svc/internal/mfa"
)

// Setting up an authenticator inside the sign-in, right after the password
// (LOGIN_MFA=required): a person with no factor — new, or reset after a lost
// phone — must set one up before any session exists (decided 10 Dec 2026).
// Someone who already holds a factor never gets this path: a stolen password
// alone must not be able to bind the thief's phone.

func TestMFA_EnrolAtLoginSetsUpAFirstFactor(t *testing.T) {
	ctx := context.Background()
	fx := newMFAFixture(t)
	alicePrincipal := fx.store.principals[alice]

	e, err := fx.svc.EnrolAtLogin(ctx, alicePrincipal, "corr-login-enrol")
	if err != nil {
		t.Fatalf("enrol at login: %v", err)
	}
	if e.Secret == "" || e.OTPAuthURI == "" || e.FactorID == "" {
		t.Fatalf("the person needs the secret and the QR address: %+v", e)
	}
	sec := secretOf(t, e)

	wrong := "000000"
	if mfa.Code(sec, mfa.Step(time.Now())) == wrong {
		wrong = "111111"
	}
	if err := fx.svc.ActivateAtLogin(ctx, alicePrincipal, e.FactorID, wrong, "c"); !errors.Is(err, identityctx.ErrInvalidCode) {
		t.Fatalf("a wrong code must be refused: %v", err)
	}
	if has, _ := fx.svc.HasActiveTOTP(ctx, alice, mfaTenant); has {
		t.Fatal("a refused code must not activate the factor")
	}

	if err := fx.svc.ActivateAtLogin(ctx, alicePrincipal, e.FactorID, mfa.Code(sec, mfa.Step(time.Now())), "c"); err != nil {
		t.Fatalf("the right code activates the factor: %v", err)
	}
	if has, _ := fx.svc.HasActiveTOTP(ctx, alice, mfaTenant); !has {
		t.Fatal("the factor must be active after the right code")
	}
}

func TestMFA_EnrolAtLoginRefusesSomeoneWhoAlreadyHasAFactor(t *testing.T) {
	ctx := context.Background()
	fx := newMFAFixture(t)
	fx.enrolAndActivate(t, alice)

	if _, err := fx.svc.EnrolAtLogin(ctx, fx.store.principals[alice], "c"); !errors.Is(err, identityctx.ErrMFAStepUpRequired) {
		t.Fatalf("a password alone must not add a second authenticator: %v", err)
	}
}
