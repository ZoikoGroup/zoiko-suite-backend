// Package main is the entry point for configuration-feature-flag-svc.
//
// Wiring order:
//  1. Load config from environment
//  2. Initialise structured logger (zap)
//  3. Connect to PostgreSQL pool (pgxpool) — Tier 0 pool sizing
//  4. Construct PgStore
//  5. Construct event publisher (stub — logs until kafka.Writer is injected)
//  6. Construct HTTP handler + mount routes on chi router
//  7. Mount health probes (/healthz, /readyz)
//  8. Start HTTP server with graceful shutdown
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
	"zoiko.io/configuration-feature-flag-svc/internal/vaultref"

	"github.com/exaring/otelpgx"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/riandyrn/otelchi"
	"go.uber.org/zap"
	idenv "zoiko.io/identity-envelope"
	apicontract "zoiko.io/identity-envelope/apicontract"

	"github.com/segmentio/kafka-go"

	"zoiko.io/configuration-feature-flag-svc/internal/authz"
	"zoiko.io/configuration-feature-flag-svc/internal/config"
	svcenvelope "zoiko.io/configuration-feature-flag-svc/internal/envelope"
	"zoiko.io/configuration-feature-flag-svc/internal/events"
	"zoiko.io/configuration-feature-flag-svc/internal/handler"
	"zoiko.io/configuration-feature-flag-svc/internal/health"
	svcmiddleware "zoiko.io/configuration-feature-flag-svc/internal/middleware"
	"zoiko.io/configuration-feature-flag-svc/internal/mtls"
	"zoiko.io/configuration-feature-flag-svc/internal/outbox"
	"zoiko.io/configuration-feature-flag-svc/internal/store"
	"zoiko.io/configuration-feature-flag-svc/internal/telemetry"
)

