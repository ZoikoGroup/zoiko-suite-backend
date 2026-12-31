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

	"zoiko.io/board-resolutions-svc/internal/authz"
	"zoiko.io/board-resolutions-svc/internal/config"
	"zoiko.io/board-resolutions-svc/internal/containment"
	"zoiko.io/board-resolutions-svc/internal/domain"
	svcenvelope "zoiko.io/board-resolutions-svc/internal/envelope"
	"zoiko.io/board-resolutions-svc/internal/events"
	"zoiko.io/board-resolutions-svc/internal/evidencereq"
	"zoiko.io/board-resolutions-svc/internal/handler"
	"zoiko.io/board-resolutions-svc/internal/health"
	"zoiko.io/board-resolutions-svc/internal/idempotency"
	"zoiko.io/board-resolutions-svc/internal/middleware"
	"zoiko.io/board-resolutions-svc/internal/mtls"
	"zoiko.io/board-resolutions-svc/internal/outbox"
	"zoiko.io/board-resolutions-svc/internal/registerclient"
	"zoiko.io/board-resolutions-svc/internal/store"
	"zoiko.io/board-resolutions-svc/internal/telemetry"
)

// platformScopeID mirrors authorization-svc's own constant of the same
// name — this service's mTLS identity is infrastructure, not tenant data.
const platformScopeID = "00000000-0000-0000-0000-00000000f001"

func main() {
	logger, err := telemetry.NewLogger("board-resolutions-svc")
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
	domain.SetRequireExpectedVersion(cfg.RequireExpectedVersion)
	domain.SetRequireRegisterReferencedEntitlement(cfg.RequireRegisterReferencedEntitlement)
	events.SetStrictPayload(cfg.EventStrictPayload)
	logger.Info("legal event payload validation", zap.Bool("event_strict_payload", cfg.EventStrictPayload))
	logger.Info("optimistic concurrency", zap.Bool("require_expected_version", cfg.RequireExpectedVersion))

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
	// An unreachable database used to be a Warn: the service started anyway,
	// reported itself as up, and answered every request with a store failure
	// until someone read the logs. A service that cannot reach its own
	// database has not started.
	if err != nil {
		logger.Fatal("failed to create db pool", zap.Error(err))
	}
	pingCtx, pingCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer pingCancel()
	if err := pool.Ping(pingCtx); err != nil {
		logger.Fatal("db unreachable at startup", zap.Error(err))
	}
	logger.Info("connected to postgres database")

	pgStore := store.NewPgStore(pool)
	publisher := events.NewKafkaPublisher(cfg.KafkaBrokers, cfg.KafkaEventsTopic, logger)
	defer func() { _ = publisher.Close() }()

	// Transactional outbox relay (P6): delivers the events each store write committed into outbox_events, retrying
	// until Kafka accepts them (at-least-once; consumers de-duplicate on event_id / X-Event-ID). With no broker
	// configured it is not started, so events wait in the table rather than being marked published and lost.
	relayCtx, stopRelay := context.WithCancel(context.Background())
	defer stopRelay()
	if len(cfg.KafkaBrokers) > 0 {
		go outbox.NewRelay(pool, publisher, 1500*time.Millisecond, 50, logger).Start(relayCtx)
	} else {
		logger.Warn("KAFKA_BROKERS is empty: the outbox relay is NOT running; events accumulate in outbox_events until a broker is configured")
	}

	// F6 (directive 083): alert, never release, when an ENGAGED containment switch passes its review deadline. Events go to
	// the outbox, so the sweep runs even with no broker (they wait in the table). CONTAINMENT_OVERDUE_SWEEP_INTERVAL: Go
	// duration, default 5m, "0" disables.
	sweepEvery, err := overdueSweepInterval(os.Getenv("CONTAINMENT_OVERDUE_SWEEP_INTERVAL"))
	if err != nil {
		logger.Fatal("invalid CONTAINMENT_OVERDUE_SWEEP_INTERVAL", zap.Error(err))
	}
	// Q7: CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL (Go duration, 1h to 30d) repeats the overdue alert once per elapsed interval while
	// a switch stays overdue. Unset (no default) announces once. It never releases or changes a switch.
	repeatEvery, err := containment.ParseOverdueRepeatInterval(os.Getenv("CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL"))
	if err != nil {
		logger.Fatal("invalid CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL", zap.Error(err))
	}
	if sweepEvery > 0 {
		go runContainmentOverdueSweep(relayCtx, containment.NewStore(pool).WithOverdueRepeatInterval(repeatEvery), sweepEvery, logger)
	}

	var authzClient *authz.Client
	if cfg.AuthzMTLSEnabled {
		mtlsHTTPClient, err := mtls.NewClientHTTPClient(ctx, cfg.MTLSManagementServiceURL, "board-resolutions-svc", platformScopeID)
		if err != nil {
			logger.Fatal("mtls: failed to provision client identity", zap.Error(err))
		}
		logger.Info("mTLS enabled for authorization-svc calls", zap.String("authz_mtls_url", cfg.AuthzMTLSURL))
		authzClient = authz.NewClientWithHTTPClient(cfg.AuthzMTLSURL, mtlsHTTPClient)
	} else {
		authzClient = authz.NewClient(cfg.AuthzServiceURL)
	}
	evidenceReqClient := evidencereq.NewClient(cfg.EvidenceReqURL).WithLogger(logger)

	h := handler.New(pgStore, publisher, authzClient, evidenceReqClient, logger).
		WithContainment(containment.NewStore(pool))

	// Optional: the director/shareholder registers. Unset leaves roster-sync answering NOT_CONFIGURED.
	if cfg.CorporateActionsURL != "" {
		h.WithRegister(registerclient.NewClient(cfg.CorporateActionsURL))
		logger.Info("roster-sync enabled against corporate-actions-svc", zap.String("corporate_actions_url", cfg.CorporateActionsURL))
	} else {
		logger.Info("CORPORATE_ACTIONS_URL not set — roster-sync is NOT_CONFIGURED; asserted rosters stay UNVERIFIED")
	}

	r := chi.NewRouter()
	r.Use(chimiddleware.RequestID)
	r.Use(chimiddleware.RealIP)
	r.Use(chimiddleware.Recoverer)
	r.Use(correlationIDMiddleware)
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

	// Governed redrive of quarantined outbox events (S7): list, single requeue, scoped redrive, maker-checker for bulk.
	redriveCfg, err := handler.RedriveConfigFromEnv()
	if err != nil {
		logger.Fatal("invalid outbox redrive configuration", zap.Error(err))
	}
	handler.RegisterOutboxRedriveRoutes(r, handler.NewOutboxRedriveHandler(authzClient, pgStore, logger, redriveCfg))

	// ReadHeaderTimeout is the one that is easy to miss, and the reason all four
	// are stated together. ReadTimeout bounds a whole request, so a client that
	// dribbles a BODY is already cut off -- but a connection that sends a partial
	// HEADER and then stalls holds a goroutine and a descriptor for that entire
	// window without ever becoming a request. Enough of those exhaust the process
	// while every metric still reads healthy.
	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           r,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		logger.Info("starting board-resolutions-svc", zap.String("port", cfg.Port))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatal("server ListenAndServe error", zap.Error(err))
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	logger.Info("shutting down board-resolutions-svc gracefully...")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("server shutdown forced", zap.Error(err))
	}
	stopRelay()
	pool.Close()
	logger.Info("server stopped cleanly")
}

