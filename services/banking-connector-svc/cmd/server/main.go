package main

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	// Rail calendar profiles name IANA time zones (TR-15b4a, B19); the alpine
	// image has no zoneinfo, so the database is compiled in.
	_ "time/tzdata"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/banking-connector-svc/internal/authz"
	"zoiko.io/banking-connector-svc/internal/clients"
	"zoiko.io/banking-connector-svc/internal/config"
	"zoiko.io/banking-connector-svc/internal/currency"
	"zoiko.io/banking-connector-svc/internal/documentvault"
	svcenvelope "zoiko.io/banking-connector-svc/internal/envelope"
	"zoiko.io/banking-connector-svc/internal/handler"
	"zoiko.io/banking-connector-svc/internal/health"
	"zoiko.io/banking-connector-svc/internal/idempotency"
	"zoiko.io/banking-connector-svc/internal/middleware"
	"zoiko.io/banking-connector-svc/internal/mtls"
	"zoiko.io/banking-connector-svc/internal/problem"
	"zoiko.io/banking-connector-svc/internal/store"
	"zoiko.io/banking-connector-svc/internal/telemetry"
	"zoiko.io/banking-connector-svc/internal/tokenization"
	"zoiko.io/eventing/kafkaout"
	"zoiko.io/eventing/outbox"
	"zoiko.io/identity-envelope/apicontract"
)

// platformScopeID mirrors authorization-svc's own constant of the same
// name — this service's mTLS identity is infrastructure, not tenant data.
const platformScopeID = "00000000-0000-0000-0000-00000000f001"

