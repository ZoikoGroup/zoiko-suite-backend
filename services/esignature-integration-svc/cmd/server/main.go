package main

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/esignature-integration-svc/internal/approval"
	"zoiko.io/esignature-integration-svc/internal/authz"
	"zoiko.io/esignature-integration-svc/internal/config"
	"zoiko.io/esignature-integration-svc/internal/events"
	"zoiko.io/esignature-integration-svc/internal/handler"
	"zoiko.io/esignature-integration-svc/internal/idempotency"
	"zoiko.io/esignature-integration-svc/internal/mtls"
	"zoiko.io/esignature-integration-svc/internal/outbox"
	"zoiko.io/esignature-integration-svc/internal/provider"
	"zoiko.io/esignature-integration-svc/internal/router"
	"zoiko.io/esignature-integration-svc/internal/store"
	"zoiko.io/esignature-integration-svc/internal/telemetry"
)

// platformScopeID is the platform-wide legal entity scope used when
// provisioning this service's own mTLS client identity from
// mtls-management-svc (see internal/mtls).
const platformScopeID = "00000000-0000-0000-0000-00000000f001"

func main() {
	logger, err := telemetry.InitLogger()
	if err != nil {
		panic(err)
	}
	defer func() { _ = logger.Sync() }()

	cfg := config.Load()
	if cfg.EventResidencyRegion == "" {
		logger.Fatal("EVENT_RESIDENCY_REGION is required")
	}
	if err := cfg.Validate(); err != nil {
		logger.Fatal("configuration refused", zap.Error(err))
	}
	events.SetResidencyRegion(cfg.EventResidencyRegion)
	events.SetStrictPayload(cfg.EventStrictPayload)
	logger.Info("legal event payload validation", zap.Bool("event_strict_payload", cfg.EventStrictPayload))
	logger.Info("starting esignature-integration-svc", zap.String("port", cfg.Port))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	poolCfg, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		logger.Fatal("failed to parse db pool config", zap.Error(err))
	}
	poolCfg.MaxConns = 20
	poolCfg.MinConns = 2
	poolCfg.MaxConnLifetime = 30 * time.Minute
	poolCfg.MaxConnIdleTime = 5 * time.Minute
	poolCfg.HealthCheckPeriod = 1 * time.Minute
	dbpool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		logger.Error("unable to connect to database", zap.Error(err))
		os.Exit(1)
	}
	defer dbpool.Close()

	if err := dbpool.Ping(ctx); err != nil {
		logger.Warn("database ping failed on startup", zap.Error(err))
	} else {
		logger.Info("connected to postgres database")
	}

	st := store.NewPgStore(dbpool)
	publisher := events.NewKafkaPublisher(strings.Split(cfg.KafkaBrokers, ","), cfg.KafkaEventsTopic, logger)

	var authzClient *authz.Client
	if cfg.AuthzMTLSEnabled {
		mtlsHTTPClient, err := mtls.NewClientHTTPClient(ctx, cfg.MTLSManagementServiceURL, "esignature-integration-svc", platformScopeID)
		if err != nil {
			logger.Fatal("mtls: failed to provision client identity", zap.Error(err))
		}
		logger.Info("mTLS enabled for authorization-svc calls", zap.String("authz_mtls_url", cfg.AuthzMTLSURL))
		authzClient = authz.NewClientWithHTTPClient(cfg.AuthzMTLSURL, mtlsHTTPClient)
	} else {
		authzClient = authz.NewClient(cfg.AuthzServiceURL)
	}
	// Provider adapters: empty ESIGN_PROVIDERS (the default) is fail-closed.
	providers, err := provider.Build(cfg.ESignProviders)
	if err != nil {
		logger.Fatal("e-signature provider configuration invalid", zap.Error(err))
	}
	if !providers.Configured() {
		logger.Warn("no e-signature provider configured: envelope send and provider-asserted status changes will return 503")
	}
	governanceStore := store.NewPgGovernanceStore(dbpool)
	approvalClient := approval.NewClient(cfg.ContractLifecycleURL)
	if approvalClient == nil {
		logger.Warn("CONTRACT_LIFECYCLE_URL not set: contract approval before signature is recorded as NOT_CONFIGURED")
	}
	h := handler.New(st, publisher, authzClient, logger).WithProviders(providers).WithGovernance(governanceStore, approvalClient)
	orchestrationStore := store.NewPgOrchestrationStore(dbpool)
	oh := handler.NewOrchestrationHandler(orchestrationStore, st, publisher, authzClient, logger).WithProviders(providers).WithGovernance(governanceStore)
	gh := handler.NewGovernanceHandler(governanceStore, st, publisher, authzClient, logger).WithProviders(providers).WithApproval(approvalClient)

	redriveCfg, err := handler.RedriveConfigFromEnv()
	if err != nil {
		logger.Fatal("invalid outbox redrive configuration", zap.Error(err))
	}

	r := router.New(router.Deps{
		Redrive:       handler.NewOutboxRedriveHandler(authzClient, st, logger, redriveCfg),
		DB:            dbpool,
		Idem:          idempotency.NewPgStore(dbpool),
		Handler:       h,
		Orchestration: oh,
		Governance:    gh,
		Logger:        logger,
	})

	// Transactional outbox relay: delivers the events each store write committed into outbox_events, retrying until
	// Kafka accepts them (at-least-once; consumers de-duplicate on event_id / X-Event-ID).
	relayCtx, stopRelay := context.WithCancel(context.Background())
	defer stopRelay()
	go outbox.NewRelay(dbpool, publisher, cfg.OutboxPollInterval, cfg.OutboxBatchSize, logger).
		WithBackoff(cfg.OutboxBaseBackoff, cfg.OutboxMaxBackoff).Start(relayCtx)

	srv := &http.Server{
		Addr: ":" + cfg.Port, Handler: r,
		ReadTimeout: 15 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second,
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatal("server error", zap.Error(err))
		}
	}()

	logger.Info("esignature-integration-svc running", zap.String("addr", srv.Addr))
	<-stop

	logger.Info("shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("server forced to shutdown", zap.Error(err))
	}
	logger.Info("esignature-integration-svc stopped cleanly")
}
