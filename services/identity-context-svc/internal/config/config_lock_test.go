package config

import "testing"

// A password lock holds until an administrator unlocks it unless the
// deployment opts back into the timed lock (decided 11 Dec 2026).
func TestAuthLockUntilUnlocked_OnByDefault(t *testing.T) {
	mfaBaseEnv(t)
	t.Setenv("DEPLOY_ENVIRONMENT", "local")
	t.Setenv("AUTH_LOCK_UNTIL_UNLOCKED", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AuthLockUntilUnlocked {
		t.Fatal("the lock must hold until an administrator unlocks it by default")
	}
	t.Setenv("AUTH_LOCK_UNTIL_UNLOCKED", "false")
	if cfg, err = Load(); err != nil || cfg.AuthLockUntilUnlocked {
		t.Fatalf("AUTH_LOCK_UNTIL_UNLOCKED=false must restore the timed lock: %v", err)
	}
}