func main() {
	logger, err := telemetry.InitLogger()
	if err != nil {
		panic(err)
	}
	defer func() { _ = logger.Sync() }()

	cfg := config.Load()
	if err := cfg.Validate(); err != nil {
		logger.Fatal("invalid configuration", zap.Error(err))
	}
	logger.Info("starting banking-connector-svc", zap.String("port", cfg.Port))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	poolCfg, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		logger.Fatal("failed to parse db pool config", zap.Error(err))
	}
	poolCfg.MaxConns = 20
	poolCfg.MinConns = 2
	poolCfg.MaxConnLifetime = 30 * time.Minute
	poolCfg.MaxConnIdleTime = 5 * time.Minute
	poolCfg.HealthCheckPeriod = 1 * time.Minute
	dbpool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		logger.Error("unable to connect to database", zap.Error(err))
		os.Exit(1)
	}
	defer dbpool.Close()

	if err := dbpool.Ping(ctx); err != nil {
		logger.Warn("database ping failed on startup", zap.Error(err))
	} else {
		logger.Info("connected to postgres database")
	}

	// The eventing outbox table must exist before the first business write
	// tries to enqueue into it; fail here, at deploy time, not on a request.
	if err := outbox.VerifySchema(ctx, dbpool); err != nil {
		logger.Fatal("eventing outbox schema missing", zap.Error(err))
	}

	// Tokenization of account numbers. TOKENIZATION_ENFORCED decides only
	// whether NEW connections are tokenized. Reading an existing tokenized
	// connection's full number (the privileged account-number route) needs
	// the client regardless of that flag — a connection tokenized while
	// enforcement was on stays tokenized after it is turned off — so the
	// client is built whenever a service URL is configured. Building it makes
	// no call; nothing reaches key-management-svc until a write is enforced
	// or a tokenized row is read in full.
	var tokenizer tokenization.Tokenizer
	if cfg.TokenizationServiceURL != "" {
		tokenizer = tokenization.NewClient(cfg.TokenizationServiceURL)
	}
	if cfg.TokenizationEnforced {
		logger.Info("account-number tokenization enforced", zap.String("tokenization_service_url", cfg.TokenizationServiceURL))
	}
	st := store.NewPgStore(dbpool, store.WithEventRegion(cfg.EventResidencyRegion),
		store.WithTokenization(tokenizer, cfg.TokenizationEnforced))

	// Transactional outbox relay (ZS-EVENT-001 §6). Every BNK-02/03/04
	// event is written to eventing_outbox in the same transaction as the
	// state change it reports; this relay delivers them. kafkaout builds
	// its own writer because delivery must be acknowledged (RequireAll) —
	// a fire-and-forget writer must never back the outbox, or a
	// "published" event could be one no broker actually stored.
	brokers := strings.Split(cfg.KafkaBrokers, ",")
	outboxWriter, err := kafkaout.New(kafkaout.Config{
		Brokers: brokers,
		Topic:   cfg.KafkaEventsTopic,
	})
	if err != nil {
		logger.Fatal("outbox kafka writer", zap.Error(err))
	}
	defer func() { _ = outboxWriter.Close() }()
	relay, err := outbox.NewRelay(dbpool, outboxWriter, outbox.DefaultConfig(), logger)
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

	var authzClient *authz.Client
	if cfg.AuthzMTLSEnabled {
		mtlsHTTPClient, err := mtls.NewClientHTTPClient(ctx, cfg.MTLSManagementServiceURL, "banking-connector-svc", platformScopeID)
		if err != nil {
			logger.Fatal("mtls: failed to provision client identity", zap.Error(err))
		}
		logger.Info("mTLS enabled for authorization-svc calls", zap.String("authz_mtls_url", cfg.AuthzMTLSURL))
		authzClient = authz.NewClientWithHTTPClient(cfg.AuthzMTLSURL, mtlsHTTPClient)
	} else {
		authzClient = authz.NewClient(cfg.AuthzServiceURL)
	}

	h := handler.New(st, authzClient, logger).WithTokenizer(tokenizer).
		// BR-01b: statement amounts must fit the account currency's ISO 4217
		// minor units on the statement date (currency-registry-svc, REF-02).
		WithCurrencyRegistry(currency.New(cfg.CurrencyRegistryURL)).
		// TR-15b4a (B19): a rail calendar profile pins a published REF-10
		// holiday calendar version, read from jurisdiction-rules-svc.
		WithHolidayCalendars(clients.NewHolidayCalendarHTTPClient(cfg.JurisdictionRulesURL))

	// BNK-02 dependencies — real HTTP clients to secret-vault-integration-svc
	// (revoke only — see internal/clients/vault.go's own doc comment on why
	// minting is out of scope here) and treasury-svc (BNK-01 account
	// validation). pgStore already satisfies store.BNK02Store.
	bankAcctClient := clients.NewBankAccountHTTPClient(cfg.TreasuryServiceURL)
	vaultClient := clients.NewVaultHTTPClient(cfg.VaultServiceURL)
	documentVaultClient := documentvault.NewHTTPClient(cfg.DocumentVaultServiceURL, logger)

	r := chi.NewRouter()
	// Zoiko-Request-Id / X-Request-Id: a caller's valid id is kept, otherwise one
	// is minted; every problem document carries it as request_id (TR-18b2b, B18).
	r.Use(apicontract.RequestID)
	r.Use(chimiddleware.RequestID)
	r.Use(chimiddleware.RealIP)
	r.Use(chimiddleware.Logger)
	r.Use(chimiddleware.Recoverer)
	// Unknown routes and methods answer in problem+json too (B18).
	r.NotFound(problem.NotFound)
	r.MethodNotAllowed(problem.MethodNotAllowed)

	// /healthz is registered OUTSIDE the tenant/envelope-gated group below.
	// It used to sit on the same router after r.Use(middleware.TenantContext),
	// which chi applies to every route on that router regardless of
	// registration order -- so Docker's own HEALTHCHECK probe (a plain
	// http.Get with no headers, cmd/healthcheck/main.go) got 401
	// missing_tenant_scope on every single check and the container could
	// never report healthy. Found running this stack for real under
	// docker-compose.phase7.yml; invisible in the native-process run, which
	// polled the port directly rather than through Docker's HEALTHCHECK.
	// A liveness probe must not require a verified tenant identity; nor does
	// the readiness probe.
	r.Get("/healthz", health.Handler())
	r.Get("/readyz", health.ReadyHandler(dbpool))

	r.Group(func(r chi.Router) {
		r.Use(middleware.TenantContext)

		// Canonical Service Input Contract (ZS-ARCH-SVC-001 v2.0 §4). Runs after
		// Recoverer and telemetry so a refusal is still traced, and ahead of every
		// handler so no request reaches business logic without a resolved tenant,
		// actor, correlation and — on material writes — an idempotency key.
		// Enforcement mode: ZS_ENVELOPE_ENFORCEMENT (default write-strict).
		// The vendored envelope middleware writes its own body; this renders its
		// refusal as a problem document without forking the vendored copy (B18).
		r.Use(apicontract.EnvelopeRefusals)
		r.Use(svcenvelope.Middleware(svcenvelope.ServicePolicy(), svcenvelope.DefaultReporter()))

		// Idempotency-Key replay for material writes (INV-08): a retried write
		// with the same key is answered from its first response, not re-run.
		r.Use(idempotency.Middleware(idempotency.NewPgStore(dbpool), logger))
		// Innermost, so handlers' error writers find the request (request_id,
		// correlation_id) whatever writer the middlewares above wrapped (B18).
		r.Use(apicontract.CaptureRequest)

		handler.RegisterAll(r, h, st, bankAcctClient, vaultClient)
		handler.RegisterRoutes(r, h)
		handler.RegisterBNK02Routes(r, h, st, bankAcctClient, vaultClient)
		handler.RegisterBNK0304Routes(r, h, st, documentVaultClient)
		handler.RegisterControlPopulationRoutes(r, h, st)
	})

	srv := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      r,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatal("server error", zap.Error(err))
		}
	}()

	logger.Info("banking-connector-svc running", zap.String("addr", srv.Addr))
	<-stop

	logger.Info("shutting down banking-connector-svc...")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("server forced to shutdown", zap.Error(err))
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

	logger.Info("banking-connector-svc stopped cleanly")
}
