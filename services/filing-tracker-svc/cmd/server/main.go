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

	"zoiko.io/filing-tracker-svc/internal/authz"
	"zoiko.io/filing-tracker-svc/internal/config"
	"zoiko.io/filing-tracker-svc/internal/containment"
	svcenvelope "zoiko.io/filing-tracker-svc/internal/envelope"
	"zoiko.io/filing-tracker-svc/internal/events"
	"zoiko.io/filing-tracker-svc/internal/handler"
	"zoiko.io/filing-tracker-svc/internal/health"
	"zoiko.io/filing-tracker-svc/internal/idempotency"
	"zoiko.io/filing-tracker-svc/internal/jurisdictions"
	"zoiko.io/filing-tracker-svc/internal/middleware"
	"zoiko.io/filing-tracker-svc/internal/mtls"
	"zoiko.io/filing-tracker-svc/internal/outbox"
	"zoiko.io/filing-tracker-svc/internal/sweep"
	"zoiko.io/filing-tracker-svc/internal/store"
	"zoiko.io/filing-tracker-svc/internal/telemetry"
)

func main() {
	logger, err := telemetry.NewLogger("filing-tracker-svc")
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

	// No document-vault verifier is wired: evidence can never be marked VERIFIED until a real vault client is
	// connected (ZS-LEG-DEC-055 S8). The store treats a nil verifier as NOT_CONNECTED.
	pgStore := store.NewPgStore(pool)
	logger.Warn("document vault verification is NOT_CONNECTED: permit evidence cannot be marked VERIFIED", zap.String("environment_tier", string(cfg.Tier)))
	brokers := strings.Split(cfg.KafkaBrokers, ",")
	publisher := events.NewKafkaPublisher(brokers, cfg.KafkaEventsTopic, logger)

	const platformScopeID = "00000000-0000-0000-0000-00000000f001"
	var authzClient *authz.Client
	if cfg.AuthzMTLSEnabled {
		mtlsHTTPClient, err := mtls.NewClientHTTPClient(ctx, cfg.MTLSManagementServiceURL, "filing-tracker-svc", platformScopeID)
		if err != nil {
			logger.Fatal("mtls: failed to provision client identity", zap.Error(err))
		}
		logger.Info("mTLS enabled for authorization-svc calls", zap.String("authz_mtls_url", cfg.AuthzMTLSURL))
		authzClient = authz.NewClientWithHTTPClient(cfg.AuthzMTLSURL, mtlsHTTPClient)
	} else {
		authzClient = authz.NewClient(cfg.AuthzServiceURL)
	}

	h := handler.New(pgStore, authzClient, logger).WithFilingTypes(cfg.FilingTypes).
		WithContainment(containment.NewStore(pool)).
		WithJurisdictions(jurisdictions.NewClient(cfg.JurisdictionRulesURL))
	if len(cfg.FilingTypes) > 0 {
		logger.Info("filing types restricted by configuration", zap.Strings("filing_types", cfg.FilingTypes))
	}

	// Transactional outbox relay: every write enqueues its event in the same
	// transaction as the change; the relay delivers it with retry.
	relayCtx, stopRelay := context.WithCancel(context.Background())
	defer stopRelay()
	if pool != nil {
		rs := cfg.Relay
		go outbox.NewRelay(pool, publisher, rs.Interval, rs.BatchSize, logger).
			WithBackoff(rs.BaseBackoff, rs.MaxBackoff).WithLease(rs.Lease).
			WithPublishTimeout(rs.PublishTimeout).WithTripAfter(rs.TripAfter).Start(relayCtx)
		// Announces permit renewal-due and date-expired notices. Events only: it never changes a status.
		go sweep.New(pgStore, logger).Run(relayCtx)
		// F6: alert (never release) when an ENGAGED containment switch passes its review deadline.
		// Q7: with CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL set it repeats once per elapsed interval; unset it announces once.
		go sweep.RunContainmentOverdue(relayCtx, containment.NewStore(pool).WithOverdueRepeatInterval(cfg.ContainmentReviewOverdueRepeatInterval), sweep.Interval, logger)
		// F6: alert (never release) when an ENGAGED switch is within the window of its review deadline. Off unless enabled.
		if cfg.ContainmentReviewDueSoonEnabled {
			logger.Info("containment review-due-soon alert enabled", zap.Duration("window", cfg.ContainmentReviewDueSoonWindow))
			go sweep.RunContainmentDueSoon(relayCtx, containment.NewStore(pool), cfg.ContainmentReviewDueSoonWindow, sweep.Interval, logger)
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
	handler.RegisterPermitRoutes(r, handler.NewPermitHandler(h, pgStore))
	handler.RegisterLeadRoutes(r, handler.NewLeadHandler(h, pgStore))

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
		logger.Info("starting filing-tracker-svc", zap.String("port", cfg.Port))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatal("server error", zap.Error(err))
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	logger.Info("shutting down filing-tracker-svc gracefully...")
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
