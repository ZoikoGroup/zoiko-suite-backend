package main

import (
	"os"
	"strings"

	"go.uber.org/zap"
)

// loadMTLSBootstrapToken reads this service's mTLS self-provisioning token from a file (a mounted secret; see
// deployments/docker-compose.yml's mtls-bootstrap-keygen) rather than an environment variable, so the value never
// appears in `docker inspect` or process listings. Returns "" when unset or unreadable; mtls-management-svc then
// refuses the provisioning and the service does not start.
func loadMTLSBootstrapToken(path string, log *zap.Logger) string {
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		log.Warn("failed to read mtls bootstrap token file", zap.String("path", path), zap.Error(err))
		return ""
	}
	return strings.TrimSpace(string(data))
}
