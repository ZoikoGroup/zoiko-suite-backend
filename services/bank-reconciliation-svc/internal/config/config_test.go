package config

import (
	"testing"
	"time"
)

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

// BR-17i D6.2: the legacy completion mode and its deprecation date. Defaults change nothing; a typo stops startup.
func TestLoad_LegacyCompletion(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "uk")
	t.Setenv("BANKREC_LEGACY_COMPLETE_MODE", "")
	cfg, err := Load()
	if err != nil || cfg.LegacyCompleteMode != "allow" || !cfg.LegacyDeprecationAt.IsZero() {
		t.Fatalf("defaults: %+v %v", cfg, err)
	}
	for _, m := range []string{"allow", "guarded", "block"} {
		t.Setenv("BANKREC_LEGACY_COMPLETE_MODE", m)
		if cfg, err := Load(); err != nil || cfg.LegacyCompleteMode != m {
			t.Fatalf("%q: %v", m, err)
		}
	}
	for _, bad := range []string{"Block", "off", "deny"} {
		t.Setenv("BANKREC_LEGACY_COMPLETE_MODE", bad)
		if _, err := Load(); err == nil {
			t.Fatalf("mode %q must be refused", bad)
		}
	}
	t.Setenv("BANKREC_LEGACY_COMPLETE_MODE", "allow")
	t.Setenv("BANKREC_LEGACY_DEPRECATION_AT", "2027-01-15T00:00:00+02:00")
	cfg, err = Load()
	if err != nil || cfg.LegacyDeprecationAt.Unix() != 1799964000 {
		t.Fatalf("date: %v %v", cfg.LegacyDeprecationAt, err)
	}
	t.Setenv("BANKREC_LEGACY_DEPRECATION_AT", "15 Jan 2027")
	if _, err := Load(); err == nil {
		t.Fatal("a non-RFC 3339 date must be refused")
	}
}

// CTO directive D7: archive lookup is off unless explicitly enabled.
func TestLoad_IdempotencyArchiveLookup(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "uk")
	t.Setenv("BANKREC_IDEMPOTENCY_ARCHIVE_LOOKUP", "")
	if cfg, err := Load(); err != nil || cfg.IdempotencyArchiveLookup {
		t.Fatalf("default must be off: %+v %v", cfg, err)
	}
	t.Setenv("BANKREC_IDEMPOTENCY_ARCHIVE_LOOKUP", "true")
	if cfg, err := Load(); err != nil || !cfg.IdempotencyArchiveLookup {
		t.Fatalf("enabled: %+v %v", cfg, err)
	}
}

// CTO directive D4: the matching engine is off unless explicitly enabled.
func TestLoad_MatchingEngine(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "uk")
	t.Setenv("BANKREC_MATCHING_ENGINE", "")
	if cfg, err := Load(); err != nil || cfg.MatchingEngine {
		t.Fatalf("default must be off: %+v %v", cfg, err)
	}
	t.Setenv("BANKREC_MATCHING_ENGINE", "true")
	if cfg, err := Load(); err != nil || !cfg.MatchingEngine {
		t.Fatalf("enabled: %+v %v", cfg, err)
	}
}

func TestLoad_PaymentStatusServiceURL(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "uk")
	t.Setenv("PAYMENT_STATUS_SERVICE_URL", "")
	if cfg, err := Load(); err != nil || cfg.PaymentStatusServiceURL != "http://payment-status-svc:8163" {
		t.Fatalf("default: %+v %v", cfg.PaymentStatusServiceURL, err)
	}
	t.Setenv("PAYMENT_STATUS_SERVICE_URL", "http://ps:1")
	if cfg, err := Load(); err != nil || cfg.PaymentStatusServiceURL != "http://ps:1" {
		t.Fatalf("override: %+v %v", cfg.PaymentStatusServiceURL, err)
	}
}

// D7: the idempotency administration routes and the scheduled archiver are off unless configured.
func TestLoad_IdempotencyAdminAndArchiver(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "uk")
	for _, k := range []string{"BANKREC_IDEMPOTENCY_ADMIN", "BANKREC_IDEMPOTENCY_ARCHIVE_TENANTS", "BANKREC_IDEMPOTENCY_ARCHIVE_INTERVAL", "BANKREC_IDEMPOTENCY_ARCHIVE_AGE", "BANKREC_IDEMPOTENCY_ARCHIVE_BATCH"} {
		t.Setenv(k, "")
	}
	cfg, err := Load()
	if err != nil || cfg.IdempotencyAdmin || len(cfg.IdempotencyArchiveTenants) != 0 {
		t.Fatalf("default must be off: %+v %v", cfg, err)
	}
	if cfg.IdempotencyArchiveInterval != 24*time.Hour || cfg.IdempotencyArchiveAge != 720*time.Hour || cfg.IdempotencyArchiveBatch != 1000 {
		t.Fatalf("defaults: %v %v %d", cfg.IdempotencyArchiveInterval, cfg.IdempotencyArchiveAge, cfg.IdempotencyArchiveBatch)
	}
	t.Setenv("BANKREC_IDEMPOTENCY_ADMIN", "true")
	t.Setenv("BANKREC_IDEMPOTENCY_ARCHIVE_TENANTS", " a , ,b,")
	t.Setenv("BANKREC_IDEMPOTENCY_ARCHIVE_INTERVAL", "6h")
	t.Setenv("BANKREC_IDEMPOTENCY_ARCHIVE_AGE", "bogus") // unparsable: falls back to the default, never to zero
	cfg, err = Load()
	if err != nil || !cfg.IdempotencyAdmin || len(cfg.IdempotencyArchiveTenants) != 2 || cfg.IdempotencyArchiveTenants[1] != "b" ||
		cfg.IdempotencyArchiveInterval != 6*time.Hour || cfg.IdempotencyArchiveAge != 720*time.Hour {
		t.Fatalf("enabled: %+v %v", cfg, err)
	}
}
