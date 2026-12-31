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

	"zoiko.io/corporate-actions-svc/internal/authz"
	"zoiko.io/corporate-actions-svc/internal/boardresolutions"
	"zoiko.io/corporate-actions-svc/internal/callbackauth"
	"zoiko.io/corporate-actions-svc/internal/config"
	"zoiko.io/corporate-actions-svc/internal/containment"
	svcenvelope "zoiko.io/corporate-actions-svc/internal/envelope"
	"zoiko.io/corporate-actions-svc/internal/events"
	"zoiko.io/corporate-actions-svc/internal/evidencereq"
	"zoiko.io/corporate-actions-svc/internal/handler"
	"zoiko.io/corporate-actions-svc/internal/health"
	"zoiko.io/corporate-actions-svc/internal/idempotency"
	"zoiko.io/corporate-actions-svc/internal/middleware"
	"zoiko.io/corporate-actions-svc/internal/mtls"
	"zoiko.io/corporate-actions-svc/internal/officersweep"
	"zoiko.io/corporate-actions-svc/internal/outbox"
	"zoiko.io/corporate-actions-svc/internal/recordchecks"
	"zoiko.io/corporate-actions-svc/internal/retention"
	"zoiko.io/corporate-actions-svc/internal/store"
	"zoiko.io/corporate-actions-svc/internal/telemetry"
	"zoiko.io/corporate-actions-svc/internal/vault"
)

