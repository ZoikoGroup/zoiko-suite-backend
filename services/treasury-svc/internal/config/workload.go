package config

import (
	"fmt"
	"net/url"
	"os"
	"strings"
)

// WorkloadConfig is how a return's correction (tracker TR-05d4c; SPEC_DEVIATIONS B48) and a settled transfer's journal
// and intercompany pair (TR-05b2; B50) reach general-ledger-svc and intercompany-accounting-svc (CTO directive
// ZS-FIN-CTO-003 Q12). One switch per tenant covers both.
//
//   - TREASURY_WORKLOAD_IDENTITY: "off" (default: the interim, the person's principal forwarded) or "on" (treasury's
//     own workload identity). Parsed strictly: a typo of a protection switch must not read as off.
//   - TREASURY_WORKLOAD_FORWARD_TENANTS: while on, the tenants still forwarded (comma separated; transitional, logged
//     on every use). Every other tenant is reached as the workload only, never falling back. "*" is refused: that is
//     "off", said plainly.
//   - IDENTITY_TOKEN_URL, LEDGER_WORKLOAD_URL, INTERCOMPANY_WORKLOAD_URL: identity-context's token endpoint and the
//     two workload ports, over mutual TLS (https only).
//   - WORKLOAD_CLIENT_ID: treasury's client at identity-context (default treasury-svc).
//
// While on, the certificate comes from mtls-management-svc (MTLS_MANAGEMENT_SERVICE_URL) with treasury's bootstrap
// token (MTLS_BOOTSTRAP_TOKEN_PATH, required outside local).
type WorkloadConfig struct {
	Enabled         bool
	ForwardTenants  []string
	TokenURL        string
	LedgerURL       string
	IntercompanyURL string
	ClientID        string
}

func loadWorkload(c *Config) error {
	raw := os.Getenv("TREASURY_WORKLOAD_IDENTITY")
	switch strings.TrimSpace(raw) {
	case "", "off":
	case "on":
		c.Workload.Enabled = true
	default:
		return fmt.Errorf("TREASURY_WORKLOAD_IDENTITY must be \"on\" or \"off\", got %q", raw)
	}
	seen := map[string]bool{}
	for _, t := range strings.Split(os.Getenv("TREASURY_WORKLOAD_FORWARD_TENANTS"), ",") {
		t = strings.TrimSpace(t)
		switch {
		case t == "" || seen[t]:
			continue
		case t == "*":
			return fmt.Errorf("TREASURY_WORKLOAD_FORWARD_TENANTS names tenants; to forward for every tenant set TREASURY_WORKLOAD_IDENTITY=off")
		}
		seen[t] = true
		c.Workload.ForwardTenants = append(c.Workload.ForwardTenants, t)
	}
	c.Workload.TokenURL = env("IDENTITY_TOKEN_URL", "https://identity-context-svc:8449/oauth2/token")
	c.Workload.LedgerURL = env("LEDGER_WORKLOAD_URL", "https://general-ledger-svc:8449")
	c.Workload.IntercompanyURL = env("INTERCOMPANY_WORKLOAD_URL", "https://intercompany-accounting-svc:8449")
	c.Workload.ClientID = strings.TrimSpace(env("WORKLOAD_CLIENT_ID", "treasury-svc"))
	if !c.Workload.Enabled {
		return nil
	}
	for name, v := range map[string]string{"IDENTITY_TOKEN_URL": c.Workload.TokenURL, "LEDGER_WORKLOAD_URL": c.Workload.LedgerURL,
		"INTERCOMPANY_WORKLOAD_URL": c.Workload.IntercompanyURL} {
		if u, err := url.Parse(v); err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("%s %q must be an https URL: treasury's workload identity is presented over mutual TLS", name, v)
		}
	}
	if c.Workload.ClientID == "" {
		return fmt.Errorf("WORKLOAD_CLIENT_ID must not be blank when TREASURY_WORKLOAD_IDENTITY=on")
	}
	if strings.TrimSpace(c.MTLSManagementServiceURL) == "" {
		return fmt.Errorf("TREASURY_WORKLOAD_IDENTITY=on needs MTLS_MANAGEMENT_SERVICE_URL: the workload certificate comes from mtls-management-svc")
	}
	if c.Env != "local" && strings.TrimSpace(c.MTLSBootstrapTokenPath) == "" {
		return fmt.Errorf("TREASURY_WORKLOAD_IDENTITY=on needs MTLS_BOOTSTRAP_TOKEN_PATH outside local: mtls-management-svc issues treasury's certificate only to its bootstrap token")
	}
	return nil
}
