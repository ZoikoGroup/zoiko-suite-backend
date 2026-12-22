package config

import (
	"fmt"
	"net/url"
	"strings"
)

// Tier is the kind of environment a service runs in. It is decided only by an explicit, allow-listed value of ENVIRONMENT
// (or ENV / APP_ENV): a missing, blank, misspelt or unknown value is not a tier, and the service does not start. Nothing is
// inferred, so a deployment that forgot to set it cannot quietly run as a developer environment (CTO round 2, Q11).
type Tier string

const (
	// TierDeveloper is local, dev, development or test: isolated development with no real data or credentials.
	TierDeveloper Tier = "developer"
	// TierProtected is staging or production: every privileged link must be https and every critical link must be set.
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
		return "", fmt.Errorf("the environment is not set: set ENVIRONMENT to one of local, dev, development, test, staging, stage, production, prod. The service does not assume a developer environment")
	}
	return tier, nil
}

// RetiredPlaintextOverride is the variable that used to allow plain HTTP outside a developer environment. It is no longer
// honoured: a service started with it set in a protected environment refuses to start, so the exception cannot linger unseen.
const RetiredPlaintextOverride = "ALLOW_INTERNAL_PLAINTEXT"

// Link is one outbound call to another service that carries a principal and a tenant as headers.
type Link struct {
	Env string // the environment variable that sets it, named in the refusal
	URL string
	// Required means the service cannot run in a protected environment without it (an audit link, for example).
	Required bool
}

// CheckInternalLinks decides whether a configuration may start. In a developer environment it allows anything. In a
// protected one it refuses a plain HTTP link, an unparseable link, a missing required link, and the retired override.
//
// Why: these links carry X-Principal-Id and X-Tenant-Id as plain headers, so anyone who can reach the port can speak as any
// principal (CTO directive 2026-12-18, P0). A https URL alone is not mutual authentication; the workload identity itself is
// a Security decision (round 2, Q11). This check only stops the plain and the missing.
func CheckInternalLinks(tier Tier, overrideSet bool, links ...Link) error {
	if tier != TierProtected {
		return nil
	}
	var problems []string
	if overrideSet {
		problems = append(problems, RetiredPlaintextOverride+" is set; it is no longer honoured outside a developer environment, remove it")
	}
	for _, l := range links {
		raw := strings.TrimSpace(l.URL)
		if raw == "" {
			if l.Required {
				problems = append(problems, l.Env+" is not set; this link is required outside a developer environment")
			}
			continue
		}
		u, err := url.Parse(raw)
		switch {
		case err != nil || u.Host == "":
			problems = append(problems, l.Env+" is not a valid URL")
		case !strings.EqualFold(u.Scheme, "https"):
			problems = append(problems, l.Env+" is not https: the link carries X-Principal-Id and X-Tenant-Id unauthenticated")
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("refusing to start in a protected environment: %s", strings.Join(problems, "; "))
}