func main() {
	logger, err := telemetry.NewLogger("corporate-actions-svc")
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
		mtlsHTTPClient, err := mtls.NewClientHTTPClient(context.Background(), cfg.MTLSManagementServiceURL, "corporate-actions-svc", "00000000-0000-0000-0000-00000000f001")
		if err != nil {
			logger.Fatal("mtls: failed to provision client identity", zap.Error(err))
		}
		authzClient = authz.NewClientWithHTTPClient(cfg.AuthzMTLSURL, mtlsHTTPClient)
	} else {
		authzClient = authz.NewClient(cfg.AuthzServiceURL)
	}
	evidenceReqClient := evidencereq.NewClient(cfg.EvidenceReqURL).WithLogger(logger)

	resolutionClient := boardresolutions.NewClient(cfg.BoardResolutionsURL)
	h := handler.New(pgStore, authzClient, evidenceReqClient, resolutionClient, logger).
		WithContainment(containment.NewStore(pool)).
		WithCapTableGate(handler.CapTableGateConfig{Enforce: cfg.CapTableGate.Require, ActionTypes: cfg.CapTableGate.ActionTypes, MaxAge: cfg.CapTableGate.MaxAge})
	if cfg.CapTableGate.MaxAgeUnlimited() {
		logger.Warn("CAP_TABLE_CERTIFICATION_MAX_AGE=NONE: no maximum certification age is applied (accepted only in the developer tier)", zap.String("tier", string(cfg.Tier)))
	}
	logger.Info("cap table certification gate", zap.Bool("enforcing", cfg.CapTableGate.Require), zap.Strings("action_types", cfg.CapTableGate.ActionTypes), zap.Duration("max_age", cfg.CapTableGate.MaxAge), zap.Bool("max_age_decided", cfg.CapTableGate.MaxAgeDecided))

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
	// LEG-03 share / ownership register, served by this service beside the corporate actions.
	shareH := handler.NewShareRegister(h, pgStore)
	handler.RegisterShareRegisterRoutes(r, shareH)
	handler.RegisterBeneficialOwnerRoutes(r, handler.NewBeneficialOwner(shareH, pgStore))
	// Transactional outbox relay: delivers the events each store write committed into outbox_events, retrying until
	// Kafka accepts them. A row that keeps failing is parked in the table for an operator.
	relayCtx, stopRelay := context.WithCancel(context.Background())
	defer stopRelay()
	if pool != nil {
		go outbox.NewRelay(pool, publisher, 1500*time.Millisecond, 50, logger).Start(relayCtx)
		// Announces officer terms that have ended or are about to. Events only: it never changes an appointment's status.
		go officersweep.New(pgStore, logger).Run(relayCtx)
		// F6: alert (never release) when an ENGAGED containment switch passes its review deadline.
		go runContainmentOverdueSweep(relayCtx, containment.NewStore(pool).WithOverdueRepeatInterval(cfg.ContainmentReviewOverdueRepeatInterval), containmentOverdueInterval, cfg.ContainmentReviewDueSoonWindow, logger)
	}
	// LEG-02 director / officer register.
	officerH := handler.NewOfficerRegister(h, pgStore)
	handler.RegisterOfficerRegisterRoutes(r, officerH)
	handler.RegisterOfficerLeadRoutes(r, handler.NewOfficerLeadHandler(officerH, pgStore))
	// LEG-01 corporate record.
	// The document and legal-hold checks ask document-vault-svc and retention-registry-svc; unset URLs read NOT_CONFIGURED.
	recordH := handler.NewCorporateRecordHandler(h, pgStore).WithChecks(recordchecks.New(vault.NewClient(cfg.DocumentVaultURL), retention.NewClient(cfg.RetentionRegistryURL)))
	handler.RegisterCorporateRecordRoutes(r, recordH)
	// Evidence attached to register records, share register filings, officer filings list and share class capital detail.
	// Registered after the register routers it extends. The document check asks document-vault-svc; unset reads NOT_CONFIGURED.
	callbackVerifier, err := callbackauth.New(cfg.RegistryCallbackKeys, cfg.RegistryCallbackRetiredKeys, cfg.RegistryCallbackAudience, cfg.RegistryCallbackMaxSkew, cfg.RegistryCallbackNonceTTL)
	if err != nil {
		logger.Fatal("registry callback configuration", zap.Error(err))
	}
	handler.RegisterRegisterEvidenceRoutes(r, handler.NewRegisterEvidenceHandler(shareH, pgStore).WithChecks(recordchecks.New(vault.NewClient(cfg.DocumentVaultURL), retention.NewClient(cfg.RetentionRegistryURL))).WithCallbackAuth(callbackVerifier, pgStore).WithCallbackWorkloads(cfg.RegistryCallbackWorkloads).WithSplitActions(cfg.SplitActionsEnforced))
	handler.RegisterContainmentRoutes(r, h)
	// L20 cap-table certification (maker-checker over an ownership snapshot).
	handler.RegisterCapTableCertificationRoutes(r, handler.NewCapTableCertification(shareH, pgStore).WithMaxAge(cfg.CapTableGate.MaxAge).WithChecks(recordchecks.New(vault.NewClient(cfg.DocumentVaultURL), retention.NewClient(cfg.RetentionRegistryURL))))
	// Governed redrive of quarantined outbox events (Q16): list, single requeue, scoped redrive, maker-checker for bulk.
	redriveCfg, err := handler.RedriveConfigFromEnv()
	if err != nil {
		logger.Fatal("invalid outbox redrive configuration", zap.Error(err))
	}
	handler.RegisterOutboxRedriveRoutes(r, handler.NewOutboxRedriveHandler(authzClient, pgStore, logger, redriveCfg))

	srv := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      r,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		logger.Info("registry callback configuration", zap.Bool("callback_auth_configured", callbackVerifier.Configured()), zap.Int("callback_keys", len(cfg.RegistryCallbackKeys)), zap.Int("allowed_workloads", len(cfg.RegistryCallbackWorkloads)))
		logger.Info("starting corporate-actions-svc", zap.String("port", cfg.Port))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatal("server ListenAndServe error", zap.Error(err))
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	logger.Info("shutting down corporate-actions-svc gracefully...")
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

// containmentOverdueInterval is how often engaged containment switches are checked against their review deadline.
const containmentOverdueInterval = 5 * time.Minute

// runContainmentOverdueSweep (also the due-soon alert) emits a review-overdue event for every ENGAGED containment switch (per-entity and tenant-wide)
// past its review deadline, once at start and then every interval (ZS-LEG-DEC-083 F6). It only alerts: an overdue switch keeps
// blocking until an evidenced restore (D13). A failed pass is logged and retried on the next tick.
func runContainmentOverdueSweep(ctx context.Context, st *containment.Store, every, dueSoonWindow time.Duration, logger *zap.Logger) {
	pass := func() {
		// Review-due-soon alert (F6): events only, once per switch per deadline; a window of 0 disables it.
		if n, err := st.SweepDueSoonReviews(ctx, time.Now(), dueSoonWindow, 500); err != nil {
			logger.Error("containment review-due-soon sweep failed", zap.Error(err))
		} else if n > 0 {
			logger.Warn("containment switches due for review soon (still blocking)", zap.Int("count", n))
		}
		n, err := st.SweepOverdueReviews(ctx, time.Now(), 500)
		if err != nil {
			logger.Error("containment review-overdue sweep failed", zap.Error(err))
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
