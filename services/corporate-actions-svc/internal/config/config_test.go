package config

import (
	"reflect"
	"testing"
)

func TestParseWorkloadAllowList(t *testing.T) {
	ok := map[string][]string{
		"":                      nil,
		"   ":                   nil,
		"wl-a":                  {"wl-a"},
		" wl-a , wl-b ":         {"wl-a", "wl-b"},
		"wl-a,wl-b,wl-a, wl-b ": {"wl-a", "wl-b"},
	}
	for in, want := range ok {
		got, err := ParseWorkloadAllowList(in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%q: got %v, %v want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"a,,b", "a,", ",a", "a, ,b", ","} {
		if _, err := ParseWorkloadAllowList(in); err == nil {
			t.Fatalf("%q must be rejected", in)
		}
	}
}

func TestLoad_RegistryCallbackWorkloads(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "local")
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("REGISTRY_CALLBACK_WORKLOADS", "wl-a, wl-b,wl-a")
	c, err := Load()
	if err != nil || !reflect.DeepEqual(c.RegistryCallbackWorkloads, []string{"wl-a", "wl-b"}) {
		t.Fatalf("%v %v", c, err)
	}
	t.Setenv("REGISTRY_CALLBACK_WORKLOADS", "wl-a,,wl-b")
	if _, err := Load(); err == nil {
		t.Fatal("an empty token must fail startup")
	}
	t.Setenv("REGISTRY_CALLBACK_WORKLOADS", "")
	c, err = Load()
	if err != nil || len(c.RegistryCallbackWorkloads) != 0 {
		t.Fatalf("unset must load as empty: %v %v", c, err)
	}
}
