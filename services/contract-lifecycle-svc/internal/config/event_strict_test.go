package config

import "testing"

func TestEventStrictPayloadDefaultsOffAndIsStrict(t *testing.T) {
	cfg, err := load(t, map[string]string{"ENVIRONMENT": "dev"})
	if err != nil || cfg.EventStrictPayload {
		t.Fatalf("default must be off: %+v %v", cfg, err)
	}
	cfg, err = load(t, map[string]string{"ENVIRONMENT": "dev", "EVENT_STRICT_PAYLOAD": "true"})
	if err != nil || !cfg.EventStrictPayload {
		t.Fatalf("true: %+v %v", cfg, err)
	}
	if _, err = load(t, map[string]string{"ENVIRONMENT": "dev", "EVENT_STRICT_PAYLOAD": "yes"}); err == nil {
		t.Fatal("any other value must refuse startup")
	}
}