func main() {
	// ── 1. Config ─────────────────────────────────────────────────────────────
	cfg, err := config.Load()
	if err != nil {
		_, _ = os.Stderr.WriteString("fatal: failed to load config: " + err.Error() + "\n")
		os.Exit(1)
	}

	// ── 2. Logger ─────────────────────────────────────────────────────────────
	log, err := zap.NewProduction()
	if err != nil {
		_, _ = os.Stderr.WriteString("fatal: failed to init logger: " + err.Error() + "\n")
		os.Exit(1)
	}
	defer func() { _ = log.Sync() }()

	log.Info("configuration-feature-flag-svc starting",
		zap.Int("port", cfg.Port),
		zap.String("db_host", cfg.DB.Host),
	)

	// ── 2b. Tracing (Observability Baseline, 03-microservices.md §3.8) ─────────
	shutdownTracing, err := telemetry.InitTracing(context.Background(), "configuration-feature-flag-svc", cfg.OTELExporterEndpoint)
	if err != nil {
		log.Fatal("otel tracing init failed", zap.Error(err))
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTracing(shutdownCtx); err != nil {
			log.Error("otel tracer provider shutdown failed", zap.Error(err))
		}
	}()

	metrics := telemetry.NewMetrics("configuration-feature-flag-svc")
	// The decision counters, as distinct from the HTTP ones. Every interesting
	// failure on this service is an ordinary-looking 200/403/503 — see
	// internal/telemetry/domain.go.
	domainMetrics := telemetry.NewDomain("configuration-feature-flag-svc")

	// ── 3. Database pool ──────────────────────────────────────────────────────
	// Tier 0 pool sizing — same values as the other Tier 0 services.
	poolCfg, err := pgxpool.ParseConfig(cfg.DB.DSN())
	if err != nil {
		log.Fatal("failed to parse db pool config", zap.Error(err))
	}
	poolCfg.ConnConfig.Tracer = otelpgx.NewTracer()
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

	// Verify connectivity at startup — fail fast rather than silently degrade.
	pingCtx, pingCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer pingCancel()
	if err := pool.Ping(pingCtx); err != nil {
		log.Fatal("db unreachable at startup", zap.Error(err))
	}
	log.Info("db pool connected")

	// ── 4. Store ──────────────────────────────────────────────────────────────
	pgStore := store.New(pool, log)

	// ── 5. Event publisher (stub — logs until kafka.Writer is injected) ─────────
	kafkaWriter := newKafkaWriter(cfg, log)
	if kafkaWriter != nil {
		defer func() { _ = kafkaWriter.Close() }()
	}
	publisher := events.NewPublisher(log, cfg.Kafka.Topic, kafkaWriter)

	// AuthZ client. Refuses to start in production/staging against a
	// placeholder URL — no service may silently fall back to permit-all.
	var authzClient authz.Client
	if cfg.AuthzMTLSEnabled {
		mtlsHTTPClient, err := mtls.NewClientHTTPClient(context.Background(), cfg.MTLSManagementServiceURL, "configuration-feature-flag-svc", cfg.AuthZPlatformScopeID)
		if err != nil {
			log.Fatal("mtls: failed to provision client identity", zap.Error(err))
		}
		authzClient = authz.NewHTTPClientWithHTTPClient(cfg.AuthzMTLSURL, mtlsHTTPClient, log)
	} else {
		authzClient, err = authz.NewClient(cfg.Env, cfg.AuthZServiceURL, log)
		if err != nil {
			log.Fatal("authz client construction failed", zap.Error(err))
		}
	}

	// ── 6. Router + handler ───────────────────────────────────────────────────
	// Identity gate (X5 / X-R3, decision 21 Oct 2026): identity-context-svc's
	// signed envelope is verified (JWKS) with its session status (AU-01), and
	// its claims become the only source of X-Principal-Id / X-Tenant-Id; a peer
	// over verified mTLS may vouch for them instead. Until now this service took
	// those headers as sent. IDENTITY_VERIFY: require (default outside local) | warn.
	gate, gateSettings, err := idenv.NewGateFromEnv("configuration-feature-flag-svc", log, idenv.EnvOptions{DefaultPeers: nil})
	if err != nil {
		log.Fatal("identity gate configuration refused", zap.Error(err))
	}
	log.Info("identity gate", gateSettings.Fields()...)

	r := chi.NewRouter()
	r.Use(apicontract.RequestID)
	r.Use(apicontract.DefaultCache)
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)
	r.Use(otelchi.Middleware("configuration-feature-flag-svc", otelchi.WithChiRoutes(r)))
	r.Use(metrics.HTTPMiddleware)
	r.Use(correlationIDMiddleware)
	r.Use(gate.Middleware)
	// The caller's tenant scope, from the header the gateway sets. This service
	// used to read no such header: which tenant's configuration was read or
	// written came from a query parameter or a request body.
	r.Use(svcmiddleware.TenantContext())
	r.Use(middleware.Logger)

	// Canonical Service Input Contract (ZS-ARCH-SVC-001 v2.0 §4). Runs after
	// Recoverer and telemetry so a refusal is still traced, and ahead of every
	// handler so no request reaches business logic without a resolved tenant,
	// actor, correlation and — on material writes — an idempotency key.
	// Enforcement mode: ZS_ENVELOPE_ENFORCEMENT (default write-strict).
	// The vendored envelope middleware answers refusals as legacy JSON; render
	// them as RFC 9457 problem+json like every other error (ZS-API-001 §12).
	r.Use(apicontract.EnvelopeRefusals)
	// resolve and evaluate are reads that carry a body: no Idempotency-Key.
	envelopePolicy := svcenvelope.ServicePolicy()
	envelopePolicy.MaterialWrite = handler.IsMaterialWrite
	r.Use(svcenvelope.Middleware(envelopePolicy, svcenvelope.DefaultReporter()))

	h := handler.New(pgStore, authzClient, cfg.AuthZPlatformScopeID, domainMetrics, log).WithConsoleReads(pgStore)
	if cfg.SecretVaultURL != "" {
		h.WithSecretReferences(vaultref.NewClient(cfg.SecretVaultURL, cfg.SecretVaultPrincipalID, 2*time.Second, log))
	} else {
		log.Warn("SECRET_VAULT_URL unset: secret references are checked for shape only, not against the vault")
	}
	handler.RegisterRoutes(r, h)

	// ── 7. Health probes + metrics ────────────────────────────────────────────
	//
	// authorization-svc is a READINESS dependency, not merely a runtime one.
	// Every write calls it and this service fails closed, so with it unreachable
	// the pool can be perfectly healthy while 100% of writes answer 503 — and
	// every read keeps working, which is what made the last outage of this shape
	// look like a broken console rather than a missing dependency.
	healthH := health.New(pool, log, health.Dependency{
		Name:  "authorization-svc",
		Check: authzReachable(cfg.AuthZServiceURL),
	})
	r.Get("/healthz", healthH.Liveness)
	r.Get("/readyz", metrics.WrapReadiness(healthH.Readiness))
	r.Handle("/metrics", metrics.MetricsHandler(healthH.Readiness, promhttp.Handler()))

	// ── 7b. Outbox relay ──────────────────────────────────────────────────────
	//
	// The store enqueues config.updated and feature_flag.updated in the
	// transaction that caused them; this drains the backlog to Kafka. See
	// internal/outbox for why the two are separate acts.
	relayCtx, stopRelay := context.WithCancel(context.Background())
	defer stopRelay()
	relay := outbox.NewRelay(pgStore, publisher, domainMetrics, log)
	go relay.Run(relayCtx)

	// ── 7c. Expiry sweep ──────────────────────────────────────────────────────
	//
	// Kill switches and emergency changes are time-boxed by construction; this
	// loop flips the ones whose box ran out, emits config.emergency.expired,
	// and re-pins a snapshot so the next attestation either sees the expiry or
	// fails closed (see internal/store aa001 SweepExpired). Runs on its own
	// context so a hard stop cannot strand an object past its expiry — the
	// same "lead by example" reasoning as the relay above.
	sweepCtx, stopSweep := context.WithCancel(context.Background())
	defer stopSweep()
	go runExpirySweep(sweepCtx, pgStore, cfg.SweepEnvironments, cfg.SweepInterval, log)

	// ── 8. HTTP server with graceful shutdown ─────────────────────────────────
	addr := ":" + strconv.Itoa(cfg.Port)
	// ReadHeaderTimeout is the one that is easy to miss, and the reason all four
	// are stated together. ReadTimeout bounds a whole request, so a client that
	// dribbles a BODY is already cut off -- but a connection that sends a partial
	// HEADER and then stalls holds a goroutine and a descriptor for that entire
	// window without ever becoming a request. Enough of those exhaust the process
	// while every metric still reads healthy.
	srv := &http.Server{
		Addr:              addr,
		Handler:           r,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	serverErr := make(chan error, 1)
	go func() {
		log.Info("HTTP server listening", zap.String("addr", addr))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-serverErr:
		log.Fatal("server error", zap.Error(err))
	case sig := <-quit:
		log.Info("shutdown signal received", zap.String("signal", sig.String()))
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error("graceful shutdown failed", zap.Error(err))
	}
	log.Info("server stopped")
}

