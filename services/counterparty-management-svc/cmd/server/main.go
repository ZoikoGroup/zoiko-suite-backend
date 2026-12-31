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

	"zoiko.io/counterparty-management-svc/internal/authz"
	"zoiko.io/counterparty-management-svc/internal/config"
	"zoiko.io/counterparty-management-svc/internal/domain"
	svcenvelope "zoiko.io/counterparty-management-svc/internal/envelope"
	"zoiko.io/counterparty-management-svc/internal/events"
	"zoiko.io/counterparty-management-svc/internal/handler"
	"zoiko.io/counterparty-management-svc/internal/health"
	"zoiko.io/counterparty-management-svc/internal/idempotency"
	"zoiko.io/counterparty-management-svc/internal/middleware"
	"zoiko.io/counterparty-management-svc/internal/mtls"
	"zoiko.io/counterparty-management-svc/internal/store"
	"zoiko.io/counterparty-management-svc/internal/telemetry"
	"zoiko.io/eventing/kafkaout"
	"zoiko.io/eventing/outbox"
)

func main() {
	logger, err := telemetry.NewLogger("counterparty-management-svc")
	if err != nil {
		fmt.Printf("failed to initialize logger: %v\n", err)
		os.Exit(1)
	}
	defer func() { _ = logger.Sync() }()

	cfg, err := config.Load()
	if err != nil {
		logger.Fatal("failed to load config", zap.Error(err))
	}
	domain.SetRequireExpectedVersion(cfg.RequireExpectedVersion)
	logger.Info("optimistic concurrency", zap.Bool("require_expected_version", cfg.RequireExpectedVersion))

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

	// The eventing outbox table must exist before the first write tries to
	// enqueue into it; fail here, at deploy time, not on a request.
	if pool == nil {
		logger.Fatal("database pool unavailable: the eventing outbox cannot run without it")
	}
	verifyCtx, verifyCancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := outbox.VerifySchema(verifyCtx, pool); err != nil {
		logger.Fatal("eventing outbox schema missing", zap.Error(err))
	}
	verifyCancel()

	pgStore := store.NewPgStore(pool, store.WithEventRegion(cfg.EventResidencyRegion))

	outboxWriter, err := kafkaout.New(kafkaout.Config{
		Brokers:                strings.Split(cfg.KafkaBrokers, ","),
		Topic:                  cfg.KafkaEventsTopic,
		AllowAutoTopicCreation: cfg.Env == "local",
	})
	if err != nil {
		logger.Fatal("outbox kafka writer", zap.Error(err))
	}
	defer func() { _ = outboxWriter.Close() }()
	relay, err := outbox.NewRelay(pool, outboxWriter, outbox.DefaultConfig(), logger)
	if err != nil {
		logger.Fatal("outbox relay", zap.Error(err))
	}
	relayCtx, cancelRelay := context.WithCancel(context.Background())
	defer cancelRelay()
	relayDone := make(chan struct{}, 1)
	go func() {
		relay.Run(relayCtx)
		relayDone <- struct{}{}
	}()
	brokers := strings.Split(cfg.KafkaBrokers, ",")
	publisher := events.NewKafkaPublisher(brokers, cfg.KafkaEventsTopic, logger)
	var authzClient *authz.Client
	if cfg.AuthzMTLSEnabled {
		mtlsHTTPClient, err := mtls.NewClientHTTPClient(context.Background(), cfg.MTLSManagementServiceURL, "counterparty-management-svc", "00000000-0000-0000-0000-00000000f001")
		if err != nil {
			logger.Fatal("mtls: failed to provision client identity", zap.Error(err))
		}
		authzClient = authz.NewClientWithHTTPClient(cfg.AuthzMTLSURL, mtlsHTTPClient)
	} else {
		authzClient = authz.NewClient(cfg.AuthzServiceURL)
	}

	h := handler.New(pgStore, publisher, authzClient, logger)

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
	r.Use(svcenvelope.Middleware(svcenvelope.ServicePolicy(), svcenvelope.DefaultReporter()))

	// Replay protection for material writes: a retried POST/PUT with the same
	// Idempotency-Key gets the first answer instead of running twice. Placed after
	// the envelope middleware, which guarantees the key and tenant are present.
	r.Use(idempotency.Middleware(idempotency.NewPgStore(pool), logger))

	r.Get("/healthz", health.HealthzHandler)
	r.Get("/readyz", health.ReadyzHandler(pool))

	handler.RegisterRoutes(r, h)
	handler.RegisterCRMRoutes(r, h, pgStore)

	srv := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      r,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		logger.Info("starting counterparty-management-svc", zap.String("port", cfg.Port))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatal("server ListenAndServe error", zap.Error(err))
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	logger.Info("shutting down counterparty-management-svc gracefully...")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("server shutdown forced", zap.Error(err))
	}
	// Stop the relay after the server: requests finishing during Shutdown may
	// still commit events. Anything not delivered stays in the outbox for the
	// next process.
	cancelRelay()
	select {
	case <-relayDone:
	case <-shutdownCtx.Done():
		logger.Warn("outbox relay did not stop before the shutdown deadline")
	}
	if pool != nil {
		pool.Close()
	}
	logger.Info("server stopped cleanly")
}
