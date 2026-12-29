package main

// TR-17b1 (SPEC_DEVIATIONS B56): treasury's mTLS identity and its registry client.

import (
	"net/http"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"zoiko.io/treasury-svc/internal/config"
)

func TestTR17b1_MTLSIdentityWhenAnyPeerNeedsIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  config.Config
		want bool
	}{
		{"no mTLS peer", config.Config{TenantRegistryURL: "http://registry"}, false},
		{"authorization-svc only", config.Config{AuthzMTLSEnabled: true}, true},
		// FX_RATE_SOURCE_MODE off: the registry is still read for every FX exposure's functional currency.
		{"registry only, rate mode off", config.Config{TenantRegistryMTLSURL: "https://registry:8443", FXRateSourceMode: "off"}, true},
		{"both", config.Config{AuthzMTLSEnabled: true, TenantRegistryMTLSURL: "https://registry:8443"}, true},
	} {
		if got := mtlsIdentityNeeded(&tc.cfg); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestTR17b1_RegistryClient(t *testing.T) {
	transport := &http.Transport{}
	identity := &http.Client{Transport: transport, Timeout: 30 * time.Second}
	cfg := &config.Config{TenantRegistryURL: "http://registry:8080", TenantRegistryMTLSURL: "https://registry:8443", FXRateRegistryTimeout: 3 * time.Second}

	core, logs := observer.New(zap.WarnLevel)
	url, c := registryClient(cfg, identity, zap.New(core))
	if url != "https://registry:8443" || c.Transport != transport || c.Timeout != 3*time.Second || logs.Len() != 0 {
		t.Fatalf("mTLS: %s, same transport %v, timeout %s, warnings %d", url, c.Transport == transport, c.Timeout, logs.Len())
	}
	if c == identity || identity.Timeout != 30*time.Second {
		t.Fatalf("the identity's own client was changed: timeout %s", identity.Timeout)
	}

	for name, tc := range map[string]struct {
		cfg      *config.Config
		identity *http.Client
	}{
		"no mTLS URL":           {&config.Config{TenantRegistryURL: "http://registry:8080", FXRateRegistryTimeout: 3 * time.Second}, identity},
		"identity not provided": {cfg, nil},
	} {
		core, logs := observer.New(zap.WarnLevel)
		url, c := registryClient(tc.cfg, tc.identity, zap.New(core))
		if url != "http://registry:8080" || c.Transport == transport || c.Timeout != 3*time.Second || logs.Len() != 1 {
			t.Errorf("%s: %s, timeout %s, warnings %d", name, url, c.Timeout, logs.Len())
		}
	}
}
