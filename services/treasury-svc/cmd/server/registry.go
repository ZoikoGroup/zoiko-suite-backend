package main

import (
	"net/http"

	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/config"
)

// mtlsIdentityNeeded reports whether treasury's mTLS client identity is provisioned at startup: when any peer is reached
// over mTLS, authorization-svc (AUTHZ_MTLS_ENABLED) or tenant-entity-registry-svc (TENANT_REGISTRY_MTLS_URL). Every FX
// exposure reads the legal entity's functional currency from the registry (REF-01, TR-17b1, SPEC_DEVIATIONS B56), and
// REF-03 rates come from it when FX_RATE_SOURCE_MODE is registry, so the identity no longer depends on the rate mode.
func mtlsIdentityNeeded(cfg *config.Config) bool {
	return cfg.AuthzMTLSEnabled || cfg.TenantRegistryMTLSURL != ""
}

// registryClient is how tenant-entity-registry-svc is read, for REF-01 and REF-03 alike: over its mTLS listener with
// treasury's own identity when TENANT_REGISTRY_MTLS_URL is set and the identity was provisioned, else plain HTTP, which
// the registry's identity gate refuses outside local. Either way one read is bounded by FX_RATE_REGISTRY_TIMEOUT; the
// mTLS client is copied, so the timeout does not reach treasury's other mTLS calls.
func registryClient(cfg *config.Config, mtlsHTTPClient *http.Client, log *zap.Logger) (string, *http.Client) {
	if cfg.TenantRegistryMTLSURL != "" && mtlsHTTPClient != nil {
		clone := *mtlsHTTPClient
		clone.Timeout = cfg.FXRateRegistryTimeout
		return cfg.TenantRegistryMTLSURL, &clone
	}
	log.Warn("tenant-entity-registry-svc is read without an mTLS identity (FX exposure's functional currency, and exchange rates in registry mode); where its identity gate requires one every read is refused (set TENANT_REGISTRY_MTLS_URL and MTLS_BOOTSTRAP_TOKEN_PATH)")
	return cfg.TenantRegistryURL, &http.Client{Timeout: cfg.FXRateRegistryTimeout}
}
