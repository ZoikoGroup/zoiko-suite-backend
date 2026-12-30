package config

// Tracker TR-05d4c: TREASURY_WORKLOAD_IDENTITY and what it needs.

import (
	"strings"
	"testing"
)

func workloadEnv(t *testing.T, kv ...string) {
	t.Helper()
	t.Setenv("EVENT_RESIDENCY_REGION", "uk")
	for _, k := range []string{"TREASURY_WORKLOAD_IDENTITY", "TREASURY_WORKLOAD_FORWARD_TENANTS", "IDENTITY_TOKEN_URL", "LEDGER_WORKLOAD_URL",
		"INTERCOMPANY_WORKLOAD_URL", "WORKLOAD_CLIENT_ID", "MTLS_MANAGEMENT_SERVICE_URL", "MTLS_BOOTSTRAP_TOKEN_PATH", "ENV"} {
		t.Setenv(k, "")
	}
	for i := 0; i+1 < len(kv); i += 2 {
		t.Setenv(kv[i], kv[i+1])
	}
}

func TestTR05d4c_TheWorkloadIdentityIsOffUntilTurnedOn(t *testing.T) {
	workloadEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	w := cfg.Workload
	if w.Enabled || len(w.ForwardTenants) != 0 || w.ClientID != "treasury-svc" || w.TokenURL != "https://identity-context-svc:8449/oauth2/token" ||
		w.LedgerURL != "https://general-ledger-svc:8449" || w.IntercompanyURL != "https://intercompany-accounting-svc:8449" {
		t.Fatalf("%+v", w)
	}
	workloadEnv(t, "TREASURY_WORKLOAD_IDENTITY", "off")
	if cfg, err := Load(); err != nil || cfg.Workload.Enabled {
		t.Fatalf("off: %v", err)
	}
}

func TestTR05d4c_OnWithItsCertificateAndTransitionalTenants(t *testing.T) {
	workloadEnv(t, "TREASURY_WORKLOAD_IDENTITY", "on", "ENV", "production", "MTLS_BOOTSTRAP_TOKEN_PATH", "/run/secrets/treasury-mtls",
		"TREASURY_WORKLOAD_FORWARD_TENANTS", " t-a, ,t-b,t-a ")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Workload.Enabled || strings.Join(cfg.Workload.ForwardTenants, ",") != "t-a,t-b" {
		t.Fatalf("%+v", cfg.Workload)
	}
	// Local runs without a bootstrap token.
	workloadEnv(t, "TREASURY_WORKLOAD_IDENTITY", "on")
	if _, err := Load(); err != nil {
		t.Fatalf("local: %v", err)
	}
}

func TestTR05d4c_AMisconfiguredWorkloadIdentityRefusesToStart(t *testing.T) {
	for name, tc := range map[string]struct {
		kv   []string
		want string
	}{
		"a typo":                           {[]string{"TREASURY_WORKLOAD_IDENTITY", "true"}, "must be \"on\" or \"off\""},
		"capitalised":                      {[]string{"TREASURY_WORKLOAD_IDENTITY", "On"}, "must be \"on\" or \"off\""},
		"every tenant forwarded":           {[]string{"TREASURY_WORKLOAD_FORWARD_TENANTS", "t-a,*"}, "TREASURY_WORKLOAD_IDENTITY=off"},
		"a plaintext token endpoint":       {[]string{"TREASURY_WORKLOAD_IDENTITY", "on", "IDENTITY_TOKEN_URL", "http://identity-context-svc:8080/oauth2/token"}, "IDENTITY_TOKEN_URL"},
		"a plaintext ledger port":          {[]string{"TREASURY_WORKLOAD_IDENTITY", "on", "LEDGER_WORKLOAD_URL", "http://general-ledger-svc:8098"}, "LEDGER_WORKLOAD_URL"},
		"no intercompany host":             {[]string{"TREASURY_WORKLOAD_IDENTITY", "on", "INTERCOMPANY_WORKLOAD_URL", "https://"}, "INTERCOMPANY_WORKLOAD_URL"},
		"a blank client":                   {[]string{"TREASURY_WORKLOAD_IDENTITY", "on", "WORKLOAD_CLIENT_ID", "  "}, "WORKLOAD_CLIENT_ID"},
		"no bootstrap token outside local": {[]string{"TREASURY_WORKLOAD_IDENTITY", "on", "ENV", "production"}, "MTLS_BOOTSTRAP_TOKEN_PATH"},
	} {
		t.Run(name, func(t *testing.T) {
			workloadEnv(t, tc.kv...)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%v, want %q", err, tc.want)
			}
		})
	}
	// MTLS_MANAGEMENT_SERVICE_URL has a default; an explicitly blank one cannot be set through env(), so the check is
	// exercised directly.
	c := &Config{Env: "local"}
	c.Workload.Enabled = true
	t.Setenv("TREASURY_WORKLOAD_IDENTITY", "on")
	if err := loadWorkload(c); err == nil || !strings.Contains(err.Error(), "MTLS_MANAGEMENT_SERVICE_URL") {
		t.Fatalf("no management URL: %v", err)
	}
}
