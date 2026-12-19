// Package main is the entry point for jurisdiction-rules-svc.
//
// Wiring order:
//  1. Load config from environment (fails fast on unsafe combinations)
//  2. Initialise structured logger (zap)
//  3. Tracing + metrics
//  4. Connect to PostgreSQL pool (pgxpool) — Tier 0 pool sizing
//  5. Construct PgStore, AuthZ client, event publisher
//  6. Construct HTTP handler + mount routes on chi router
//  7. Mount health probes (/healthz, /readyz, /metrics)
//  8. Start HTTP server with graceful shutdown
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/exaring/otelpgx"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/riandyrn/otelchi"
	"github.com/segmentio/kafka-go"
	"go.uber.org/zap"
	idenv "zoiko.io/identity-envelope"
	apicontract "zoiko.io/identity-envelope/apicontract"
	"zoiko.io/identity-envelope/apicontract/asyncpgx"
	"zoiko.io/identity-envelope/decisionledger"
	"zoiko.io/identity-envelope/mtlsclient"

	"zoiko.io/jurisdiction-rules-svc/internal/approval"
	"zoiko.io/jurisdiction-rules-svc/internal/authz"
	"zoiko.io/jurisdiction-rules-svc/internal/config"
	"zoiko.io/jurisdiction-rules-svc/internal/consumer"
	"zoiko.io/jurisdiction-rules-svc/internal/domain"
	"zoiko.io/jurisdiction-rules-svc/internal/entityregistry"
	svcenvelope "zoiko.io/jurisdiction-rules-svc/internal/envelope"
	"zoiko.io/jurisdiction-rules-svc/internal/events"
	"zoiko.io/jurisdiction-rules-svc/internal/handler"
	"zoiko.io/jurisdiction-rules-svc/internal/health"
	"zoiko.io/jurisdiction-rules-svc/internal/ledgermetrics"
	"zoiko.io/jurisdiction-rules-svc/internal/mtls"
	"zoiko.io/jurisdiction-rules-svc/internal/resolver"
	"zoiko.io/jurisdiction-rules-svc/internal/store"
	"zoiko.io/jurisdiction-rules-svc/internal/telemetry"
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

	log.Info("jurisdiction-rules-svc starting",
		zap.String("env", cfg.Env),
		zap.Int("port", cfg.Port),
		zap.String("db_host", cfg.DB.Host),
		zap.String("authz_url", cfg.AuthZServiceURL),
		zap.Strings("kafka_brokers", cfg.Kafka.Brokers),
	)

	// ── 3. Tracing (Observability Baseline, 03-microservices.md §3.8) ─────────
	shutdownTracing, err := telemetry.InitTracing(context.Background(), "jurisdiction-rules-svc", cfg.OTELExporterEndpoint)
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

	metrics := telemetry.NewMetrics("jurisdiction-rules-svc")

	// ── 4. Database pool ──────────────────────────────────────────────────────
	// Tier 0 pool sizing — same values as tenant-entity-registry-svc.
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

	// ── 5. Store, AuthZ client, event publisher ───────────────────────────────
	pgStore := store.New(pool, log)

	// AuthZ client. Fails fast at startup if ENV is production/staging and
	// AuthZServiceURL is still empty or a dev placeholder — no domain
	// service may silently fall back to a permit-all stub in production.
	var authzClient authz.AuthorizationClient
	if cfg.AuthzMTLSEnabled {
		mtlsHTTPClient, err := mtls.NewClientHTTPClient(context.Background(), cfg.MTLSManagementServiceURL, "jurisdiction-rules-svc", cfg.AuthZPlatformScopeID)
		if err != nil {
			log.Fatal("mtls: failed to provision client identity", zap.Error(err))
		}
		log.Info("mTLS enabled for authorization-svc calls", zap.String("authz_mtls_url", cfg.AuthzMTLSURL))
		authzClient = authz.NewHTTPAuthZClientWithHTTPClient(cfg.AuthzMTLSURL, mtlsHTTPClient, log)
	} else {
		authzClient, err = authz.NewClient(cfg.Env, cfg.AuthZServiceURL, cfg.AuthZAllowStub, log)
		if err != nil {
			log.Fatal("authz client construction failed", zap.Error(err))
		}
	}

	publisher, writer, closeProducer := newPublisher(cfg, log, pgStore)
	defer closeProducer()

	// Start outbox worker for reliable event publishing
	var outboxWorker *events.OutboxWorker
	if writer != nil {
		outboxWorker = events.NewOutboxWorker(log, pgStore, writer, cfg.Kafka.Topic, metrics)
		outboxWorker.Start()
		defer outboxWorker.Stop()
	}

	// Identity gate (Governance audit J-01, X5). X-Principal-Id was trusted as
	// sent and port 8082 is published, so anyone who could reach it could act
	// as any principal. The gate verifies identity-context-svc's signed
	// envelope (JWKS) and that its session is still live (AU-01), and makes the
	// verified claims the only source of the identity headers.
	// IDENTITY_VERIFY: require (default outside local) | warn.
	gate, gateSettings, err := idenv.NewGateFromEnv("jurisdiction-rules-svc", log, idenv.EnvOptions{})
	if err != nil {
		log.Fatal("identity gate configuration refused", zap.Error(err))
	}
	log.Info("identity gate", gateSettings.Fields()...)

	// ── 6. Router + handler ───────────────────────────────────────────────────
	r := chi.NewRouter()
	r.Use(apicontract.RequestID)
	r.Use(apicontract.DefaultCache)
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)
	r.Use(otelchi.Middleware("jurisdiction-rules-svc", otelchi.WithChiRoutes(r)))
	r.Use(metrics.HTTPMiddleware)
	r.Use(gate.Middleware)
	// J-01: administrative writes need a verified identity even while the
	// gate runs in warn mode for the out-of-domain readers.
	if cfg.IdentityVerifyAdmin == "require" {
		r.Use(handler.RequireVerifiedIdentity(handler.AdminWrite))
	} else {
		log.Warn("IDENTITY_VERIFY_ADMIN=off: administrative writes trust identity headers (local/dev only)")
	}
	r.Use(correlationIDMiddleware)
	r.Use(middleware.Logger)

	// Canonical Service Input Contract (ZS-ARCH-SVC-001 v2.0 §4). Runs after
	// Recoverer and telemetry so a refusal is still traced, and ahead of every
	// handler so no request reaches business logic without a resolved tenant,
	// actor, correlation and — on material writes — an idempotency key.
	// Enforcement mode: ZS_ENVELOPE_ENFORCEMENT (default write-strict).
	// POST /v1/obligation-rules:resolve only reads, so it needs no Idempotency-Key (svcenvelope.ReadOnlyPostPaths).
	r.Use(svcenvelope.Middleware(svcenvelope.WithReadOnlyPosts(svcenvelope.ServicePolicy()), svcenvelope.DefaultReporter()))

	// Idempotency-Key replay on admin writes (runs after the envelope, which
	// guarantees the key is present).
	r.Use(handler.IdempotencyMiddleware(pgStore, log))

	// One database transaction per write request (J-11): its changes and the
	// outbox rows announcing them commit together, and the response is sent
	// only after the commit. Inside the idempotency middleware, so a replay is
	// always of a committed response.
	r.Use(handler.UnitOfWork(pgStore, log))

	h := handler.New(pgStore, authzClient, publisher, cfg.AuthZPlatformScopeID, log)
	var registryPub events.RegistryPublisher
	if rp, ok := publisher.(events.RegistryPublisher); ok {
		registryPub = rp
	}
	h.WithRegistry(pgStore, registryPub).WithCertificationPolicy(cfg.PackCertMinReviews)

	// Decision capture (DL-4, 25 Nov 2026; Doc 01 s7): governed decisions are
	// queued in decision_log_outbox (000038) in the request's unit of work and
	// relayed to governance-decision-log-svc as LEDGER_PRINCIPAL_ID with this
	// service's own workload certificate. A ledger outage leaves records
	// waiting; it never fails a change.
	ledgerQueue := decisionledger.NewPgQueue(pool)
	ledgerGauges := ledgermetrics.New(prometheus.DefaultRegisterer)
	ledgerCtx, stopLedger := context.WithCancel(context.Background())
	defer stopLedger()
	go decisionledger.RunSampler(ledgerCtx, ledgerQueue, ledgerGauges, 15*time.Second, cfg.LedgerRetention, log)
	if cfg.LedgerPrincipalID != "" {
		h.WithDecisionLedger(pgStore.DB)
	} else {
		log.Warn("LEDGER_PRINCIPAL_ID unset — governed decisions are not relayed to the governance decision log")
	}
	if cfg.DecisionLogMTLSURL != "" && cfg.LedgerPrincipalID != "" {
		ledgerIdentity := mtlsclient.Start(ledgerCtx, mtlsclient.Options{
			ServiceName:        "jurisdiction-rules-svc",
			ManagementURL:      cfg.MTLSManagementServiceURL,
			BootstrapTokenPath: cfg.MTLSBootstrapTokenPath,
		}, log)
		ledgerRelay := decisionledger.NewRelay(ledgerQueue, &decisionledger.HTTPSender{
			BaseURL: cfg.DecisionLogMTLSURL, Principal: cfg.LedgerPrincipalID,
			KeyPrefix: "jurisdiction-ledger", Purpose: "jurisdiction_decision_evidence",
			Client: ledgerIdentity.HTTPClient(5 * time.Second),
		}, cfg.LedgerRelayInterval, log)
		ledgerRelay.Observe(ledgerGauges)
		ledgerRelay.SetMaxPerSecond(cfg.LedgerRelayMaxPerSecond)
		ledgerRelay.Start()
		defer ledgerRelay.Stop()
		log.Info("decision-log relay: governance ledger over mTLS", zap.String("url", cfg.DecisionLogMTLSURL),
			zap.String("principal", cfg.LedgerPrincipalID))
	} else if cfg.LedgerPrincipalID != "" {
		log.Warn("GOVERNANCE_DECISION_LOG_MTLS_URL unset — governed decisions wait in decision_log_outbox until a relay runs")
	}
	h.WithOperations(handler.OpsPolicy{
		HotfixRetroSLA:  time.Duration(cfg.HotfixRetroSLAHours) * time.Hour,
		CertAgeWarnDays: cfg.PackCertAgeWarnDays,
	})
	var pushResolver *resolver.Resolver
	if cfg.ResolverEnabled {
		res, err := resolver.New(pgStore, resolver.Config{
			Ring: cfg.ResolverRing, Region: cfg.ResolverRegion,
			EligibleStatuses: cfg.ResolverEligibleStatuses,
			CacheTTL:         time.Duration(cfg.ResolverCacheTTLSeconds) * time.Second,
			SupportGate:      supportGate(cfg.ResolverRequireLaunched, pgStore),
			// JUR-NEG-04: a pack that fails verification at load raises a security event.
			OnUnverified: func(packRef, version string, reasons []string) {
				log.Error("jurisdiction pack failed verification; resolutions covering it are refused",
					zap.String("pack_ref", packRef), zap.String("version", version), zap.Strings("reasons", reasons))
				// Feeds the promotion health gate and the operations metrics.
				if rerr := pgStore.RecordVerificationFailure(context.Background(), packRef, version, cfg.ResolverRing, cfg.ResolverRegion, reasons); rerr != nil {
					log.Error("could not record the verification failure", zap.Error(rerr))
				}
				if registryPub != nil {
					_ = registryPub.PublishRegistryEvent(context.Background(), events.EventPackVerificationFailed, packRef+"@"+version,
						"jurisdiction-rules-svc", "", map[string]any{"pack_ref": packRef, "version": version, "reasons": reasons, "detected_by": "runtime-resolver"})
				}
			},
		})
		if err != nil {
			log.Fatal("resolver could not be constructed", zap.Error(err))
		}
		h.WithResolver(res)
		pushResolver = res
		log.Info("rule resolver enabled", zap.Strings("eligible_statuses", cfg.ResolverEligibleStatuses), zap.Int("cache_ttl_seconds", cfg.ResolverCacheTTLSeconds),
			zap.String("ring", cfg.ResolverRing), zap.String("region", cfg.ResolverRegion), zap.Bool("require_launched", cfg.ResolverRequireLaunched))
	} else {
		log.Info("rule resolver disabled: set RESOLVER_ENABLED=true (with RESOLVER_RING and RESOLVER_REGION in production) to serve /v1/rule-resolutions:resolve")
	}
	if cfg.PackSigningKeyFile != "" {
		signer, err := domain.LoadEd25519SignerFromFile(cfg.PackSigningKeyRef, cfg.PackSigningKeyFile)
		if err != nil {
			log.Fatal("pack signing key could not be loaded", zap.String("key_ref", cfg.PackSigningKeyRef), zap.Error(err))
		}
		h.WithSigner(signer)
		log.Info("pack signing enabled", zap.String("key_ref", cfg.PackSigningKeyRef))
	} else {
		log.Warn("pack signing disabled: PACK_SIGNING_KEY_REF/PACK_SIGNING_KEY_FILE are not set; the sign command will answer 503")
	}
	h.WithEntityApplicability(pgStore).WithEntityFacts(pgStore)
	// J-10: the entity projection can be rebuilt from the registry for
	// entities whose events left Kafka retention.
	if cfg.TenantRegistryURL != "" {
		h.WithEntityBackfill(entityregistry.New(cfg.TenantRegistryURL), pgStore)
	} else {
		log.Warn("TENANT_REGISTRY_URL unset: the entity applicability backfill route is not mounted")
	}
	// J-16: parked outbox events can be listed and requeued by an operator.
	h.WithOutboxRecovery(pgStore)
	// JR-FE-1: the console summary counts.
	h.WithSummary(pgStore)
	// API-5: pack compile and test runs can run as asynchronous operations.
	h.WithAsyncOperations(asyncpgx.New(pgStore.OperationsDB()), pgStore)
	// API-3: ETag on every aggregate read, If-Match on its commands.
	h.WithAggregateVersions(pgStore)
	// API-4: next_cursor tokens are signed with the configured key, so they
	// survive a restart and work on every replica.
	cursors, err := apicontract.NewCursorSigner(cfg.CursorSigningKey)
	if err != nil {
		log.Fatal("cursor signing key refused", zap.Error(err))
	}
	h.WithCursors(cursors)

	// J-02: activation confirms its X-Approval-Reference with workflow-svc.
	switch {
	case cfg.WorkflowServiceURL != "":
		h.WithApprovalVerifier(approval.New(cfg.WorkflowServiceURL))
	case cfg.Env != "local" && cfg.Env != "dev":
		log.Fatal("WORKFLOW_SERVICE_URL is required outside local/dev: a rule activation must cite an approval workflow-svc confirms")
	default:
		log.Warn("WORKFLOW_SERVICE_URL unset — activation approval references are recorded, not confirmed (local/dev only)")
	}
	handler.RegisterRoutes(r, h)

	// s26 rule lifecycle: rules reaching the start or end of their effective
	// interval are announced when the instant passes.
	if registryPub != nil && writer != nil {
		watcher := events.NewEffectivityWatcher(log, pgStore, registryPub, time.Duration(cfg.RuleEffectivityIntervalSeconds)*time.Second)
		watcher.Start()
		defer watcher.Stop()
		log.Info("rule effectivity watcher started", zap.Int("interval_seconds", cfg.RuleEffectivityIntervalSeconds))
	}

	// Entity consumer (Doc 03 §8.2 consumed events): projects entity.created and
	// entity.jurisdiction.changed from tenant-entity-registry-svc.
	consumerCtx, stopConsumers := context.WithCancel(context.Background())
	defer stopConsumers()
	if pushResolver != nil && cfg.ResolverPushInvalidation {
		// Every replica drops its resolver cache the moment a pack version, deployment, signing key or rollout changes (migration 000025).
		go pgStore.ListenResolverChanges(consumerCtx, func(payload string) {
			pushResolver.Invalidate()
			log.Debug("resolver cache dropped", zap.String("change", payload))
		})
		log.Info("resolver push invalidation enabled (Postgres LISTEN/NOTIFY)")
	} else if pushResolver != nil {
		log.Warn("resolver push invalidation disabled: a withdrawal or block reaches a replica only when its cache expires or its invalidate endpoint is called")
	}
	if len(cfg.Kafka.Brokers) == 0 || cfg.Kafka.EntityTopic == "" {
		log.Warn("entity consumer disabled (no KAFKA_BROKERS or KAFKA_ENTITY_TOPIC): entity jurisdiction mappings will not be projected")
	} else {
		entityReader := kafka.NewReader(kafka.ReaderConfig{
			Brokers:  cfg.Kafka.Brokers,
			GroupID:  cfg.Kafka.GroupID,
			Topic:    cfg.Kafka.EntityTopic,
			MinBytes: 1,
			MaxBytes: 10e6,
			MaxWait:  500 * time.Millisecond,
			// A new group starts at the earliest retained offset, so entities
			// created before this consumer existed are projected — as far back
			// as the topic's retention.
			StartOffset: kafka.FirstOffset,
			// kafka-go discards group errors without an ErrorLogger, and a
			// member assigned zero partitions on a bad first join never
			// re-checks without the partition watch: a dead consumer that
			// looks idle (authorization-svc measured both).
			ErrorLogger: kafka.LoggerFunc(func(msg string, args ...any) {
				log.Error("kafka consumer error", zap.String("topic", cfg.Kafka.EntityTopic), zap.String("detail", fmt.Sprintf(msg, args...)))
			}),
			WatchPartitionChanges:  true,
			PartitionWatchInterval: 30 * time.Second,
		})
		go consumer.NewEntityConsumer(log, pgStore).WithFacts(pgStore).WithMetrics(metrics).Run(consumerCtx, entityReader)
		log.Info("entity consumer wired", zap.String("topic", cfg.Kafka.EntityTopic), zap.String("group_id", cfg.Kafka.GroupID))
	}

	// Automatic legal drift (J-03/J-04): regulatory.source.changed moves the
	// ACTIVE rules citing the changed external_feed_reference to UNDER_REVIEW.
	if len(cfg.Kafka.Brokers) > 0 && cfg.Kafka.RegulatoryFeedTopic != "" && writer != nil {
		feedReader := kafka.NewReader(kafka.ReaderConfig{
			Brokers: cfg.Kafka.Brokers, GroupID: cfg.Kafka.GroupID + "-regulatory-feed", Topic: cfg.Kafka.RegulatoryFeedTopic,
			MinBytes: 1, MaxBytes: 10e6, MaxWait: 500 * time.Millisecond, StartOffset: kafka.FirstOffset,
			ErrorLogger: kafka.LoggerFunc(func(msg string, args ...any) {
				log.Error("kafka consumer error", zap.String("topic", cfg.Kafka.RegulatoryFeedTopic), zap.String("detail", fmt.Sprintf(msg, args...)))
			}),
			WatchPartitionChanges: true, PartitionWatchInterval: 30 * time.Second,
		})
		go consumer.NewFeedConsumer(log, pgStore, publisher).Run(consumerCtx, feedReader)
		log.Info("regulatory feed consumer wired", zap.String("topic", cfg.Kafka.RegulatoryFeedTopic))
	} else {
		log.Info("regulatory feed consumer off (KAFKA_REGULATORY_FEED_TOPIC unset): legal drift is recorded by hand only")
	}

	// ── 7. Health probes + metrics ────────────────────────────────────────────
	healthH := health.New(pool, log)
	r.Get("/healthz", healthH.Liveness)
	r.Get("/readyz", metrics.WrapReadiness(healthH.Readiness))
	r.Handle("/metrics", metrics.MetricsHandler(healthH.Readiness, promhttp.Handler()))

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

