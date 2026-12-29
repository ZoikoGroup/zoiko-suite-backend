package main

import (
	"context"
	"time"

	"go.uber.org/zap"

	"zoiko.io/identity-envelope/mtlsclient"
	"zoiko.io/treasury-svc/internal/clients"
	"zoiko.io/treasury-svc/internal/config"
	"zoiko.io/treasury-svc/internal/workloadid"
)

// workloadCallTimeout bounds one call over the workload path (token request or downstream call).
const workloadCallTimeout = 5 * time.Second

// startWorkloadIdentity sends return corrections (tracker TR-05d4c, SPEC_DEVIATIONS B48) and a settled transfer's
// journal and pair (TR-05b2, B50) as treasury's own workload when TREASURY_WORKLOAD_IDENTITY=on. The certificate is
// provisioned in the background and renewed in place; until it is issued, a correction stays CORRECTION_PENDING
// (WORKLOAD_IDENTITY_UNAVAILABLE) and a transfer's journal stays held (503 workload_identity_unavailable) rather than the
// service failing to start or the call being forwarded. The returned stop ends the renewal.
func startWorkloadIdentity(cfg *config.Config, tc *clients.TransferClients, log *zap.Logger) (stop func()) {
	w := cfg.Workload
	if !w.Enabled {
		if len(w.ForwardTenants) > 0 {
			log.Warn("TREASURY_WORKLOAD_FORWARD_TENANTS is set but TREASURY_WORKLOAD_IDENTITY is off: every tenant forwards")
		}
		log.Warn("return corrections and settled transfers' journals and pairs forward the person's principal to general-ledger-svc and intercompany-accounting-svc (TREASURY_WORKLOAD_IDENTITY=off; interim, ZS-FIN-CTO-003 Q12)")
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	identity := mtlsclient.Start(ctx, mtlsclient.Options{
		ServiceName:        "treasury-svc",
		ManagementURL:      cfg.MTLSManagementServiceURL,
		BootstrapTokenPath: cfg.MTLSBootstrapTokenPath,
	}, log)
	hc := identity.HTTPClient(workloadCallTimeout)
	tc.WithWorkloadIdentity(clients.WorkloadIdentity{
		Tokens:          workloadid.New(w.TokenURL, w.ClientID, hc),
		HTTP:            hc,
		LedgerURL:       w.LedgerURL,
		IntercompanyURL: w.IntercompanyURL,
		ForwardTenants:  w.ForwardTenants,
	})
	log.Info("return corrections and settled transfers' journals and pairs reach general-ledger-svc and intercompany-accounting-svc as treasury's workload",
		zap.String("token_url", w.TokenURL), zap.String("ledger_url", w.LedgerURL), zap.String("intercompany_url", w.IntercompanyURL))
	if len(w.ForwardTenants) > 0 {
		log.Warn("tenants still forwarding the person's principal for return corrections and transfer journals (transitional; empty the list once each is enrolled)",
			zap.Strings("tenants", w.ForwardTenants))
	}
	return cancel
}
