package config

import (
	"fmt"
	"strings"
)

// enforcedGates are the execution-gate switches that used to be able to turn a check off. Round 2 directive Q13: no off
// switch may permit execution without its checks. Each is now always enforced; the variable is still read so that an
// old deployment which sets it to a disabling value stops at startup, loudly, instead of believing it has a bypass.
var enforcedGates = []string{
	"CONTRACT_REQUIRE_COMPLETED_SIGNATURE",
	"CONTRACT_REQUIRE_EVIDENCE_MANIFEST",
	"CONTRACT_SIGNER_REQUIRE_AUTHORITY_LIMIT",
	"REQUIRE_AUTHORITY_PROFILE",
	"CONTRACT_REQUIRE_APPROVED_VARIATION", // directive S7 (ZS-LEG-DEC-055)
	"MATTER_REQUIRE_EVIDENCE_MANIFEST",    // directive S7
}

// checkEnforcedGates refuses a startup in which an enforced gate is set to anything but "true" (unset is "true").
func checkEnforcedGates(getenv func(string) string) error {
	for _, name := range enforcedGates {
		if v := strings.TrimSpace(getenv(name)); v != "" && v != "true" {
			return fmt.Errorf("%s=%q: this gate is always enforced and cannot be turned off (Round 2 Q13); unset it or set it to \"true\"", name, v)
		}
	}
	return nil
}

