package config

import (
	"strings"
	"testing"
)

func getter(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestTierIsNeverInferred(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"nothing set":       {},
		"blank":             {"ENVIRONMENT": "  "},
		"typo":              {"ENVIRONMENT": "prodution"},
		"unknown":           {"ENV": "qa"},
		"typo in a later":   {"ENVIRONMENT": "dev", "APP_ENV": "prd"},
		"conflicting kinds": {"ENVIRONMENT": "dev", "ENV": "production"},
	} {
		if tier, err := ResolveTier(getter(env)); err == nil {
			t.Errorf("%s: resolved to %q, it must fail to start", name, tier)
		}
	}
}

func TestAllowListedNamesResolve(t *testing.T) {
	for name, want := range map[string]Tier{"local": TierDeveloper, "DEV": TierDeveloper, "Development": TierDeveloper, "test": TierDeveloper,
		"staging": TierProtected, "stage": TierProtected, "Production": TierProtected, "prod": TierProtected} {
		for _, k := range []string{"ENVIRONMENT", "ENV", "APP_ENV"} {
			if got, err := ResolveTier(getter(map[string]string{k: name})); err != nil || got != want {
				t.Errorf("%s=%s: %q %v, want %q", k, name, got, err, want)
			}
		}
	}
	if got, err := ResolveTier(getter(map[string]string{"ENVIRONMENT": "prod", "ENV": "production"})); err != nil || got != TierProtected {
		t.Errorf("two names for the same kind must agree: %q %v", got, err)
	}
}

func TestProtectedRefusesPlainAndMissingRequiredLinks(t *testing.T) {
	plain := Link{Env: "ESIGNATURE_SERVICE_URL", URL: "http://esignature-integration-svc:8148"}
	gov := Link{Env: "GOVERNANCE_LOG_URL", URL: "", Required: true}
	err := CheckInternalLinks(TierProtected, false, plain, gov)
	if err == nil {
		t.Fatal("a plain link and a missing required link must be refused")
	}
	for _, want := range []string{"ESIGNATURE_SERVICE_URL is not https", "GOVERNANCE_LOG_URL is not set"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not say %q", err, want)
		}
	}
	for name, u := range map[string]string{"scheme case": "HTTP://x:1", "no host": "https://", "garbage": "::not a url"} {
		if CheckInternalLinks(TierProtected, false, Link{Env: "L", URL: u}) == nil {
			t.Errorf("%s: %q must be refused", name, u)
		}
	}
}

func TestProtectedAcceptsHTTPSAndAnUnsetOptionalLink(t *testing.T) {
	if err := CheckInternalLinks(TierProtected, false,
		Link{Env: "A", URL: "https://esignature-integration-svc:8452"}, Link{Env: "B", URL: ""},
		Link{Env: "GOVERNANCE_LOG_MTLS_URL", URL: "https://governance-svc:8453", Required: true}); err != nil {
		t.Fatalf("https, an unset optional link and a set required link must pass: %v", err)
	}
}

func TestDeveloperTierAllowsPlainHTTP(t *testing.T) {
	if err := CheckInternalLinks(TierDeveloper, false, Link{Env: "A", URL: "http://localhost:8148"}, Link{Env: "G", URL: "", Required: true}); err != nil {
		t.Fatalf("an explicit developer environment may use plain HTTP: %v", err)
	}
}

func TestTheOldOverrideNoLongerBypassesAnything(t *testing.T) {
	plain := Link{Env: "ESIGNATURE_SERVICE_URL", URL: "http://esignature-integration-svc:8148"}
	err := CheckInternalLinks(TierProtected, true, plain)
	if err == nil || !strings.Contains(err.Error(), RetiredPlaintextOverride) || !strings.Contains(err.Error(), "not https") {
		t.Fatalf("the override must neither bypass the check nor go unmentioned: %v", err)
	}
	if err := CheckInternalLinks(TierProtected, true); err == nil {
		t.Fatal("setting the retired override in a protected environment must stop startup even when every link is fine")
	}
}
