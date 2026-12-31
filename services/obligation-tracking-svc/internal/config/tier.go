package config

import (
	"fmt"
	"strings"
)

// Tier is the kind of environment a service runs in. It is decided only by an explicit, allow-listed value of ENVIRONMENT
// (or ENV / APP_ENV): a missing, blank, misspelt or unknown value is not a tier and the service does not start. Nothing is
// inferred (directive S6, ZS-LEG-DEC-055; CTO round 2 Q11).
type Tier string

const (
	// TierDeveloper is local, dev, development or test.
	TierDeveloper Tier = "developer"
	// TierProtected is staging or production.
	TierProtected Tier = "protected"
)

var tierOf = map[string]Tier{
	"local": TierDeveloper, "dev": TierDeveloper, "development": TierDeveloper, "test": TierDeveloper,
	"staging": TierProtected, "stage": TierProtected, "production": TierProtected, "prod": TierProtected,
}

var envVars = []string{"ENVIRONMENT", "ENV", "APP_ENV"}

// ResolveTier reads the environment name through get. It never guesses: nothing set is an error, and so is any unlisted value.
func ResolveTier(get func(string) string) (Tier, error) {
	var tier Tier
	var setBy string
	for _, k := range envVars {
		raw := strings.TrimSpace(get(k))
		if raw == "" {
			continue
		}
		t, ok := tierOf[strings.ToLower(raw)]
		if !ok {
			return "", fmt.Errorf("%s=%q is not a recognised environment (local, dev, development, test, staging, stage, production, prod)", k, raw)
		}
		if tier != "" && tier != t {
			return "", fmt.Errorf("%s and %s name different kinds of environment", setBy, k)
		}
		tier, setBy = t, k
	}
	if tier == "" {
		return "", fmt.Errorf("the environment is not set: set ENVIRONMENT to one of local, dev, development, test, staging, stage, production, prod. The service does not assume a developer environment")
	}
	return tier, nil
}

// enforcedGates are switches that can no longer be turned off (directive S7). The variable is still read so an old
// deployment that sets a disabling value stops at startup instead of believing it has a bypass.
var enforcedGates = []string{
	"OBLIGATION_REQUIRE_EVIDENCE",
}

func checkEnforcedGates(getenv func(string) string) error {
	for _, name := range enforcedGates {
		if v := strings.TrimSpace(getenv(name)); v != "" && v != "true" {
			return fmt.Errorf("%s=%q: this gate is always enforced and cannot be turned off (directive S7); unset it or set it to \"true\"", name, v)
		}
	}
	return nil
}
