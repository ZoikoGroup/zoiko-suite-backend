package config

import "testing"

func TestLoadReadsFilingTrackerURL(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "test-region")
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("ENVIRONMENT", "dev")
	t.Setenv("FILING_TRACKER_URL", "http://filing-tracker-svc:8131")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.FilingTrackerURL != "http://filing-tracker-svc:8131" {
		t.Fatalf("FilingTrackerURL = %q: the LEG-10 permit connector would stay NOT_CONFIGURED", cfg.FilingTrackerURL)
	}
}

func TestFilingTrackerURLUnsetStaysEmpty(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "test-region")
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("ENVIRONMENT", "dev")
	t.Setenv("FILING_TRACKER_URL", "")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.FilingTrackerURL != "" {
		t.Fatalf("an unset FILING_TRACKER_URL must stay empty (NOT_CONFIGURED), got %q", cfg.FilingTrackerURL)
	}
}

func TestSplitActionsFlagIsStrict(t *testing.T) {
	for v, want := range map[string]bool{"": false, "false": false, "true": true} {
		t.Setenv("EVENT_RESIDENCY_REGION", "test-region")
		t.Setenv("ENVIRONMENT", "dev")
		t.Setenv("LEGAL_SPLIT_ACTIONS_ENFORCED", v)
		cfg, err := Load()
		if err != nil || cfg.SplitActionsEnforced != want {
			t.Fatalf("%q: got %v err %v, want %v", v, cfg, err, want)
		}
	}
	for _, v := range []string{"1", "TRUE", "True", "yes", "on", " true", "0"} {
		t.Setenv("EVENT_RESIDENCY_REGION", "test-region")
		t.Setenv("ENVIRONMENT", "dev")
		t.Setenv("LEGAL_SPLIT_ACTIONS_ENFORCED", v)
		if _, err := Load(); err == nil {
			t.Fatalf("%q must refuse startup", v)
		}
	}
}

func TestEventStrictPayloadDefaultsOffAndIsParsedStrictly(t *testing.T) {
	if _, err := parseStrictBool("EVENT_STRICT_PAYLOAD", ""); err != nil {
		t.Fatal(err)
	}
	if v, _ := parseStrictBool("EVENT_STRICT_PAYLOAD", ""); v {
		t.Fatal("must default to false")
	}
	if v, err := parseStrictBool("EVENT_STRICT_PAYLOAD", "true"); err != nil || !v {
		t.Fatal("true not read")
	}
	if _, err := parseStrictBool("EVENT_STRICT_PAYLOAD", "yes"); err == nil {
		t.Fatal("a value other than true/false must be refused")
	}
}
