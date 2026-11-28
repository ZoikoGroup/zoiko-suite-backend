package config

import "testing"

// ACC-14 negative path 1, "hard close with unresolved bank break": the bank reconciliation blocker can be switched
// off only for local development.
func TestBankReconGateOffOnlyLocally(t *testing.T) {
	t.Setenv("CLOSE_SIGNING_KEY", "k")
	t.Setenv("BANK_RECON_GATE_MODE", "off")
	for _, env := range []string{"production", "staging", "dev", "LOCAL "} {
		t.Setenv("ENV", env)
		if _, err := Load(); err == nil {
			t.Fatalf("ENV=%q accepted BANK_RECON_GATE_MODE=off", env)
		}
	}
	t.Setenv("ENV", "local")
	if c, err := Load(); err != nil || c.BankReconGateMode != "off" {
		t.Fatalf("local: %+v %v", c, err)
	}
	t.Setenv("ENV", "production")
	t.Setenv("BANK_RECON_GATE_MODE", "")
	if c, err := Load(); err != nil || c.BankReconGateMode != "enforce" {
		t.Fatalf("enforced by default: %+v %v", c, err)
	}
}
