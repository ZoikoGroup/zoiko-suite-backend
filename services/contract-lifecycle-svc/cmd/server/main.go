package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
	"zoiko.io/identity-envelope/mtlsclient"

	"zoiko.io/contract-lifecycle-svc/internal/authz"
	"zoiko.io/contract-lifecycle-svc/internal/clauses"
	"zoiko.io/contract-lifecycle-svc/internal/config"
	"zoiko.io/contract-lifecycle-svc/internal/containment"
	svcenvelope "zoiko.io/contract-lifecycle-svc/internal/envelope"
	"zoiko.io/contract-lifecycle-svc/internal/events"
	"zoiko.io/contract-lifecycle-svc/internal/boardresolutions"
	"zoiko.io/contract-lifecycle-svc/internal/evidencemanifest"
	"zoiko.io/contract-lifecycle-svc/internal/expiry"
	"zoiko.io/contract-lifecycle-svc/internal/esign"
	"zoiko.io/contract-lifecycle-svc/internal/jurisdictions"
	"zoiko.io/contract-lifecycle-svc/internal/obligations"
	"zoiko.io/contract-lifecycle-svc/internal/retention"
	"zoiko.io/contract-lifecycle-svc/internal/purchaseorders"
	"zoiko.io/contract-lifecycle-svc/internal/governancelog"
	"zoiko.io/contract-lifecycle-svc/internal/handler"
	"zoiko.io/contract-lifecycle-svc/internal/health"
	"zoiko.io/contract-lifecycle-svc/internal/idempotency"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
	"zoiko.io/contract-lifecycle-svc/internal/mtls"
	"zoiko.io/contract-lifecycle-svc/internal/outbox"
	"zoiko.io/contract-lifecycle-svc/internal/packregistry"
	"zoiko.io/contract-lifecycle-svc/internal/store"
	"zoiko.io/contract-lifecycle-svc/internal/vault"
	"zoiko.io/contract-lifecycle-svc/internal/telemetry"
)

