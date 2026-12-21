package config

import (
	"fmt"
	"net/url"
	"os"
	"strings"
)

// Link is one outbound call to another service that carries a principal and a tenant as headers.
type Link struct {
	Env string // the environment variable that sets it, named in the refusal
	URL string
}

// AllowPlaintextEnv is the one explicit override. It is read as "true" and nothing else, and a service that honours
// it says so at startup.
const AllowPlaintextEnv = "ALLOW_INTERNAL_PLAINTEXT"

// PlaintextLinks returns the links that would send a request over plain HTTP. An empty URL is not a link (the service
// treats it as NOT_CONFIGURED), so it is not reported.
func PlaintextLinks(links ...Link) []Link {
	var out []Link
	for _, l := range links {
		u, err := url.Parse(strings.TrimSpace(l.URL))
		if l.URL == "" || err != nil {
			continue
		}
		if strings.EqualFold(u.Scheme, "http") {
			out = append(out, l)
		}
	}
	return out
}

// CheckInternalLinks refuses startup when, outside a developer environment, a link that carries the caller's identity
// as plain headers is configured over plain HTTP.
//
// Why: contract-lifecycle-svc trusts X-Tenant-Id / X-Principal-Id on the contract-to-signature link, so anyone who can
// reach the port can speak as any principal (CTO directive 2026-12-18, P0). The mechanism that replaces it is mutual TLS
// with workload identity (docs/MTLS_INTERNAL_LINKS_DESIGN.md). Until that is built the link is allowed only locally,
// or by the explicit override, which is loud and temporary.
func CheckInternalLinks(local bool, allowPlaintext bool, links ...Link) error {
	plain := PlaintextLinks(links...)
	if len(plain) == 0 || local {
		return nil
	}
	if allowPlaintext {
		return nil
	}
	names := make([]string, 0, len(plain))
	for _, l := range plain {
		names = append(names, l.Env)
	}
	return fmt.Errorf("%s is plain HTTP outside a developer environment: the link carries X-Principal-Id and X-Tenant-Id unauthenticated. Use an https:// workload-authenticated URL, or set %s=true as a recorded, temporary exception", strings.Join(names, ", "), AllowPlaintextEnv)
}

// PlaintextAllowed reports the override, so main can log it.
func PlaintextAllowed(get func(string) string) bool { return get(AllowPlaintextEnv) == "true" }

// Environment reports whether ENVIRONMENT (or ENV / APP_ENV) names a developer tier. It mirrors
// identity-envelope's LocalEnvironment on purpose, so one ENV value governs both; the root package is not imported
// because it pulls in a JWT dependency this service does not otherwise carry.
func Environment() bool {
	for _, k := range []string{"ENVIRONMENT", "ENV", "APP_ENV"} {
		switch strings.ToLower(strings.TrimSpace(os.Getenv(k))) {
		case "local", "dev", "development", "test":
			return true
		case "":
			continue
		default:
			return false
		}
	}
	return true
}
