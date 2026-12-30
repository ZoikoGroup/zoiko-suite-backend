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

	"zoiko.io/eventing/integration"
	"zoiko.io/eventing/kafkaout"
	"zoiko.io/eventing/outbox"
	"zoiko.io/identity-envelope/apicontract"
	"zoiko.io/payment-initiation-adapter-svc/internal/authz"
	"zoiko.io/payment-initiation-adapter-svc/internal/clients"
	"zoiko.io/payment-initiation-adapter-svc/internal/config"
	"zoiko.io/payment-initiation-adapter-svc/internal/currency"
	"zoiko.io/payment-initiation-adapter-svc/internal/handler"
	"zoiko.io/payment-initiation-adapter-svc/internal/health"
	"zoiko.io/payment-initiation-adapter-svc/internal/middleware"
	"zoiko.io/payment-initiation-adapter-svc/internal/problem"
	"zoiko.io/payment-initiation-adapter-svc/internal/provideradapter"
	"zoiko.io/payment-initiation-adapter-svc/internal/store"
)

func main() {
	logger, err := zap.NewProduction()
	if err != nil {
		fmt.Printf("failed to initialize logger: %v\n", err)
		os.Exit(1)
	}
	defer func() { _ = logger.Sync() }()

	cfg, err := config.Load()
	if err != nil {
		logger.Fatal("failed to load config", zap.Error(err))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	poolCfg, err := pgxpool.ParseConfig(cfg.DSN())
	if err != nil {
		logger.Fatal("failed to parse db pool config", zap.Error(err))
	}
	poolCfg.MaxConns = 20
	poolCfg.MinConns = 2
	poolCfg.MaxConnLifetime = 30 * time.Minute
	poolCfg.MaxConnIdleTime = 5 * time.Minute
	poolCfg.HealthCheckPeriod = 1 * time.Minute
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		logger.Warn("unable to connect to database on startup", zap.Error(err))
	} else {
		logger.Info("connected to postgres database")
	}

	if err := outbox.VerifySchema(ctx, pool); err != nil {
		logger.Fatal("eventing outbox schema verification failed", zap.Error(err))
	}

	pgStore := store.NewPgStore(pool, logger, store.WithEventRegion(cfg.EventResidencyRegion))
	authzClient := authz.NewClient(cfg.AuthzServiceURL)
	// StubProviderAdapter — NOT a real bank connection. See
	// internal/provideradapter's package doc.
	provider := provideradapter.NewStubProviderAdapter()
	treasuryClient := clients.NewTreasuryHTTPClient(cfg.TreasuryServiceURL)
	authorizationClient := clients.NewAuthorizationHTTPClient(cfg.AuthorizationServiceURL, cfg.PaymentProposalServiceURL)

	h := handler.New(pgStore, authzClient, provider, treasuryClient, authorizationClient, logger).
		WithPayroll(clients.NewPayrollHTTPClient(cfg.PayrollRunServiceURL)).
		WithReceivables(clients.NewReceivablesHTTPClient(cfg.AccountsReceivableServiceURL)).
		WithCurrency(currency.New(cfg.CurrencyRegistryURL)).
		WithStubProviderAllowed(cfg.Providers.StubAllowed)
	if cfg.Providers.StubAllowed {
		logger.Warn("PAYMENT_STUB_PROVIDER_ALLOWED: the stub adapter records payments as submitted without any bank; development and tests only")
	}

	// Background work (the outbox relay, the in-flight sweeper) lives for the life of the process, not for
	// the startup timeout above.
	bg, stopBackground := context.WithCancel(context.Background())
	defer stopBackground()

	if cfg.Providers.Enabled {
		engine, err := buildProviderEngine(cfg.Providers, pgStore)
		if err != nil {
			logger.Fatal("provider adapters misconfigured", zap.Error(err))
		}
		h = h.WithProviders(engine)
		go runSweeper(bg, engine, cfg.Providers.SweepInterval, logger)
		logger.Info("provider adapters enabled")
	} else {
		// Tracker PY-02: the default send path also puts attempts in flight (SUBMITTING) before calling the provider, so the same
		// sweeper must release one whose process died mid-call to PENDING_UNKNOWN, or it would stay in flight forever.
		go runLegacySweeper(bg, pgStore, cfg.Providers.StaleAfter, cfg.Providers.SweepInterval, logger)
	}

	brokers := strings.Split(cfg.KafkaBrokers, ",")
	writer, err := kafkaout.New(kafkaout.Config{Brokers: brokers, Topic: cfg.KafkaEventsTopic})
	if err != nil {
		logger.Fatal("failed to create kafka writer", zap.Error(err))
	}
	relay, err := outbox.NewRelay(pool, writer, outbox.DefaultConfig(), logger)
	if err != nil {
		logger.Fatal("failed to create outbox relay", zap.Error(err))
	}
	// INT-CTRL-005 / INT-NP-006: with SCHEMA_REGISTRY_URL set, an event that breaks its registered contract is
	// quarantined before publish, and a registry that cannot answer holds events instead of publishing them unchecked.
	if gate, gerr := integration.GateFromEnv("payment-initiation-adapter-svc"); gerr != nil {
		logger.Fatal("schema gate", zap.Error(gerr))
	} else if gate != nil {
		relay.SetGate(gate)
		logger.Info("producer schema gate enabled")
	}
	go relay.Run(bg)

	r := chi.NewRouter()
	// Zoiko-Request-Id / X-Request-Id: a caller's valid id is kept, otherwise one
	// is minted; every problem document carries it as request_id (TR-18b2c, B19).
	r.Use(apicontract.RequestID)
	r.Use(chimiddleware.RequestID)
	r.Use(chimiddleware.RealIP)
	r.Use(chimiddleware.Recoverer)
	// Unknown routes and methods answer in problem+json too (B19).
	r.NotFound(problem.NotFound)
	r.MethodNotAllowed(problem.MethodNotAllowed)

	r.Get("/healthz", health.HealthzHandler)
	r.Get("/readyz", health.ReadyzHandler(pool))

	r.Group(func(r chi.Router) {
		r.Use(middleware.TenantContext())
		// So handlers' error writers find the request (request_id, correlation_id; B19).
		r.Use(apicontract.CaptureRequest)
		handler.RegisterRoutes(r, h)
	})

	srv := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      r,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		logger.Info("starting payment-initiation-adapter-svc", zap.String("port", cfg.Port))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatal("server ListenAndServe error", zap.Error(err))
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	logger.Info("shutting down payment-initiation-adapter-svc gracefully...")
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