// runExpirySweep drives SweepExpired across the configured environments on a
// fixed interval until ctx is cancelled.
//
// A failed pass is logged and retried on the next tick — a sweep that cannot
// complete is precisely the state that readies an outage, so it must neither
// crash the process nor be silently skipped. The first pass runs immediately
// so a pod restart catches anything that aged out while it was down.
func runExpirySweep(ctx context.Context, s *store.PgStore, environments []string, interval time.Duration, log *zap.Logger) {
	if interval <= 0 {
		log.Warn("expiry sweep disabled (interval is zero)")
		return
	}
	first := time.NewTimer(0)
	defer first.Stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	sweep := func() {
		for _, env := range environments {
			res, err := s.SweepExpired(ctx, env)
			if err != nil {
				log.Error("expiry sweep failed", zap.String("environment", env), zap.Error(err))
				continue
			}
			if res.ExpiredKillSwitches > 0 || res.ExpiredEmergencyChanges > 0 {
				log.Info("expiry sweep matured objects",
					zap.String("environment", env),
					zap.Int("kill_switches", res.ExpiredKillSwitches),
					zap.Int("emergency_changes", res.ExpiredEmergencyChanges),
				)
			}
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-first.C:
			sweep()
		case <-ticker.C:
			sweep()
		}
	}
}

