package config

import (
	"fmt"
	"strings"
)

// Tier is the kind of environment the service runs in. It is decided only by an explicit, allow-listed value of
// ENVIRONMENT (or ENV / APP_ENV): a missing, blank, misspelt or unknown value is not a tier, and the service does not
// start. Nothing is inferred, so a deployment that forgot to set it cannot quietly run as a developer environment.
// Directive ZS-LEG-DEC-055 S6; same rule as contract-lifecycle-svc.
type Tier string

const (
	// TierDeveloper is local, dev, development or test: explicitly isolated tooling with no real data or credentials.
	TierDeveloper Tier = "developer"
	// TierProtected is staging or production: the production checks in Load apply.
	TierProtected Tier = "protected"
)

var tierOf = map[string]Tier{
	"local": TierDeveloper, "dev": TierDeveloper, "development": TierDeveloper, "test": TierDeveloper,
	"staging": TierProtected, "stage": TierProtected, "production": TierProtected, "prod": TierProtected,
}

// envVars are read in this order. Every one that is set must be allow-listed and they must agree on the tier.
var envVars = []string{"ENVIRONMENT", "ENV", "APP_ENV"}

// ResolveTier reads the environment name through get and returns its tier, or an error naming what is wrong. It never
// guesses: nothing set is an error, and so is any value that is not on the list.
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
		return "", fmt.Errorf("the environment is not set: set ENVIRONMENT (or ENV) to one of local, dev, development, test, staging, stage, production, prod. The service does not assume a developer environment")
	}
	return tier, nil
}
