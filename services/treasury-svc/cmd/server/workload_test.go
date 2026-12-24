package main

// Tracker TR-05d4c: the wiring of TREASURY_WORKLOAD_IDENTITY.

import (
	"testing"

	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/clients"
	"zoiko.io/treasury-svc/internal/config"
	"zoiko.io/treasury-svc/internal/domain"
)

func TestTR05d4c_TheWorkloadIdentityIsWiredOnlyWhenOn(t *testing.T) {
	off := clients.NewTransferClients("http://x", "http://x", "http://x", "http://x", zap.NewNop())
	stop := startWorkloadIdentity(&config.Config{Workload: config.WorkloadConfig{ForwardTenants: []string{"t-a"}}}, off, zap.NewNop())
	stop()
	if off.ReturnCorrectionIdentity("t1") != domain.CorrectionIdentityForwarded {
		t.Fatal("off: not forwarded")
	}

	on := clients.NewTransferClients("http://x", "http://x", "http://x", "http://x", zap.NewNop())
	cfg := &config.Config{MTLSManagementServiceURL: "http://127.0.0.1:1", Workload: config.WorkloadConfig{Enabled: true, ClientID: "treasury-svc",
		TokenURL: "https://127.0.0.1:1/oauth2/token", LedgerURL: "https://127.0.0.1:1", IntercompanyURL: "https://127.0.0.1:1",
		ForwardTenants: []string{"t-legacy"}}}
	stop = startWorkloadIdentity(cfg, on, zap.NewNop())
	defer stop()
	if on.ReturnCorrectionIdentity("t1") != domain.CorrectionIdentityWorkload || on.ReturnCorrectionIdentity("t-legacy") != domain.CorrectionIdentityForwarded {
		t.Fatalf("on: %s / %s", on.ReturnCorrectionIdentity("t1"), on.ReturnCorrectionIdentity("t-legacy"))
	}
}
