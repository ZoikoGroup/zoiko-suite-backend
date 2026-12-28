package main

import (
	"context"
	"errors"
	"math"
	"net/http"
	"os"
	"os/signal"
	"strconv"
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

	"zoiko.io/eventing/inbox"
	"zoiko.io/eventing/kafkaout"
	"zoiko.io/eventing/outbox"
	"zoiko.io/treasury-svc/internal/authz"
	"zoiko.io/treasury-svc/internal/clients"
	"zoiko.io/treasury-svc/internal/config"
	"zoiko.io/treasury-svc/internal/currency"
	svcenvelope "zoiko.io/treasury-svc/internal/envelope"
	"zoiko.io/treasury-svc/internal/events"
	"zoiko.io/treasury-svc/internal/handler"
	"zoiko.io/treasury-svc/internal/health"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
	"zoiko.io/treasury-svc/internal/mtls"
	"zoiko.io/treasury-svc/internal/postingresumer"
	"zoiko.io/treasury-svc/internal/problem"
	"zoiko.io/treasury-svc/internal/ref03"
	"zoiko.io/treasury-svc/internal/stalewatch"
	"zoiko.io/treasury-svc/internal/store"
	"zoiko.io/treasury-svc/internal/telemetry"
	"zoiko.io/treasury-svc/internal/tokenization"
)

// platformScopeID is the legal-entity scope used for platform-wide authz
// calls, such as provisioning this service's own mTLS client identity.
const platformScopeID = "00000000-0000-0000-0000-00000000f001"