func main() {
	logger, err := telemetry.NewLogger("contract-lifecycle-svc")
	if err != nil {
		fmt.Printf("failed to initialize logger: %v\n", err)
		os.Exit(1)
	}
	defer func() { _ = logger.Sync() }()

	cfg, err := config.Load()
	if err != nil {
		logger.Fatal("failed to load config", zap.Error(err))
	}
	events.SetResidencyRegion(cfg.EventResidencyRegion)
	events.SetStrictPayload(cfg.EventStrictPayload)
	logger.Info("legal event payload validation", zap.Bool("event_strict_payload", cfg.EventStrictPayload))
	logger.Info("environment resolved", zap.String("tier", string(cfg.Tier)))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var pool *pgxpool.Pool
	poolCfg, err := pgxpool.ParseConfig(cfg.DSN())
	if err != nil {
		logger.Fatal("failed to parse db pool config", zap.Error(err))
	}
	poolCfg.MaxConns = 20
	poolCfg.MinConns = 2
	poolCfg.MaxConnLifetime = 30 * time.Minute
	poolCfg.MaxConnIdleTime = 5 * time.Minute
	poolCfg.HealthCheckPeriod = 1 * time.Minute
	pool, err = pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		logger.Warn("unable to connect to database on startup", zap.Error(err))
	} else {
		logger.Info("connected to postgres database")
	}

	pgStore := store.NewPgStore(pool)
	brokers := strings.Split(cfg.KafkaBrokers, ",")
	publisher := events.NewKafkaPublisher(brokers, cfg.KafkaEventsTopic, logger)
	var authzClient *authz.Client
	if cfg.AuthzMTLSEnabled {
		mtlsHTTPClient, err := mtls.NewClientHTTPClient(context.Background(), cfg.MTLSManagementServiceURL, "contract-lifecycle-svc", "00000000-0000-0000-0000-00000000f001")
		if err != nil {
			logger.Fatal("mtls: failed to provision client identity", zap.Error(err))
		}
		authzClient = authz.NewClientWithHTTPClient(cfg.AuthzMTLSURL, mtlsHTTPClient)
	} else {
		authzClient = authz.NewClient(cfg.AuthzServiceURL)
	}
	// Decision-log reads (D2-2.F07): over mTLS as this service's workload,
	// reading as its own principal, when GOVERNANCE_LOG_MTLS_URL is set. The
	// certificate is provisioned in the background and renewed; until it is,
	// a verification fails closed (activation refused, retryable).
	var governanceLogClient *governancelog.Client
	if cfg.GovernanceLogMTLSURL != "" {
		identity := mtlsclient.Start(context.Background(), mtlsclient.Options{
			ServiceName:        "contract-lifecycle-svc",
			ManagementURL:      cfg.MTLSManagementServiceURL,
			BootstrapTokenPath: cfg.MTLSBootstrapTokenPath,
		}, logger)
		governanceLogClient = governancelog.NewClientWithHTTPClient(cfg.GovernanceLogMTLSURL, identity.HTTPClient(5*time.Second), cfg.GovernanceLogPrincipalID)
		logger.Info("governance decision log reads over mTLS",
			zap.String("url", cfg.GovernanceLogMTLSURL), zap.String("principal", cfg.GovernanceLogPrincipalID))
	} else {
		governanceLogClient = governancelog.NewClient(cfg.GovernanceLogURL)
		logger.Warn("GOVERNANCE_LOG_MTLS_URL unset: decision-log reads use plain HTTP, which a decision log running IDENTITY_VERIFY=require refuses",
			zap.String("url", cfg.GovernanceLogURL))
	}

	handler.SetRequireExpectedVersion(cfg.RequireExpectedVersion)
	h := handler.New(pgStore, authzClient, governanceLogClient, logger).
		WithSignerAuthority(authzClient, cfg.SignerRequireAuthorityLimit).
		WithSignatureEvidence(esign.NewClient(cfg.ESignatureServiceURL), cfg.RequireCompletedSignature).
		WithObligations(obligations.NewClient(cfg.ObligationServiceURL)).
		WithJurisdictions(jurisdictions.NewClient(cfg.JurisdictionRulesURL)).
		WithLifecycleExt(pgStore).
		WithJurisdictionProfiles(pgStore).
		WithExecution(pgStore).
		WithHistoricalEvidence(pgStore).
		WithAuthorityProfiles(pgStore, cfg.RequireAuthorityProfile).
		WithClauses(clauses.NewClient(cfg.ClauseTemplateURL)).
		WithReferenceChecks(clauses.NewClient(cfg.ClauseTemplateURL), vault.NewClient(cfg.DocumentVaultURL)).
		WithEvidenceManifest(evidencemanifest.NewClient(cfg.EvidenceManifestURL), cfg.RequireContractEvidenceManifest, cfg.RequireMatterEvidenceManifest).
		WithPurchaseOrders(purchaseorders.NewClient(cfg.PurchaseOrderServiceURL)).
		WithBoardResolutions(boardresolutions.NewClient(cfg.BoardResolutionsURL), cfg.RequireVerifiedBoardResolution).
		WithRequireApprovedVariation(cfg.RequireApprovedVariation).
		WithContainment(containment.NewStore(pool))

	// Transactional outbox relay: delivers the events each store write
	// committed into outbox_events, retrying until Kafka accepts them.
	relayCtx, stopRelay := context.WithCancel(context.Background())
	defer stopRelay()
	if pool != nil {
		rs := cfg.Relay
		go outbox.NewRelay(pool, publisher, rs.Interval, rs.BatchSize, logger).
			WithBackoff(rs.BaseBackoff, rs.MaxBackoff).WithLease(rs.Lease).
			WithPublishTimeout(rs.PublishTimeout).WithTripAfter(rs.TripAfter).Start(relayCtx)
		// Moves EFFECTIVE, non-renewing contracts past their end date to EXPIRED (not while a live legal matter names them).
		go expiry.New(pgStore, logger).Run(relayCtx)
		// Announces contracts whose renewal notice date has come (once per end date). Events only.
		go expiry.NewRenewalNotices(pgStore, logger).Run(relayCtx)
		// Announces IP renewal-due and date-expired notices. Events only: it never changes a status.
		go expiry.NewIPDates(pgStore, logger).Run(relayCtx)
		// Flags IP territory gaps, encumbrances and licences that need a reviewer. Events only.
		go expiry.NewIPReviews(pgStore, logger).Run(relayCtx)
		// F6: alerts (never releases) when an ENGAGED containment switch passes its review deadline. Events and audit only.
		go runContainmentOverdueSweep(relayCtx, containment.NewStore(pool).WithOverdueRepeat(cfg.ReviewOverdueRepeat), expiry.Interval, logger)
		// F6: early warning before the review deadline. Default off (CONTAINMENT_REVIEW_DUE_SOON_ENABLED). Events and audit only.
		if cfg.ReviewDueSoon.Enabled {
			logger.Info("containment review-due-soon alert enabled", zap.Duration("window", cfg.ReviewDueSoon.Window), zap.Bool("window_is_unapproved_proposal", cfg.ReviewDueSoon.WindowIsProposal))
			go runContainmentDueSoonSweep(relayCtx, containment.NewStore(pool), cfg.ReviewDueSoon.Window, expiry.Interval, logger)
		}
	}

	r := chi.NewRouter()
	r.Use(chimiddleware.RequestID)
	r.Use(chimiddleware.RealIP)
	r.Use(chimiddleware.Recoverer)
	r.Use(middleware.TenantContextMiddleware)

	// Canonical Service Input Contract (ZS-ARCH-SVC-001 v2.0 §4). Runs after
	// Recoverer and telemetry so a refusal is still traced, and ahead of every
	// handler so no request reaches business logic without a resolved tenant,
	// actor, correlation and — on material writes — an idempotency key.
	// Enforcement mode: ZS_ENVELOPE_ENFORCEMENT (default write-strict).
	r.Use(envelopeMiddleware(svcenvelope.DefaultReporter()))

	// Replay protection for material writes: a retried POST/PUT with the same
	// Idempotency-Key gets the first answer instead of running twice. Placed after
	// the envelope middleware, which guarantees the key and tenant are present.
	r.Use(idempotency.Middleware(idempotency.NewPgStore(pool), logger))

	r.Get("/healthz", health.HealthzHandler)
	r.Get("/readyz", health.ReadyzHandler(pool))

	handler.RegisterRoutes(r, h)
	handler.RegisterLifecycleExtRoutes(r, h)
	handler.RegisterExecutionPolicyRoutes(r, h)
	handler.RegisterContainmentRoutes(r, h)

	// Governed redrive of quarantined outbox events (Q16): list, single requeue, scoped redrive, maker-checker for bulk.
	redriveCfg, err := handler.RedriveConfigFromEnv()
	if err != nil {
		logger.Fatal("invalid outbox redrive configuration", zap.Error(err))
	}
	handler.RegisterOutboxRedriveRoutes(r, handler.NewOutboxRedriveHandler(authzClient, pgStore, logger, redriveCfg))
	matterH := handler.NewMatterHandler(h, pgStore, retention.NewClient(cfg.RetentionRegistryURL)).
		WithCloseBlockers(cfg.MatterCloseBlockers)
	handler.RegisterMatterRoutes(r, matterH)
	handler.RegisterMatterStateRoutes(r, handler.NewMatterStateHandler(matterH, pgStore))
	handler.RegisterMatterWorkRoutes(r, handler.NewMatterWorkHandler(matterH, pgStore))
	ipH := handler.NewIPHandler(h, pgStore)
	handler.RegisterIPRoutes(r, ipH)
	handler.RegisterIPLeadRoutes(r, handler.NewIPLeadHandler(h, pgStore))
	handler.RegisterIPFeeRoutes(r, handler.NewIPFeeHandler(ipH, pgStore))
	handler.RegisterIPModelRoutes(r, handler.NewIPModelHandler(ipH, pgStore))
	handler.RegisterIPBackfillRoutes(r, handler.NewIPBackfillHandler(ipH, pgStore))
	handler.RegisterIPReviewRoutes(r, handler.NewIPReviewHandler(ipH, pgStore, pgStore).WithPackVerifier(packregistry.New(cfg.PackLookupURL)))

	srv := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      r,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		logger.Info("starting contract-lifecycle-svc", zap.String("port", cfg.Port))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatal("server ListenAndServe error", zap.Error(err))
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	logger.Info("shutting down contract-lifecycle-svc gracefully...")
	stopRelay()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("server shutdown forced", zap.Error(err))
	}
	if pool != nil {
		pool.Close()
	}
	logger.Info("server stopped cleanly")
}

