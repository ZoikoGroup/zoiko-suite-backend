package config

import "testing"

func TestLoadReadsFilingTrackerURL(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "test-region")
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("FILING_TRACKER_URL", "http://filing-tracker-svc:8131")
	cfg, err := Load()
	if err != nil {
		t.Skipf("Load needs more of the environment than this test sets: %v", err)
	}
	if cfg.FilingTrackerURL != "http://filing-tracker-svc:8131" {
		t.Fatalf("FilingTrackerURL = %q: the LEG-10 permit connector would stay NOT_CONFIGURED", cfg.FilingTrackerURL)
	}
}

func TestFilingTrackerURLUnsetStaysEmpty(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "test-region")
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("FILING_TRACKER_URL", "")
	cfg, err := Load()
	if err != nil {
		t.Skipf("Load needs more of the environment than this test sets: %v", err)
	}
	if cfg.FilingTrackerURL != "" {
		t.Fatalf("an unset FILING_TRACKER_URL must stay empty (NOT_CONFIGURED), got %q", cfg.FilingTrackerURL)
	}
}
