package config

import (
	"strings"
	"testing"
)

// Round 2 Q13: no off switch permits execution without its checks.
func TestLoad_ExecutionGatesCannotBeSwitchedOff(t *testing.T) {
	for _, name := range enforcedGates {
		for _, v := range []string{"false", "0", "off", "no", "FALSE"} {
			if _, err := load(t, map[string]string{"ENVIRONMENT": "dev", name: v}); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("%s=%q must refuse startup, got %v", name, v, err)
			}
		}
		for _, v := range []string{"", "true"} {
			if _, err := load(t, map[string]string{"ENVIRONMENT": "dev", name: v}); err != nil {
				t.Errorf("%s=%q must be accepted: %v", name, v, err)
			}
		}
	}
}

func TestLoad_ExecutionGatesAreOnWhateverTheEnvironmentSays(t *testing.T) {
	cfg, err := load(t, map[string]string{"ENVIRONMENT": "dev"})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.RequireCompletedSignature || !cfg.RequireContractEvidenceManifest || !cfg.SignerRequireAuthorityLimit || !cfg.RequireAuthorityProfile || !cfg.RequireApprovedVariation || !cfg.RequireMatterEvidenceManifest {
		t.Fatalf("an execution gate defaulted off: %+v", cfg)
	}
}