// runContainmentOverdueSweep emits one review-overdue event for every ENGAGED containment switch (per-entity and tenant-wide)
// past its review deadline, once at start and then every interval. It only alerts: an overdue switch keeps blocking until an
// evidenced restore. A failed pass is logged and retried on the next tick.
func runContainmentOverdueSweep(ctx context.Context, st *containment.Store, every time.Duration, logger *zap.Logger) {
	pass := func() {
		n, err := st.SweepOverdueReviews(ctx, time.Now(), containment.DefaultScanPageSize)
		if err != nil {
			if ctx.Err() == nil {
				logger.Error("containment review-overdue sweep failed", zap.Error(err))
			}
			return
		}
		if n > 0 {
			logger.Warn("containment switches past their review deadline (still blocking)", zap.Int("count", n))
		}
	}
	pass()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pass()
		}
	}
}

// runContainmentDueSoonSweep emits one review-due-soon event for every ENGAGED containment switch (per-entity and tenant-wide)
// whose review deadline falls inside window, once at start and then every interval. It only alerts: it never releases,
// restores or changes a switch, and a switch is announced once however many ticks it stays inside the window.
func runContainmentDueSoonSweep(ctx context.Context, st *containment.Store, window, every time.Duration, logger *zap.Logger) {
	pass := func() {
		n, err := st.SweepReviewDueSoon(ctx, time.Now(), window, containment.DefaultScanPageSize)
		if err != nil {
			if ctx.Err() == nil {
				logger.Error("containment review-due-soon sweep failed", zap.Error(err))
			}
			return
		}
		if n > 0 {
			logger.Warn("containment switches due for review soon (still blocking)", zap.Int("count", n))
		}
	}
	pass()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pass()
		}
	}
}
