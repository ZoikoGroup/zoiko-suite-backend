package config

import "testing"

func TestEventStrictPayloadDefaultsOffAndIsParsedStrictly(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "local")
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("EVENT_STRICT_PAYLOAD", "")
	c, err := Load()
	if err != nil || c.EventStrictPayload {
		t.Fatalf("must default to false: %v %+v", err, c)
	}
	t.Setenv("EVENT_STRICT_PAYLOAD", "true")
	if c, err = Load(); err != nil || !c.EventStrictPayload {
		t.Fatalf("true not read: %v", err)
	}
	t.Setenv("EVENT_STRICT_PAYLOAD", "yes")
	if _, err = Load(); err == nil {
		t.Fatal("a value other than true/false must be refused")
	}
}