func main() {
	// ── 1. Config ─────────────────────────────────────────────────────────────
	cfg, err := config.Load()
	if err != nil {
		_, _ = os.Stderr.WriteString("fatal: failed to load config: " + err.Error() + "\n")
		os.Exit(1)
	}
	if err := cfg.Validate(); err != nil {
		_, _ = os.Stderr.WriteString("fatal: invalid configuration: " + err.Error() + "\n")
		os.Exit(1)
	}

	// ── 2. Logger ─────────────────────────────────────────────────────────────
	log, err := zap.NewProduction()
	if err != nil {
		_, _ = os.Stderr.WriteString("fatal: failed to init logger: " + err.Error() + "\n")
		os.Exit(1)
	}
	defer func() { _ = log.Sync() }()

	log.Info("treasury-svc starting",
		zap.Int("port", cfg.Port),
		zap.String("db_host", cfg.DB.Host),
		zap.String("authz_url", cfg.AuthZServiceURL),
		zap.String("ledger_url", cfg.LedgerServiceURL),
		zap.String("ap_url", cfg.APServiceURL),
		zap.String("ar_url", cfg.ARServiceURL),
		zap.String("obligations_url", cfg.ObligationsServiceURL),
	)

	// ── 2b. Tracing ──────────────────────────────────────────────────────────
	shutdownTracing, err := telemetry.InitTracing(context.Background(), "treasury-svc", cfg.OTELExporterEndpoint)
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

	metrics := telemetry.NewMetrics("treasury-svc")

	// ── 3. Database pool ──────────────────────────────────────────────────────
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

	// Verify connectivity at startup
	pingCtx, pingCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer pingCancel()
	if err := pool.Ping(pingCtx); err != nil {
		log.Fatal("db unreachable at startup", zap.Error(err))
	}
	log.Info("db pool connected")

	// The eventing outbox table must exist before the first write tries
	// to enqueue into it; fail here, at deploy time, not on a request.
	if err := outbox.VerifySchema(pingCtx, pool); err != nil {
		log.Fatal("eventing outbox schema missing", zap.Error(err))
	}

	// ── 4. Store, outbox relay, clients ────────────────────────────────────────
	pgStore := store.New(pool, log, store.WithEventRegion(cfg.EventResidencyRegion))

	// ── 4b. Transactional outbox relay (ZS-EVENT-001 §6) ───────────────────────
	// Events are written to eventing_outbox in the same transaction as the
	// state change; this relay delivers them. This replaces the direct,
	// post-commit Kafka write which could silently lose an event on a broker
	// outage or a crash between the commit and the publish call. kafkaout
	// builds its own writer because delivery must be acknowledged
	// (RequireAll) — a fire-and-forget writer must never back the outbox, or
	// a "published" event could be one no broker actually stored.
	outboxWriter, err := kafkaout.New(kafkaout.Config{
		Brokers:                cfg.Kafka.Brokers,
		Topic:                  cfg.Kafka.Topic,
		AllowAutoTopicCreation: cfg.Env == "local",
	})
	if err != nil {
		log.Fatal("outbox kafka writer", zap.Error(err))
	}
	defer func() { _ = outboxWriter.Close() }()
	relay, err := outbox.NewRelay(pool, outboxWriter, outbox.DefaultConfig(), log)
	if err != nil {
		log.Fatal("outbox relay", zap.Error(err))
	}
	relayCtx, cancelRelay := context.WithCancel(context.Background())
	defer cancelRelay()
	relayDone := make(chan struct{}, 1)
	go func() {
		relay.Run(relayCtx)
		relayDone <- struct{}{}
	}()
	registerOutboxMetrics(relay, log)

	// ── 4c. Cash position stale timers (tracker TR-04) ─────────────────────────
	// A published position is told it went stale when its oldest balance ages (migration 000029). The sweep only
	// notifies; every command still judges age itself. It stops with the relay: an unfired timer stays SCHEDULED in
	// the database and fires on the next process.
	go stalewatch.New(pgStore, stalewatch.NewMetrics(prometheus.DefaultRegisterer), log).Run(relayCtx)
	prometheus.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "cash_position_stale_timers_oldest_overdue_seconds", ConstLabels: prometheus.Labels{"service": "treasury-svc"},
		Help: "How long the most overdue scheduled cash position stale timer has been due; grows when the sweep has stopped.",
	}, func() float64 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		d, err := pgStore.OldestOverdueStaleTimer(ctx)
		if err != nil {
			log.Warn("stale timer stats unavailable", zap.Error(err))
			return math.NaN()
		}
		return d.Seconds()
	}))

	var authzClient authz.Client
	var mtlsHTTPClient *http.Client // treasury's mTLS identity, when provisioned; reused for REF-03
	// treasury's mTLS identity is provisioned when any peer is reached over mTLS: authorization-svc
	// (AUTHZ_MTLS_ENABLED) or tenant-entity-registry-svc (TENANT_REGISTRY_MTLS_URL, used for REF-03 rates when
	// FX_RATE_SOURCE_MODE is not off). Asked for and not obtained, the service does not start.
	if cfg.AuthzMTLSEnabled || (cfg.TenantRegistryMTLSURL != "" && cfg.FXRateSourceMode != "off") {
		var err error
		mtlsHTTPClient, err = mtls.NewClientHTTPClient(context.Background(), cfg.MTLSManagementServiceURL, "treasury-svc", platformScopeID,
			loadMTLSBootstrapToken(cfg.MTLSBootstrapTokenPath, log))
		if err != nil {
			log.Fatal("mtls: failed to provision client identity", zap.Error(err))
		}
	}
	if cfg.AuthzMTLSEnabled {
		log.Info("mTLS enabled for authorization-svc calls", zap.String("authz_mtls_url", cfg.AuthzMTLSURL))
		authzClient = authz.NewHTTPClientWithClient(cfg.AuthzMTLSURL, log, mtlsHTTPClient)
	} else {
		authzClient = authz.NewHTTPClient(cfg.AuthZServiceURL, log)
	}
	clientsWrapper := clients.New(cfg.APServiceURL, cfg.ARServiceURL, cfg.ObligationsServiceURL, log)
	transferClients := clients.NewTransferClients(cfg.PaymentAdapterServiceURL, cfg.LedgerServiceURL, cfg.IntercompanyServiceURL, cfg.AccountingPeriodURL, log)
	stopWorkloadIdentity := startWorkloadIdentity(cfg, transferClients, log)
	bankingConnectorClient := clients.NewBankingConnectorHTTPClient(cfg.BankingConnectorServiceURL)
	// TR-15b4b (ZS-FIN-CTO-003 Q4): banking-connector-svc's certified bank and rail calendar, asked at approval and at
	// release. With no certified profile for a bank and currency it answers calendar_unknown, so nothing is approved or
	// released for it (fail closed); an unreachable calendar is a 503, never an eligible date.
	railCalendar := clients.NewRailCalendarHTTPClient(cfg.BankingConnectorServiceURL)
	var currencyClient handler.CurrencyClient
	if cfg.CurrencyRegistryURL != "" {
		currencyClient = currency.New(cfg.CurrencyRegistryURL)
	}

	// BNK-01's real account-identifier tokenization. TOKENIZATION_ENFORCED
	// decides only whether NEW/ROTATED identifiers are tokenized. Reading an
	// already-tokenized account's full number (the privileged
	// GetBankAccountNumber route) needs the client regardless of that flag
	// — an account tokenized while enforcement was on stays tokenized after
	// it is turned back off — so the client is built whenever a service URL
	// is configured. Building it makes no call; nothing reaches
	// key-management-svc until a write is enforced or a tokenized account
	// is read in full.
	var tokenizer tokenization.Tokenizer
	if cfg.TokenizationServiceURL != "" {
		tokenizer = tokenization.NewClient(cfg.TokenizationServiceURL)
	}
	if cfg.TokenizationEnforced {
		log.Info("bank account identifier tokenization enforced", zap.String("tokenization_service_url", cfg.TokenizationServiceURL))
	}

	// ── 5. Router + handler ───────────────────────────────────────────────────
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)
	r.Use(otelchi.Middleware("treasury-svc", otelchi.WithChiRoutes(r)))
	r.Use(metrics.HTTPMiddleware)
	r.Use(correlationIDMiddleware)
	r.Use(svcmiddleware.TenantContext())
	r.Use(middleware.Logger)

	// Canonical Service Input Contract (ZS-ARCH-SVC-001 v2.0 §4). Runs after
	// Recoverer and telemetry so a refusal is still traced, and ahead of every
	// handler so no request reaches business logic without a resolved tenant,
	// actor, correlation and — on material writes — an idempotency key.
	// Enforcement mode: ZS_ENVELOPE_ENFORCEMENT (default write-strict).
	r.Use(svcenvelope.Middleware(svcenvelope.ServicePolicy(), svcenvelope.DefaultReporter()))
	// TR-18b (B52): every refusal is an RFC 9457 problem document. Innermost, so each handler's writer carries its
	// request (request_id, correlation_id, instance); unknown routes and wrong methods answer the same way.
	r.Use(problem.Capture)
	r.NotFound(problem.NotFound)
	r.MethodNotAllowed(problem.MethodNotAllowed)

	h := handler.New(pgStore, authzClient, clientsWrapper, transferClients, bankingConnectorClient, log, currencyClient).
		WithTokenization(tokenizer, cfg.TokenizationEnforced).
		// ZS-FIN-CTO-003 Q1/Q4: release checks the transfer type register, the fee policy and the certified rail calendar
		// (due today, rail-local, before the cut-off); approval checks the calendar too (TR-15b4b).
		WithDispatchPolicy(handler.NewTypeRegisterDispatchPolicy(pgStore, railCalendar)).
		WithRailCalendar(railCalendar).
		// TR-05c3 (Q18, T8): a cross-entity journal is posted on the bank value date both legs' evidence carries; until
		// then it is held, and legs on different dates hold it as an accounting exception.
		WithBankValueDates(pgStore).
		WithTransferLegs(pgStore).
		// TR-05d3: a verified return's general-ledger and intercompany correction, sent as treasury's own workload
		// (TR-05d4c, TREASURY_WORKLOAD_IDENTITY) or, for a tenant still on the interim, with the caller's principal.
		WithReturnCorrections(pgStore, transferClients)
	// BNK-10 exchange rates: REF-03 (FX_RATE_SOURCE_MODE=registry) or treasury's own fx_rates (off).
	if cfg.FXRateSourceMode == "registry" {
		registryURL, hc := cfg.TenantRegistryURL, &http.Client{Timeout: cfg.FXRateRegistryTimeout}
		if cfg.TenantRegistryMTLSURL != "" && mtlsHTTPClient != nil {
			clone := *mtlsHTTPClient
			clone.Timeout = cfg.FXRateRegistryTimeout
			registryURL, hc = cfg.TenantRegistryMTLSURL, &clone
		} else {
			log.Warn("exchange rates are read from tenant-entity-registry-svc without an mTLS identity; where its identity gate requires one every read is refused (set TENANT_REGISTRY_MTLS_URL and MTLS_BOOTSTRAP_TOKEN_PATH)")
		}
		rates := ref03.New(registryURL, hc, cfg.FXRateMaxAgeDays)
		h.WithFXRates(rates)
		// TR-08: cash positions translate other currencies at the same source (direct pair only).
		h.WithCashTranslationRates(rates)
		log.Warn("FX_RATE_SOURCE_MODE=registry: FX exposure and cash positions are translated at REF-03's approved SPOT rate; treasury's own fx_rates take no new rates",
			zap.Int("max_age_days", cfg.FXRateMaxAgeDays))
	} else {
		log.Warn("FX_RATE_SOURCE_MODE is not registry: a cash position excludes every balance not in its reporting currency and cannot be published while it holds one (TR-08)")
	}
	handler.RegisterRoutes(r, h)

	// ── 5b. Posting resumer (tracker TR-05b3) ─────────────────────────────────
	// Posts a settled cross-entity transfer's journal and pair, and retries a return correction pending on an outage,
	// as treasury's workload (tenants still forwarding a person's principal are left to Execute / correct); alerts a
	// transfer not posted within TREASURY_POSTING_OVERDUE_AFTER of settling. It stops with the relay: claimed work
	// keeps its lease until it lapses, then the next process takes it.
	pr := cfg.PostingResumer
	go postingresumer.New(pgStore, h, postingresumer.Config{Enabled: pr.Enabled, Interval: pr.Interval,
		OverdueAfter: pr.OverdueAfter, RetryBase: pr.RetryBase, RetryMax: pr.RetryMax},
		postingresumer.NewMetrics(prometheus.DefaultRegisterer), log).Run(relayCtx)
	prometheus.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "treasury_posting_overdue_transfers", ConstLabels: prometheus.Labels{"service": "treasury-svc"},
		Help: "Settled cross-entity transfers not yet completed longer than TREASURY_POSTING_OVERDUE_AFTER after settlement.",
	}, func() float64 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		n, err := pgStore.CountOverduePostings(ctx, pr.OverdueAfter)
		if err != nil {
			log.Warn("posting overdue stats unavailable", zap.Error(err))
			return math.NaN()
		}
		return float64(n)
	}))

	// ── 4c. BankStatementAccepted consumer (BNK-08) ─────────────────────────
	// Subscribes to banking-connector-svc's own events topic (not ours) for
	// BankStatementAccepted and turns it into a real cash_balances row —
	// this replaces the dead CreateCashBalance(0.00) placeholder that used
	// to be written once, at account registration, and never updated
	// again. Same non-fatal-broker posture as every other consumer in this
	// platform (see bank-reconciliation-svc's own ConflictConsumer): a
	// missing broker must not stop treasury-svc's own HTTP surface.
	bankStatementConsumerCtx, stopBankStatementConsumer := context.WithCancel(context.Background())
	defer stopBankStatementConsumer()
	bankStatementReader := kafka.NewReader(kafka.ReaderConfig{
		Brokers: cfg.Kafka.Brokers,
		Topic:   cfg.Kafka.BankStatementEventsTopic,
		GroupID: cfg.Kafka.BankStatementConsumerGroupID,
	})
	bankStatementInbox, err := inbox.New(pgStore, events.ConsumerName, inbox.DefaultConfig())
	if err != nil {
		log.Fatal("bank-statement-accepted consumer: inbox", zap.Error(err))
	}
	bankStatementInbox.SetRegion(cfg.EventResidencyRegion)
	bankStatementConsumer := events.NewBankStatementConsumer(log, pgStore, h, bankStatementInbox)
	go bankStatementConsumer.Run(bankStatementConsumerCtx, bankStatementReader)

	// ── 4d. Payment execution state consumer (BNK-09 ← BNK-07, TR-05) ──────
	// A treasury transfer completes only when payment-status-svc reports
	// its payment SETTLED, and is RETURNED when BNK-07 reports it rejected,
	// returned or cancelled. Same non-fatal-broker posture as above.
	paymentStatusConsumerCtx, stopPaymentStatusConsumer := context.WithCancel(context.Background())
	defer stopPaymentStatusConsumer()
	paymentStatusReader := kafka.NewReader(kafka.ReaderConfig{
		Brokers: cfg.Kafka.Brokers,
		Topic:   cfg.Kafka.PaymentStatusEventsTopic,
		GroupID: cfg.Kafka.PaymentStatusConsumerGroupID,
	})
	paymentStatusInbox, err := inbox.New(pgStore, events.PaymentStatusConsumerName, inbox.DefaultConfig())
	if err != nil {
		log.Fatal("payment-status consumer: inbox", zap.Error(err))
	}
	paymentStatusInbox.SetRegion(cfg.EventResidencyRegion)
	go events.NewPaymentStatusConsumer(log, pgStore, paymentStatusInbox).Run(paymentStatusConsumerCtx, paymentStatusReader)

	// ── 4e. Inbound transfer credit consumer (TR-05c3 ← banking-connector D5) ─
	// Banking's confirmed inbound settlements classified TRANSFER (and their reversals), kept so a person can link one
	// as a transfer's credit leg. Same non-fatal-broker posture as above.
	inboundCreditConsumerCtx, stopInboundCreditConsumer := context.WithCancel(context.Background())
	defer stopInboundCreditConsumer()
	inboundCreditReader := kafka.NewReader(kafka.ReaderConfig{
		Brokers: cfg.Kafka.Brokers,
		Topic:   cfg.Kafka.BankStatementEventsTopic,
		GroupID: cfg.Kafka.InboundTransferCreditConsumerGroupID,
	})
	inboundCreditInbox, err := inbox.New(pgStore, events.InboundTransferCreditConsumerName, inbox.DefaultConfig())
	if err != nil {
		log.Fatal("inbound-transfer-credit consumer: inbox", zap.Error(err))
	}
	inboundCreditInbox.SetRegion(cfg.EventResidencyRegion)
	go events.NewInboundTransferCreditConsumer(log, pgStore, inboundCreditInbox).Run(inboundCreditConsumerCtx, inboundCreditReader)

	// ── 6. Health probes + metrics ────────────────────────────────────────────
	healthH := health.New(pool, log)
	r.Get("/healthz", healthH.Liveness)
	r.Get("/readyz", metrics.WrapReadiness(healthH.Readiness))
	r.Handle("/metrics", metrics.MetricsHandler(healthH.Readiness, promhttp.Handler()))

	// ── 7. HTTP server with graceful shutdown ─────────────────────────────────
	addr := ":" + strconv.Itoa(cfg.Port)
	srv := &http.Server{
		Addr:         addr,
		Handler:      r,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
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
	// Stop the relay after the server: requests finishing during Shutdown
	// may still commit events. Anything not delivered stays in the outbox
	// for the next process — stopping loses nothing.
	cancelRelay()
	stopWorkloadIdentity()
	select {
	case <-relayDone:
	case <-shutdownCtx.Done():
		log.Warn("outbox relay did not stop before the shutdown deadline")
	}
	log.Info("server stopped")
}

func correlationIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Correlation-ID") == "" {
			r.Header.Set("X-Correlation-ID", middleware.GetReqID(r.Context()))
		}
		w.Header().Set("X-Correlation-ID", r.Header.Get("X-Correlation-ID"))
		next.ServeHTTP(w, r)
	})
}

// registerOutboxMetrics exposes the outbox backlog signals ZS-EVENT-001 §6.1
// calls first-class. Read at scrape time; each read is three indexed counts.
// Alert on outbox_oldest_backlog_age_seconds that only grows (relay stopped
// or broker gone while the service otherwise looks healthy) and on any
// quarantined event (needs an owner's decision).
func registerOutboxMetrics(relay *outbox.Relay, log *zap.Logger) {
	read := func(pick func(outbox.Stats) float64) func() float64 {
		return func() float64 {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			st, err := relay.ReadStats(ctx)
			if err != nil {
				log.Warn("outbox stats unavailable", zap.Error(err))
				return math.NaN()
			}
			return pick(st)
		}
	}
	labels := prometheus.Labels{"service": "treasury-svc"}
	prometheus.MustRegister(
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "outbox_backlog_events", Help: "Events committed but not yet published.", ConstLabels: labels,
		}, read(func(s outbox.Stats) float64 { return float64(s.Backlog) })),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "outbox_quarantined_events", Help: "Events quarantined after exhausting retries or a permanent broker rejection.", ConstLabels: labels,
		}, read(func(s outbox.Stats) float64 { return float64(s.Quarantined) })),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "outbox_oldest_backlog_age_seconds", Help: "Age of the oldest undelivered event.", ConstLabels: labels,
		}, read(func(s outbox.Stats) float64 { return s.OldestBacklogAge.Seconds() })),
	)
}
