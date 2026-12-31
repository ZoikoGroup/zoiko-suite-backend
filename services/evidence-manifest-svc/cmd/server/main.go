// Command server is the entrypoint for evidence-manifest-svc.
package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/segmentio/kafka-go"
	"go.uber.org/zap"
	"zoiko.io/identity-envelope/mtlsclient"

	"zoiko.io/evidence-manifest-svc/internal/aggregator"
	"zoiko.io/evidence-manifest-svc/internal/authz"
	"zoiko.io/evidence-manifest-svc/internal/config"
	svcenvelope "zoiko.io/evidence-manifest-svc/internal/envelope"
	"zoiko.io/evidence-manifest-svc/internal/events"
	"zoiko.io/evidence-manifest-svc/internal/handler"
	"zoiko.io/evidence-manifest-svc/internal/health"
	svcmiddleware "zoiko.io/evidence-manifest-svc/internal/middleware"
	"zoiko.io/evidence-manifest-svc/internal/outbox"
	"zoiko.io/evidence-manifest-svc/internal/store"
)

func main() {
	log, err := zap.NewProduction()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to initialise logger: %v\n", err)
		os.Exit(1)
	}
	defer func() { _ = log.Sync() }()

	cfg, err := config.Load()
	if err != nil {
		log.Fatal("config load failed", zap.Error(err))
	}

	poolCfg, err := pgxpool.ParseConfig(cfg.DB.DSN())
	if err != nil {
		log.Fatal("failed to parse db pool config", zap.Error(err))
	}
	poolCfg.MaxConns = 20
	poolCfg.MinConns = 2
	poolCfg.MaxConnLifetime = 30 * time.Minute
	poolCfg.MaxConnIdleTime = 5 * time.Minute
	poolCfg.HealthCheckPeriod = 1 * time.Minute
	pool, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
	if err != nil {
		log.Fatal("failed to create db pool", zap.Error(err))
	}
	defer pool.Close()

	pingCtx, pingCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer pingCancel()
	if err := pool.Ping(pingCtx); err != nil {
		log.Fatal("Postgres unreachable on startup — aborting", zap.Error(err))
	}
	log.Info("Postgres connection established", zap.String("db_name", cfg.DB.Name))

	// ── Transactional outbox relay (ZS-STATE-001 Invariant I-13) ─────────────
	// An empty KAFKA_BROKERS selects the log-only publisher instead — same
	// posture as document-vault-svc/accounts-payable-svc/general-ledger-svc:
	// a local run needs Postgres and this service and nothing else.
	var outboxPub outbox.Publisher
	var publisher handler.Publisher
	if len(cfg.Kafka.Brokers) == 0 {
		logPub := events.NewLogOnlyPublisher(log)
		outboxPub = logPub
		publisher = logPub
	} else {
		kafkaWriter := &kafka.Writer{
			Addr:                   kafka.TCP(cfg.Kafka.Brokers...),
			Topic:                  cfg.Kafka.Topic,
			Balancer:               &kafka.LeastBytes{},
			AllowAutoTopicCreation: true,
			BatchTimeout:           10 * time.Millisecond,
		}
		defer func() { _ = kafkaWriter.Close() }()
		evPub := events.NewPublisher(kafkaWriter, log, cfg.Kafka.Topic)
		outboxPub = evPub
		publisher = evPub
	}

	relayCtx, cancelRelay := context.WithCancel(context.Background())
	defer cancelRelay()
	relay := outbox.NewRelay(pool, outboxPub, 500*time.Millisecond, 50, log)
	go relay.Start(relayCtx)

	pgStore := store.New(pool, log)
	// Decision-log reads (D2-2.F07): over mTLS as this service's workload,
	// vouching for the signed-in user, when GOVERNANCE_DECISION_LOG_MTLS_URL is
	// set. Until the certificate is provisioned a read fails and the manifest
	// generation fails closed, as for any source outage.
	var governanceClient *aggregator.GovernanceDecisionClient
	if cfg.GovernanceDecisionLogMTLSURL != "" {
		identity := mtlsclient.Start(relayCtx, mtlsclient.Options{
			ServiceName:        "evidence-manifest-svc",
			ManagementURL:      cfg.MTLSManagementServiceURL,
			BootstrapTokenPath: cfg.MTLSBootstrapTokenPath,
		}, log)
		governanceClient = aggregator.NewGovernanceDecisionClientWithHTTPClient(cfg.GovernanceDecisionLogMTLSURL, identity.HTTPClient(5*time.Second), log)
		log.Info("governance decision log reads over mTLS", zap.String("url", cfg.GovernanceDecisionLogMTLSURL))
	} else {
		governanceClient = aggregator.NewGovernanceDecisionClient(cfg.GovernanceDecisionLogURL, log)
		log.Warn("GOVERNANCE_DECISION_LOG_MTLS_URL unset: decision-log reads use plain HTTP, which a decision log running IDENTITY_VERIFY=require refuses")
	}
	accessClient := aggregator.NewAccessDecisionClient(cfg.AuthorizationServiceURL, log)
	workflowClient := aggregator.NewWorkflowClient(cfg.WorkflowServiceURL, log)
	workflowHistoryClient := aggregator.NewWorkflowHistoryClient(cfg.WorkflowHistoryURL, log)

	// authorization-svc client. Reuses AuthorizationServiceURL, already
	// configured for the access-decision aggregator client above — same
	// service, different endpoint.
	authzClient := authz.NewClient(cfg.AuthorizationServiceURL)

	h := handler.New(pgStore, governanceClient, accessClient, workflowClient, workflowHistoryClient, publisher, authzClient, log).WithLegalStore(pgStore)
	healthH := health.New(pool)

	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)
	r.Use(middleware.Logger)

	// Canonical Service Input Contract (ZS-ARCH-SVC-001 v2.0 §4). Runs after
	// Recoverer and telemetry so a refusal is still traced, and ahead of every
	// handler so no request reaches business logic without a resolved tenant,
	// actor, correlation and — on material writes — an idempotency key.
	// Enforcement mode: ZS_ENVELOPE_ENFORCEMENT (default write-strict).
	r.Use(svcenvelope.Middleware(svcenvelope.ServicePolicy(), svcenvelope.DefaultReporter()))

	r.Get("/healthz", healthH.Liveness)
	r.Get("/readyz", healthH.Readiness)

	// The tenant requirement is mounted on the API routes only, not on the
	// router as a whole: /healthz and /readyz are probed by the platform with
	// no tenant identity, and a blanket middleware would fail every probe and
	// take the service out of its own load balancer.
	r.Group(func(r chi.Router) {
		r.Use(svcmiddleware.TenantContext())
		handler.RegisterRoutes(r, h)
	})

	srv := &http.Server{
		Addr:         fmt.Sprintf(":%d", cfg.Port),
		Handler:      r,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 30 * time.Second, // manifest generation fans out to multiple services
		IdleTimeout:  60 * time.Second,
	}

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGTERM, syscall.SIGINT)

	go func() {
		log.Info("evidence-manifest-svc starting", zap.Int("port", cfg.Port))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal("server error", zap.Error(err))
		}
	}()

	<-quit
	log.Info("shutdown signal received")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error("graceful shutdown failed", zap.Error(err))
	}
}
