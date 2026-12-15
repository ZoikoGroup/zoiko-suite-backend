// Command server is the entrypoint for document-vault-svc.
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

	"zoiko.io/document-vault-svc/internal/authz"
	"zoiko.io/document-vault-svc/internal/config"
	svcenvelope "zoiko.io/document-vault-svc/internal/envelope"
	"zoiko.io/document-vault-svc/internal/events"
	"zoiko.io/document-vault-svc/internal/handler"
	"zoiko.io/document-vault-svc/internal/health"
	svcmiddleware "zoiko.io/document-vault-svc/internal/middleware"
	"zoiko.io/document-vault-svc/internal/outbox"
	"zoiko.io/document-vault-svc/internal/residency"
	"zoiko.io/document-vault-svc/internal/scan"
	"zoiko.io/document-vault-svc/internal/storage"
	"zoiko.io/document-vault-svc/internal/store"
	"zoiko.io/eventing/kafkaout"
	eventingoutbox "zoiko.io/eventing/outbox"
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

	storageBackend, err := storage.NewLocalFileBackend(cfg.StorageDir, cfg.StorageMasterKeyHex)
	if err != nil {
		log.Fatal("failed to initialise storage backend", zap.Error(err))
	}

	// The eventing outbox table must exist before the first write tries to enqueue
	// into it; fail here, at deploy time, not on a request.
	if err := eventingoutbox.VerifySchema(pingCtx, pool); err != nil {
		log.Fatal("eventing outbox schema missing", zap.Error(err))
	}

	pgStore := store.New(pool, log, store.WithEventRegion(cfg.EventResidencyRegion))
	residencyValidator := residency.NewHTTPValidator(cfg.TenantRegistryURL, log)
	authzClient := authz.NewHTTPClient(cfg.AuthZServiceURL, log)
	var scanner scan.Scanner
	if cfg.ClamAVURL != "" {
		log.Info("configuring ClamAV malware scanner", zap.String("clamav_url", cfg.ClamAVURL))
		scanner = scan.NewClamAVScanner(cfg.ClamAVURL, 5*time.Second)
	} else {
		// Fail closed. An absent scanner is NOT a clean verdict: every upload and
		// every new version will be refused with 503 scan_unavailable until
		// CLAMAV_URL is set. Everything that does not accept new bytes (reads,
		// records, retention, holds, preservation) keeps working.
		log.Error("no ClamAV URL configured (CLAMAV_URL) — document and version uploads will be REFUSED (fail-closed) until a malware scanner is configured")
		scanner = scan.UnconfiguredScanner{}
	}
	h := handler.New(pgStore, storageBackend, residencyValidator, authzClient, scanner, log)
	healthH := health.New(pool)

	// ── Transactional outbox relay (ZS-STATE-001 Invariant I-13) ─────────────
	// An empty KAFKA_BROKERS selects the log-only publisher instead — same
	// posture as accounts-payable-svc/general-ledger-svc/etc: a local run
	// needs Postgres and this service and nothing else.
	var outboxPub outbox.Publisher
	if len(cfg.Kafka.Brokers) == 0 {
		outboxPub = events.NewLogOnlyPublisher(log)
	} else {
		kafkaWriter := &kafka.Writer{
			Addr:                   kafka.TCP(cfg.Kafka.Brokers...),
			Topic:                  cfg.Kafka.Topic,
			Balancer:               &kafka.LeastBytes{},
			AllowAutoTopicCreation: true,
			// See accounts-payable-svc/cmd/server's own comment on this field:
			// without it every publish pays kafka-go's ~1s batch timer.
			BatchTimeout: 10 * time.Millisecond,
		}
		defer func() { _ = kafkaWriter.Close() }()
		outboxPub = events.NewPublisher(log, cfg.Kafka.Topic, kafkaWriter)
	}
	relayCtx, cancelRelay := context.WithCancel(context.Background())
	defer cancelRelay()
	relay := outbox.NewRelay(pool, outboxPub, 500*time.Millisecond, 50, log)
	go relay.Start(relayCtx)

	// Second relay, for the BIZ-01/BIZ-02 events on the shared eventing outbox. The
	// older relay above keeps delivering the events still written to outbox_events.
	// With no brokers configured (local log-only run) the eventing relay is not
	// started: its events stay queued in eventing_outbox, none are lost.
	eventingRelayDone := make(chan struct{}, 1)
	if len(cfg.Kafka.Brokers) == 0 {
		log.Warn("no KAFKA_BROKERS configured: the eventing outbox relay is not running; BIZ-01/BIZ-02 events will queue in eventing_outbox")
		eventingRelayDone <- struct{}{}
	} else {
		eventingWriter, err := kafkaout.New(kafkaout.Config{
			Brokers:                cfg.Kafka.Brokers,
			Topic:                  cfg.Kafka.Topic,
			AllowAutoTopicCreation: cfg.Env == "local",
		})
		if err != nil {
			log.Fatal("eventing outbox kafka writer", zap.Error(err))
		}
		defer func() { _ = eventingWriter.Close() }()
		eventingRelay, err := eventingoutbox.NewRelay(pool, eventingWriter, eventingoutbox.DefaultConfig(), log)
		if err != nil {
			log.Fatal("eventing outbox relay", zap.Error(err))
		}
		go func() {
			eventingRelay.Run(relayCtx)
			eventingRelayDone <- struct{}{}
		}()
	}

	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)
	r.Use(middleware.Logger)
	r.Use(svcmiddleware.TenantContext())

	// Canonical Service Input Contract (ZS-ARCH-SVC-001 v2.0 §4). Runs after
	// Recoverer and telemetry so a refusal is still traced, and ahead of every
	// handler so no request reaches business logic without a resolved tenant,
	// actor, correlation and — on material writes — an idempotency key.
	// Enforcement mode: ZS_ENVELOPE_ENFORCEMENT (default write-strict).
	r.Use(svcenvelope.Middleware(svcenvelope.ServicePolicy(), svcenvelope.DefaultReporter()))

	r.Get("/healthz", healthH.Liveness)
	r.Get("/readyz", healthH.Readiness)
	handler.RegisterRoutes(r, h)
	handler.RegisterEvidenceRoutes(r, h, pgStore)
	handler.RegisterRecordsRoutes(r, h, pgStore)
	handler.RegisterVersionRoutes(r, h, pgStore)
	handler.RegisterUploadReservationRoutes(r, h, pgStore)
	handler.RegisterRetentionRoutes(r, h, pgStore)
	handler.RegisterDispositionQueueRoutes(r, h, pgStore)
	handler.RegisterPreservationRoutes(r, h, pgStore)

	// ReadHeaderTimeout is the one that is easy to miss, and the reason all four
	// are stated together. ReadTimeout bounds a whole request, so a client that
	// dribbles a BODY is already cut off -- but a connection that sends a partial
	// HEADER and then stalls holds a goroutine and a descriptor for that entire
	// window without ever becoming a request. Enough of those exhaust the process
	// while every metric still reads healthy.
	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Port),
		Handler:           r,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGTERM, syscall.SIGINT)

	go func() {
		log.Info("document-vault-svc starting", zap.Int("port", cfg.Port))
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
	// Stop the relays after the server: requests finishing during Shutdown may still
	// commit events. Anything not delivered stays in the outbox for the next process.
	cancelRelay()
	select {
	case <-eventingRelayDone:
	case <-shutdownCtx.Done():
		log.Warn("eventing outbox relay did not stop before the shutdown deadline")
	}
}