// newPublisher builds the event publisher and its cleanup function.
//
// Kafka connects lazily on first write, so it is not a fail-fast startup
// dependency like Postgres — same posture as identity-context-svc,
// tenant-entity-registry-svc, policy-svc and obligations-svc. With no
// brokers configured the service still runs, dropping events, which keeps
// single-service local development to two containers; that fallback is
// refused outside local development, because a production deployment
// silently publishing nothing is exactly the failure the events exist to
// prevent.
func newPublisher(cfg *config.Config, log *zap.Logger, pgStore *store.PgStore) (events.Publisher, *kafka.Writer, func()) {
	if len(cfg.Kafka.Brokers) == 0 {
		if strings.EqualFold(cfg.Env, "production") || strings.EqualFold(cfg.Env, "staging") {
			log.Fatal("KAFKA_BROKERS must be set in " + cfg.Env + " environment")
		}
		log.Warn("no Kafka brokers configured — domain events will be dropped")
		return events.NewNoopPublisher(log), nil, func() {}
	}

	writer := &kafka.Writer{
		Addr:     kafka.TCP(cfg.Kafka.Brokers...),
		Topic:    cfg.Kafka.Topic,
		Balancer: &kafka.LeastBytes{},
		// Required even though the broker sets auto.create.topics.enable:
		// kafka-go defaults this to false and never asks the broker to
		// auto-create in its metadata request, so a write to a topic that does
		// not exist yet fails with "Unknown Topic Or Partition" regardless of
		// the broker-side setting. Matches the platform-wide fix in 7589bc3.
		AllowAutoTopicCreation: true,
		// Bounded so an unreachable broker delays a mutation's response
		// rather than holding the request open. The write has already been
		// committed by the time an event is emitted; the caller should not
		// wait on the event backbone to hear about it.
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
	return events.NewOutboxPublisher(log, pgStore, cfg.Kafka.Topic), writer, func() { _ = writer.Close() }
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

// supportGate is the opt-in "serve only LAUNCHED jurisdictions" gate (RESOLVER_REQUIRE_LAUNCHED). Nil when off.
func supportGate(on bool, st *store.PgStore) resolver.SupportGate {
	if !on {
		return nil
	}
	return func(ctx context.Context, jurisdiction string) (resolver.SupportAnswer, error) {
		v, err := st.JurisdictionSupport(ctx, jurisdiction)
		if err != nil {
			return resolver.SupportAnswer{}, err
		}
		return resolver.SupportAnswer{Supported: v.Supported, Outcome: v.Outcome}, nil
	}
}
