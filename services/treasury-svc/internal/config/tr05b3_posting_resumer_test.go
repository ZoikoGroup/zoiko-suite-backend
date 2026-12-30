package config

// Tracker TR-05b3 (SPEC_DEVIATIONS B51): the posting resumer's settings.

import (
	"strings"
	"testing"
	"time"
)

func TestTR05b3_TheResumersDefaults(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "uk")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	want := PostingResumerConfig{Enabled: true, Interval: 30 * time.Second, OverdueAfter: 24 * time.Hour, RetryBase: time.Minute, RetryMax: time.Hour}
	if c.PostingResumer != want {
		t.Fatalf("%+v", c.PostingResumer)
	}
}

func TestTR05b3_TheResumersSettings(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "uk")
	t.Setenv("TREASURY_POSTING_RESUMER", " off ")
	t.Setenv("TREASURY_POSTING_RESUMER_INTERVAL", "10s")
	t.Setenv("TREASURY_POSTING_OVERDUE_AFTER", "48h")
	t.Setenv("TREASURY_POSTING_RETRY_BASE", "5s")
	t.Setenv("TREASURY_POSTING_RETRY_MAX", "5s")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	want := PostingResumerConfig{Interval: 10 * time.Second, OverdueAfter: 48 * time.Hour, RetryBase: 5 * time.Second, RetryMax: 5 * time.Second}
	if c.PostingResumer != want {
		t.Fatalf("%+v", c.PostingResumer)
	}
	t.Setenv("TREASURY_POSTING_RESUMER", "on")
	if c, err := Load(); err != nil || !c.PostingResumer.Enabled {
		t.Fatalf("on: %+v %v", c, err)
	}
}

func TestTR05b3_BadResumerSettingsStopTheService(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"a typo of the switch": {"TREASURY_POSTING_RESUMER": "of"},
		"true for on":          {"TREASURY_POSTING_RESUMER": "true"},
		"no unit":              {"TREASURY_POSTING_OVERDUE_AFTER": "24"},
		"zero":                 {"TREASURY_POSTING_RESUMER_INTERVAL": "0s"},
		"under a second":       {"TREASURY_POSTING_RETRY_BASE": "999ms"},
		"negative":             {"TREASURY_POSTING_RETRY_MAX": "-1h"},
		"max under base":       {"TREASURY_POSTING_RETRY_BASE": "2h", "TREASURY_POSTING_RETRY_MAX": "1h"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("EVENT_RESIDENCY_REGION", "uk")
			for k, v := range env {
				t.Setenv(k, v)
			}
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), "TREASURY_POSTING") {
				t.Fatalf("%v", err)
			}
		})
	}
	t.Setenv("EVENT_RESIDENCY_REGION", "uk")
	t.Setenv("TREASURY_POSTING_RETRY_MAX", "1s")
	if _, err := Load(); err == nil {
		t.Fatal("a max under the default base was accepted")
	}
}
