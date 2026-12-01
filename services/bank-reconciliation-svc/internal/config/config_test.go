package config

import "testing"

// BR-11b: BANK_SIDE_SOURCE picks where the BANK side comes from. Unset means
// legacy; only "legacy" and "bnk03" are accepted, anything else (including a
// near-miss spelling) stops startup rather than silently picking a source.
func TestLoad_BankSideSource(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "uk")
	for in, want := range map[string]string{"": "legacy", "legacy": "legacy", "bnk03": "bnk03"} {
		t.Setenv("BANK_SIDE_SOURCE", in)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("BANK_SIDE_SOURCE=%q: %v", in, err)
		}
		if cfg.BankSideSource != want {
			t.Fatalf("BANK_SIDE_SOURCE=%q: got %q, want %q", in, cfg.BankSideSource, want)
		}
	}
	for _, bad := range []string{"BNK03", "BNK-03", "bnk-03", "both", " bnk03"} {
		t.Setenv("BANK_SIDE_SOURCE", bad)
		if _, err := Load(); err == nil {
			t.Fatalf("BANK_SIDE_SOURCE=%q must be refused at startup", bad)
		}
	}
}