// correlationIDMiddleware makes every request carry a correlation id, echoing
// the caller's own when they supply one.
//
// It matters more here than the boilerplate suggests: PassResolution uses
// X-Correlation-ID as the idempotency key for the evidence evaluation, so a
// request that arrives without one takes a fresh-attempt path. Echoing it on
// the response is what lets a caller correlate a refusal with the evaluation
// that produced it.
func correlationIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Correlation-ID") == "" {
			r.Header.Set("X-Correlation-ID", chimiddleware.GetReqID(r.Context()))
		}
		w.Header().Set("X-Correlation-ID", r.Header.Get("X-Correlation-ID"))
		next.ServeHTTP(w, r)
	})
}

// overdueSweepInterval parses CONTAINMENT_OVERDUE_SWEEP_INTERVAL: empty is the 5 minute default, "0" disables the sweep,
// anything else must be a positive Go duration.
func overdueSweepInterval(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 5 * time.Minute, nil
	}
	if raw == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("want a positive duration such as 5m, or 0 to disable; got %q", raw)
	}
	return d, nil
}

// runContainmentOverdueSweep emits a review-overdue event for every ENGAGED containment switch (per-entity and tenant-wide)
// past its review deadline, once at start and then every interval. It only alerts: an overdue switch keeps blocking until an
// evidenced restore (D13). A failed pass is logged and retried on the next tick.
func runContainmentOverdueSweep(ctx context.Context, st *containment.Store, every time.Duration, logger *zap.Logger) {
	pass := func() {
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
