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
	"github.com/segmentio/kafka-go"
	"go.uber.org/zap"

	"zoiko.io/eventing/integration"
	"zoiko.io/eventing/kafkaout"
	"zoiko.io/eventing/outbox"
	"zoiko.io/eventing/signature"
	"zoiko.io/identity-envelope/apicontract"
	"zoiko.io/payment-status-svc/internal/authz"
	"zoiko.io/payment-status-svc/internal/callbacks"
	"zoiko.io/payment-status-svc/internal/config"
	"zoiko.io/payment-status-svc/internal/handler"
	"zoiko.io/payment-status-svc/internal/health"
	"zoiko.io/payment-status-svc/internal/middleware"
	"zoiko.io/payment-status-svc/internal/paymentinit"
	"zoiko.io/payment-status-svc/internal/problem"
	"zoiko.io/payment-status-svc/internal/statementevidence"
	"zoiko.io/payment-status-svc/internal/store"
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

	// The eventing outbox table must exist before the first business write
	// tries to enqueue into it; fail here, at deploy time, not on a request.
	if err := outbox.VerifySchema(ctx, pool); err != nil {
		logger.Fatal("eventing outbox schema missing", zap.Error(err))
	}

	pgStore := store.NewPgStore(pool, logger, store.WithEventRegion(cfg.EventResidencyRegion))

	// Transactional outbox relay (ZS-EVENT-001 §6). Every BNK-07 event is
	// written to eventing_outbox in the same transaction as the state
	// change it reports; this relay delivers them. kafkaout builds its own
	// writer because delivery must be acknowledged (RequireAll) — a
	// fire-and-forget writer must never back the outbox, or a "published"
	// event could be one no broker actually stored.
	brokers := strings.Split(cfg.KafkaBrokers, ",")
	outboxWriter, err := kafkaout.New(kafkaout.Config{
		Brokers: brokers,
		Topic:   cfg.KafkaEventsTopic,
	})
	if err != nil {
		logger.Fatal("outbox kafka writer", zap.Error(err))
	}
	defer func() { _ = outboxWriter.Close() }()
	relay, err := outbox.NewRelay(pool, outboxWriter, outbox.DefaultConfig(), logger)
	if err != nil {
		logger.Fatal("outbox relay", zap.Error(err))
	}
	// INT-CTRL-005 / INT-NP-006: with SCHEMA_REGISTRY_URL set, an event that breaks its registered contract is
	// quarantined before publish, and a registry that cannot answer holds events instead of publishing them unchecked.
	if gate, gerr := integration.GateFromEnv("payment-status-svc"); gerr != nil {
		logger.Fatal("schema gate", zap.Error(gerr))
	} else if gate != nil {
		relay.SetGate(gate)
		logger.Info("producer schema gate enabled")
	}
	relayCtx, cancelRelay := context.WithCancel(context.Background())
	defer cancelRelay()
	relayDone := make(chan struct{}, 1)
	go func() {
		relay.Run(relayCtx)
		relayDone <- struct{}{}
	}()

	// BNK-06 event consumer (SPEC_DEVIATIONS A4): the only way this service
	// ever reaches SUBMITTED or PENDING_UNKNOWN. Always on — unlike
	// access-control-svc's optional HR-review consumer, there is no "off"
	// state for this service's own state model being complete.
	bnk06Reader := kafka.NewReader(kafka.ReaderConfig{
		Brokers:     brokers,
		GroupID:     cfg.BNK06EventGroupID,
		GroupTopics: cfg.BNK06EventTopics,
		StartOffset: kafka.FirstOffset,
		// A nil ErrorLogger hides a consumer that cannot join its group
		// behind one that looks idle.
		ErrorLogger: kafka.LoggerFunc(func(msg string, args ...interface{}) {
			logger.Warn(fmt.Sprintf("bnk06-events reader: "+msg, args...))
		}),
	})
	defer func() { _ = bnk06Reader.Close() }()
	bnk06Handler := paymentinit.NewHandler(pgStore, paymentinit.IsTransient, logger)
	go paymentinit.Run(relayCtx, bnk06Reader, bnk06Handler, logger, func(outcome string) {
		logger.Info("BNK-06 event processed", zap.String("outcome", outcome))
	})
	logger.Info("BNK-06 event consumer on", zap.Strings("topics", cfg.BNK06EventTopics), zap.String("group_id", cfg.BNK06EventGroupID))

	// Statement evidence consumer (tracker PY-06): BNK-07's "eventual statement confirmation". Always
	// on, like the BNK-06 consumer: without it a statement never confirms or contradicts a payment.
	// Its own group, so a stalled statement line never holds up the BNK-06 events.
	stmtReader := kafka.NewReader(kafka.ReaderConfig{
		Brokers:     brokers,
		GroupID:     cfg.StatementEventGroupID,
		GroupTopics: cfg.StatementEventTopics,
		StartOffset: kafka.FirstOffset,
		ErrorLogger: kafka.LoggerFunc(func(msg string, args ...interface{}) {
			logger.Warn(fmt.Sprintf("statement-evidence reader: "+msg, args...))
		}),
	})
	defer func() { _ = stmtReader.Close() }()
	stmtHandler := statementevidence.NewHandler(pgStore, logger)
	go statementevidence.Run(relayCtx, stmtReader, stmtHandler, logger, func(outcome string) {
		logger.Info("bank transaction event processed", zap.String("outcome", outcome))
	})
	logger.Info("statement evidence consumer on", zap.Strings("topics", cfg.StatementEventTopics), zap.String("group_id", cfg.StatementEventGroupID))

	authzClient := authz.NewClient(cfg.AuthzServiceURL)

	h := handler.New(pgStore, authzClient, cfg.WebhookSharedSecret, logger)

	provCfg, err := callbacks.ParseConfig(cfg.ProviderCallbacksJSON)
	if err != nil {
		logger.Fatal("PROVIDER_CALLBACKS_JSON is invalid", zap.Error(err))
	}
	if len(provCfg) > 0 {
		h = h.WithCallbacks(&callbacks.Processor{
			Config:  provCfg,
			Secrets: callbacks.NewVaultSecrets(cfg.VaultURL, cfg.VaultWorkloadID),
			Store:   pgStore,
			Guard:   signature.NewMemoryGuard(100_000, nil),
			Log:     logger,
		}, pgStore)
		logger.Info("provider callbacks enabled", zap.Int("providers", len(provCfg)))
	}

	r := chi.NewRouter()
	// Zoiko-Request-Id / X-Request-Id: a caller's valid id is kept, otherwise one
	// is minted; every problem document carries it as request_id (TR-18b2d, B16).
	r.Use(apicontract.RequestID)
	r.Use(chimiddleware.RequestID)
	r.Use(chimiddleware.RealIP)
	r.Use(chimiddleware.Recoverer)
	// So handlers' error writers find the request (request_id, correlation_id).
	// Top level, not inside a group: the provider webhooks sit outside the
	// tenant-context group and answer in problem+json too (B16).
	r.Use(apicontract.CaptureRequest)
	// Unknown routes and methods answer in problem+json too (B16).
	r.NotFound(problem.NotFound)
	r.MethodNotAllowed(problem.MethodNotAllowed)

	r.Get("/healthz", health.HealthzHandler)
	r.Get("/readyz", health.ReadyzHandler(pool))

	// The webhook route is registered outside the tenant-context group —
	// see internal/handler's RegisterRoutes doc comment — everything else
	// keeps the usual tenant scoping.
	handler.RegisterRoutes(r, h, middleware.TenantContext())

	srv := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      r,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		logger.Info("starting payment-status-svc", zap.String("port", cfg.Port))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatal("server ListenAndServe error", zap.Error(err))
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	logger.Info("shutting down payment-status-svc gracefully...")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("server shutdown forced", zap.Error(err))
	}

	// Stop the relay after the server: requests finishing during Shutdown
	// may still commit events. Anything not delivered stays in the outbox
	// for the next process — stopping loses nothing.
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
