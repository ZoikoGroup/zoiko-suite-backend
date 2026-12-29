package config

import "testing"

// Tracker TR-05c4: TREASURY_TRANSFER_GATE_MODE is "enforce" by default, "off" only in ENV=local, and set to "enforce" (or
// a typo) it raises every entity's treasury gate to ENFORCE.
func TestTreasuryTransferGateMode(t *testing.T) {
	t.Setenv("CLOSE_SIGNING_KEY", "k")
	t.Setenv("TREASURY_TRANSFER_GATE_MODE", "off")
	for _, env := range []string{"production", "staging", "dev", "LOCAL "} {
		t.Setenv("ENV", env)
		if _, err := Load(); err == nil {
			t.Fatalf("ENV=%q accepted TREASURY_TRANSFER_GATE_MODE=off", env)
		}
	}
	t.Setenv("ENV", "local")
	if c, err := Load(); err != nil || c.TreasuryTransferGateMode != "off" || c.TreasuryTransferGateModeCeiling {
		t.Fatalf("local off: %+v %v", c, err)
	}
	t.Setenv("ENV", "production")
	t.Setenv("TREASURY_TRANSFER_GATE_MODE", "")
	if c, err := Load(); err != nil || c.TreasuryTransferGateMode != "enforce" || c.TreasuryTransferGateModeCeiling || c.TreasuryTransferGateModeInvalid {
		t.Fatalf("unset: %+v %v", c, err)
	}
	t.Setenv("TREASURY_TRANSFER_GATE_MODE", "enforce")
	if c, err := Load(); err != nil || c.TreasuryTransferGateMode != "enforce" || !c.TreasuryTransferGateModeCeiling {
		t.Fatalf("enforce raises: %+v %v", c, err)
	}
	t.Setenv("TREASURY_TRANSFER_GATE_MODE", "enforc")
	if c, err := Load(); err != nil || c.TreasuryTransferGateMode != "enforce" || !c.TreasuryTransferGateModeCeiling || !c.TreasuryTransferGateModeInvalid {
		t.Fatalf("a typo fails closed: %+v %v", c, err)
	}
}
