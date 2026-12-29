package context_test

// An administrator unlocks a password locked after too many wrong tries
// (11 Dec 2026). The lock holds until someone does (AUTH_LOCK_UNTIL_UNLOCKED),
// so the unlock is guarded like a second-factor reset: the administrator's
// own recent second factor, a reason, IDENTITY_PASSWORD_UNLOCK, never
// themselves.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	identityctx "zoiko.io/identity-context-svc/internal/context"
	"zoiko.io/identity-context-svc/internal/domain"
)

func (f *fakeMFAStore) UnlockPasswordCredential(_ context.Context, pid, _, basis, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.lockedPasswords[pid] {
		return false, nil
	}
	delete(f.lockedPasswords, pid)
	f.decisions = append(f.decisions, identityctx.ActionPasswordUnlock+":ALLOWED:"+basis)
	return true, nil
}

func (f *fakeMFAStore) lockPassword(pid string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lockedPasswords == nil {
		f.lockedPasswords = map[string]bool{}
	}
	f.lockedPasswords[pid] = true
}

func TestUnlock_NeedsTheAdministratorsRecentSecondFactor(t *testing.T) {
	fx := newMFAFixture(t)
	fx.store.lockPassword(alice)
	_, err := fx.svc.UnlockPassword(context.Background(), fx.caller(t, fx.session(admin, time.Minute, false)), alice, "LOCKED_OUT", "", "c")
	if !errors.Is(err, identityctx.ErrMFAStepUpRequired) {
		t.Fatalf("unlock with a password-only session: %v", err)
	}
	if !fx.store.lockedPasswords[alice] {
		t.Fatal("a refused unlock must leave the lock in place")
	}
	if !contains(fx.store.decisions, "PASSWORD_UNLOCK:DENIED:unlock_requires_step_up") {
		t.Fatalf("refusal not evidenced: %v", fx.store.decisions)
	}
}

func TestUnlock_ClearsALockedPassword(t *testing.T) {
	fx := newMFAFixture(t)
	fx.store.lockPassword(alice)
	unlocked, err := fx.svc.UnlockPassword(context.Background(), fx.caller(t, fx.session(admin, time.Minute, true)), alice, "LOCKED_OUT", "ticket 7", "c")
	if err != nil || !unlocked {
		t.Fatalf("unlock: unlocked=%v err=%v", unlocked, err)
	}
	if fx.store.lockedPasswords[alice] {
		t.Fatal("still locked")
	}
	var basis string
	for _, d := range fx.store.decisions {
		if strings.HasPrefix(d, "PASSWORD_UNLOCK:ALLOWED:") {
			basis = d
		}
	}
	if !strings.Contains(basis, "admin_unlock:LOCKED_OUT") || !strings.Contains(basis, admin) {
		t.Fatalf("the evidence must name the reason and the administrator: %q", basis)
	}
}

func TestUnlock_SaysWhenNothingWasLocked(t *testing.T) {
	fx := newMFAFixture(t)
	unlocked, err := fx.svc.UnlockPassword(context.Background(), fx.caller(t, fx.session(admin, time.Minute, true)), alice, "LOCKED_OUT", "", "c")
	if err != nil || unlocked {
		t.Fatalf("nothing locked: unlocked=%v err=%v", unlocked, err)
	}
}

func TestUnlock_UnknownPrincipal(t *testing.T) {
	fx := newMFAFixture(t)
	_, err := fx.svc.UnlockPassword(context.Background(), fx.caller(t, fx.session(admin, time.Minute, true)), "P-NOBODY", "LOCKED_OUT", "", "c")
	if !errors.Is(err, domain.ErrPrincipalNotFound) {
		t.Fatalf("unknown principal: %v", err)
	}
}

type denyAll struct{}

func (denyAll) CheckAllowed(context.Context, string, string, string, string) error {
	return domain.ErrAuthorizationDenied
}

func TestUnlockHandler_StatusCodes(t *testing.T) {
	fx := newMFAFixture(t)
	r := mfaRouter(fx)
	fx.store.lockPassword(alice)
	path := "/v1/principals/" + alice + "/password/unlock"

	if w := mfaDo(r, http.MethodPost, "/v1/principals/"+admin+"/password/unlock", fx.session(admin, time.Minute, true), nil, map[string]string{"reason_code": "X"}); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "self_unlock_refused") {
		t.Fatalf("self unlock: %d %s", w.Code, w.Body)
	}
	if w := mfaDo(r, http.MethodPost, path, fx.session(admin, 2*time.Minute, true), nil, map[string]string{}); w.Code != http.StatusBadRequest {
		t.Fatalf("unlock without reason: %d", w.Code)
	}
	rd := chi.NewRouter()
	identityctx.RegisterRoutes(rd, identityctx.NewHandler(nil, nil, nil, nil, denyAll{}, zap.NewNop()).WithMFA(fx.svc))
	if w := mfaDo(rd, http.MethodPost, path, fx.session(admin, 3*time.Minute, true), nil, map[string]string{"reason_code": "LOCKED_OUT"}); w.Code != http.StatusForbidden {
		t.Fatalf("unlock without IDENTITY_PASSWORD_UNLOCK: %d", w.Code)
	}
	if !fx.store.lockedPasswords[alice] {
		t.Fatal("a refused unlock must leave the lock in place")
	}
	w := mfaDo(r, http.MethodPost, path, fx.session(admin, 4*time.Minute, true), nil, map[string]string{"reason_code": "LOCKED_OUT"})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"unlocked":true`) {
		t.Fatalf("unlock: %d %s", w.Code, w.Body)
	}
	w = mfaDo(r, http.MethodPost, path, fx.session(admin, 5*time.Minute, true), nil, map[string]string{"reason_code": "LOCKED_OUT"})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"unlocked":false`) {
		t.Fatalf("second unlock: %d %s", w.Code, w.Body)
	}
}
