package config

import (
	"strings"
	"testing"
)

// The development link store's read route hands out credential links, so the
// flag that mounts it is refused wherever a real person could hold one.
func TestDevCredentialLinks_RefusedOutsideLocal(t *testing.T) {
	for _, env := range []string{"staging", "production"} {
		t.Run(env, func(t *testing.T) {
			mfaBaseEnv(t)
			t.Setenv("DEPLOY_ENVIRONMENT", env)
			t.Setenv("MFA_SECRET_KEY", testMFAKey)
			t.Setenv("DEV_CREDENTIAL_LINKS_READABLE", "true")
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), "DEV_CREDENTIAL_LINKS_READABLE") {
				t.Fatalf("want DEV_CREDENTIAL_LINKS_READABLE refusal in %s, got %v", env, err)
			}
		})
	}
}

func TestDevCredentialLinks_OffByDefaultAndAllowedLocally(t *testing.T) {
	for _, env := range []string{"local", "development"} {
		t.Run(env, func(t *testing.T) {
			mfaBaseEnv(t)
			t.Setenv("DEPLOY_ENVIRONMENT", env)
			t.Setenv("DEV_CREDENTIAL_LINKS_READABLE", "")
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.AuthPlane.DevCredentialLinksReadable {
				t.Fatal("the read route must be off unless asked for")
			}
			t.Setenv("DEV_CREDENTIAL_LINKS_READABLE", "true")
			if cfg, err = Load(); err != nil || !cfg.AuthPlane.DevCredentialLinksReadable {
				t.Fatalf("flag refused in %s: %v", env, err)
			}
		})
	}
}