// authzReachable probes authorization-svc for the readiness check.
//
// A GET of its own liveness endpoint, not an authorize call: readiness asks
// whether the dependency is REACHABLE, and a real authorize would need a
// principal and would fold a legitimate "denied" into an infrastructure signal.
func authzReachable(baseURL string) func(context.Context) error {
	client := &http.Client{Timeout: 2 * time.Second}
	return func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/healthz", nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("authorization-svc /healthz returned %d", resp.StatusCode)
		}
		return nil
	}
}

// correlationIDMiddleware propagates X-Correlation-ID through every request.
func correlationIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Echoed, never invented: a correlation id made up here, before the
		// input contract can refuse a request without one, traces nothing.
		if id := r.Header.Get("X-Correlation-ID"); id != "" {
			w.Header().Set("X-Correlation-ID", id)
		}
		next.ServeHTTP(w, r)
	})
}

// newKafkaWriter builds the event-backbone producer, or nil when no brokers
// are configured.
//
// Kafka connects lazily on first write, so it is not a fail-fast startup
// dependency like Postgres — the same posture as obligations-svc and
// jurisdiction-rules-svc. A nil writer makes every publish a logged no-op,
// which keeps a single-service local run to two containers; that fallback is
// refused outside local development, because a production deployment
// silently publishing nothing is exactly the failure events exist to prevent.
func newKafkaWriter(cfg *config.Config, log *zap.Logger) *kafka.Writer {
	if len(cfg.Kafka.Brokers) == 0 {
		if strings.EqualFold(cfg.Env, "production") || strings.EqualFold(cfg.Env, "staging") {
			log.Fatal("KAFKA_BROKERS must be set in " + cfg.Env + " environment")
		}
		log.Warn("no Kafka brokers configured — domain events will be dropped")
		return nil
	}
	return &kafka.Writer{
		Addr:     kafka.TCP(cfg.Kafka.Brokers...),
		Topic:    cfg.Kafka.Topic,
		Balancer: &kafka.LeastBytes{},
		// Required even though the broker sets auto.create.topics.enable:
		// kafka-go defaults this to false and never asks the broker to
		// auto-create in its metadata request, so a write to a topic that does
		// not exist yet fails with "Unknown Topic Or Partition" regardless of
		// the broker-side setting. Matches the platform-wide fix in 7589bc3.
		AllowAutoTopicCreation: true,
		// Bounded so an unreachable broker delays a response rather than
		// holding the request open — the write is already committed by the
		// time an event is emitted.
		WriteTimeout: 5 * time.Second,
		// Without this, every write to this service costs an extra second.
		// kafka-go batches, and BatchTimeout defaults to 1s: a synchronous
		// WriteMessages of a single message waits for the batch to fill (100
		// messages) or for that timer, whichever comes first. These events are
		// emitted one per state transition, so the batch never fills and the
		// timer always wins — and publishing is on the request path, so the
		// caller pays for it. Ordering and synchronous delivery are unchanged;
		// only the artificial wait goes away.
		BatchTimeout: 10 * time.Millisecond,
	}
}
