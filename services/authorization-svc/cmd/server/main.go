// Package main is the entry point for authorization-svc.
//
// Wiring order:
//  1. Load config from environment
//  2. Initialise structured logger (zap)
//  3. Connect to PostgreSQL pool (pgxpool) — Tier 0 pool sizing
//  4. Construct PgStore, Kafka producer, jurisdiction-rules-svc validator
//  5. Construct HTTP handler + mount routes on chi router
//  6. Mount health probes (/healthz, /readyz)
//  7. Start HTTP server with graceful shutdown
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
	"sync/atomic"
	"syscall"
	"time"

	"github.com/exaring/otelpgx"
	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/riandyrn/otelchi"
	"github.com/segmentio/kafka-go"
	"go.uber.org/zap"
	idenv "zoiko.io/identity-envelope"
	apicontract "zoiko.io/identity-envelope/apicontract"
	"zoiko.io/identity-envelope/decisionledger"
	"zoiko.io/identity-envelope/mtlsclient"

	"zoiko.io/authorization-svc/internal/assignmentexpiry"
	"zoiko.io/authorization-svc/internal/cache"
	"zoiko.io/authorization-svc/internal/config"
	svcenvelope "zoiko.io/authorization-svc/internal/envelope"
	"zoiko.io/authorization-svc/internal/events"
	"zoiko.io/authorization-svc/internal/handler"
	"zoiko.io/authorization-svc/internal/health"
	"zoiko.io/authorization-svc/internal/idempotency"
	idgate "zoiko.io/authorization-svc/internal/identity"
	"zoiko.io/authorization-svc/internal/jurisdiction"
	"zoiko.io/authorization-svc/internal/ledger"
	"zoiko.io/authorization-svc/internal/mtls"
	"zoiko.io/authorization-svc/internal/outbox"
	"zoiko.io/authorization-svc/internal/registry"
	"zoiko.io/authorization-svc/internal/retention"
	"zoiko.io/authorization-svc/internal/siem"
	"zoiko.io/authorization-svc/internal/store"
	"zoiko.io/authorization-svc/internal/telemetry"
	"zoiko.io/authorization-svc/internal/workload"
)

// platformScopeID is the legal_entity_id presented when provisioning this
// service's own mTLS identity — an infrastructure certificate, not scoped
// to any one tenant's data, same convention as AUTHZ_PLATFORM_SCOPE_ID
// elsewhere in this codebase.
const platformScopeID = "00000000-0000-0000-0000-00000000f001"

// partitionWatchInterval is how often each consumer group re-reads partition
// metadata and rejoins if it changed.
//
// 30s rather than kafka-go's 5s default. The condition it recovers from — a
// join assigned no partitions — is rare and not time-critical to within
// seconds, and this poll is a metadata round-trip per interval per reader
// against a Tier-0 broker. 30s bounds a silent stall at half a minute while
// costing two requests a minute.
const partitionWatchInterval = 30 * time.Second

func main() {
	cfg, err := config.Load()
	if err != nil {
		_, _ = os.Stderr.WriteString("fatal: failed to load config: " + err.Error() + "\n")
		os.Exit(1)
	}

	log, err := zap.NewProduction()
	if err != nil {
		_, _ = os.Stderr.WriteString("fatal: failed to init logger: " + err.Error() + "\n")
		os.Exit(1)
	}
	defer func() { _ = log.Sync() }()

	if err := cfg.Validate(); err != nil {
		log.Fatal("invalid configuration", zap.Error(err))
	}

	log.Info("authorization-svc starting",
		zap.Int("port", cfg.Port),
		zap.String("db_host", cfg.DB.Host),
		zap.String("jurisdiction_rules_url", cfg.JurisdictionRulesURL),
	)

	shutdownTracing, err := telemetry.InitTracing(context.Background(), "authorization-svc", cfg.OTELExporterEndpoint)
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

	metrics := telemetry.NewMetrics("authorization-svc")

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

	pingCtx, pingCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer pingCancel()
	if err := pool.Ping(pingCtx); err != nil {
		log.Fatal("db unreachable at startup", zap.Error(err))
	}
	log.Info("db pool connected")

	pgStore := store.New(pool, log)

	// The evaluation reads on the /v1/authorize path go through a short-lived
	// in-process cache. It invalidates itself on every write that passes
	// through it, so a grant changed via this service's own admin API takes
	// effect on the next request; the TTL is what bounds a change made
	// elsewhere. It does NOT cache the decision or the decision-log insert —
	// see internal/cache's package comment, which is the part worth reading
	// before changing this line.
	authzStore := cache.New(pgStore, cfg.CacheTTL, log)
	// The assignment / policy version watermark in every cache key (000028):
	// writes on any replica retire cached entries within a second.
	watermarkCtx, stopWatermark := context.WithCancel(context.Background())
	defer stopWatermark()
	if authzStore.Enabled() {
		go authzStore.RunWatermark(watermarkCtx, pgStore.VersionWatermark, time.Second)
	}
	if authzStore.Enabled() {
		log.Info("authorization read cache enabled", zap.Duration("ttl", cfg.CacheTTL))
	} else {
		log.Info("authorization read cache DISABLED — every evaluation reads the database")
	}

	// AllowAutoTopicCreation is required even though the broker itself has
	// auto.create.topics.enable=true: segmentio/kafka-go's Writer defaults
	// this to false and never asks the broker to auto-create in its
	// metadata request, so every write to a not-yet-existing topic fails
	// with "Unknown Topic Or Partition" regardless of the broker-side
	// setting.
	//
	// BatchTimeout: kafka-go holds an incomplete batch for up to a second by
	// default, so every single-message write waited that long — the outbox
	// relay drained about one event per second (Governance audit N-04). 10ms
	// keeps batching for bursts without a per-write second.
	//
	// Hash, not LeastBytes: LeastBytes ignores the message key, so successive
	// events about the same subject could land on different partitions and be
	// consumed out of order. Hashing the key keeps one key on one partition.
	kafkaWriter := &kafka.Writer{
		Addr:                   kafka.TCP(cfg.Kafka.Brokers...),
		Topic:                  cfg.Kafka.Topic,
		Balancer:               &kafka.Hash{},
		BatchTimeout:           10 * time.Millisecond,
		AllowAutoTopicCreation: true,
	}
	defer func() { _ = kafkaWriter.Close() }()

	publisher := events.NewPublisher(log, cfg.Kafka.Topic, kafkaWriter)
	jurisdictionValidator := jurisdiction.NewHTTPValidator(cfg.JurisdictionRulesURL, log)

	r := chi.NewRouter()
	r.Use(apicontract.RequestID)
	r.Use(apicontract.DefaultCache)
	r.Use(chimiddleware.RealIP)
	r.Use(chimiddleware.Recoverer)
	r.Use(otelchi.Middleware("authorization-svc", otelchi.WithChiRoutes(r)))
	r.Use(metrics.HTTPMiddleware)
	r.Use(correlationIDMiddleware)
	r.Use(chimiddleware.Logger)

	// Which SERVICE may ask for a decision (register A-02). Both listeners
	// share this router; on the plaintext one r.TLS is nil, so in require
	// mode every evaluation call there is refused 401. Ahead of the envelope
	// so the actor it resolves is the certificate's name, not a header.
	workloadGate := workload.New(workload.Mode(cfg.EvaluationMTLS), cfg.PEPAllowList, log)
	r.Use(workloadGate.Middleware)
	log.Info("evaluation workload gate configured",
		zap.String("mode", string(workloadGate.Mode())), zap.Strings("registered_peps", workloadGate.Registered()))

	// WHO is calling the admin, session and console routes (register A-01):
	// the identity envelope in Authorization, verified against
	// identity-context-svc's JWKS, or a registered delegate's verified
	// certificate — never X-Principal-Id on its own. Evaluation routes keep
	// the workload gate above. Ahead of the envelope contract so the actor
	// it resolves is the verified principal.
	//
	// mtlsIdentity is filled once the mTLS listener's certificate is
	// provisioned (below); an https JWKS URL presents it as a client
	// certificate to identity-context-svc's mTLS listener.
	var mtlsIdentity atomic.Pointer[mtls.RotatingIdentity]
	if cfg.IdentityAssertion != string(idgate.ModeOff) {
		jwksHTTP := &http.Client{Timeout: 5 * time.Second}
		if strings.HasPrefix(cfg.IdentityJWKSURL, "https://") && cfg.MTLSEnabled {
			jwksHTTP.Transport = &http.Transport{TLSClientConfig: mtls.ClientTLSConfig(mtlsIdentity.Load)}
		}
		keys := idgate.NewJWKS(cfg.IdentityJWKSURL, 5*time.Minute, jwksHTTP)
		identityGate := idgate.NewGate(idgate.Mode(cfg.IdentityAssertion), keys,
			cfg.IdentityIssuer, cfg.IdentityAudience, cfg.AdminDelegates, log)
		// AU-01: a verified envelope's session is checked at identity-context-svc
		// (cached for the revocation TTL), so a logout or suspension stops the
		// admin routes now, not when the envelope expires.
		if cfg.IdentityRevocation != "off" {
			fail := idenv.FailClosed
			if cfg.IdentityRevocationFail == "open" {
				fail = idenv.FailOpen
			}
			identityGate.WithRevocation(idenv.NewRevocation(idenv.RevocationOptions{
				Source:    idenv.NewIntrospector(cfg.IdentityIntrospectURL, jwksHTTP),
				ActiveTTL: cfg.IdentityRevocationTTL,
				Fail:      fail,
			}))
			log.Info("identity session revocation check on", zap.String("introspect_url", cfg.IdentityIntrospectURL),
				zap.Duration("ttl", cfg.IdentityRevocationTTL), zap.String("fail", string(fail)))
		} else {
			log.Warn("AUTHZ_IDENTITY_REVOCATION=off — a revoked session keeps working until its envelope expires (ENV=local only)")
		}
		r.Use(identityGate.Middleware)
		log.Info("identity assertion gate configured",
			zap.String("mode", cfg.IdentityAssertion), zap.String("jwks_url", cfg.IdentityJWKSURL),
			zap.Strings("admin_delegates", identityGate.Delegates()))
		if cfg.IdentityAssertion == string(idgate.ModeWarn) {
			log.Warn("AUTHZ_IDENTITY_ASSERTION=warn — admin routes without an identity envelope are admitted on X-Principal-Id alone; set require once every caller sends one")
		}
	} else {
		log.Warn("AUTHZ_IDENTITY_ASSERTION=off — admin routes trust X-Principal-Id (ENV=local only)")
	}

	// Canonical Service Input Contract (ZS-ARCH-SVC-001 v2.0 §4). Runs after
	// Recoverer and telemetry so a refusal is still traced, and ahead of every
	// handler so no request reaches business logic without a resolved tenant,
	// actor, correlation and — on material writes — an idempotency key.
	// Enforcement mode: ZS_ENVELOPE_ENFORCEMENT (default write-strict).
	//
	// handler.EnvelopePolicy, not svcenvelope.ServicePolicy: the generated
	// policy classifies POST /v1/authorize as a material write, which refused
	// almost every caller of the evaluation endpoint. See handler.MaterialWrite.
	// Refusals rendered as RFC 9457 problem+json, like every other error here.
	r.Use(apicontract.EnvelopeRefusals)
	r.Use(svcenvelope.Middleware(handler.EnvelopePolicy(), svcenvelope.DefaultReporter()))
	// Idempotency-Key honoured on material writes (migration 000021): a retry
	// is answered from the first response instead of creating a second grant
	// or rule. After the envelope, so a refused request claims no key.
	r.Use(idempotency.Middleware(pgStore, handler.MaterialWrite, log))

	siemClient := siem.New(cfg.SIEMServiceURL, "authorization-svc", log)
	// Drains the SIEM queue on shutdown. Streaming is fire-and-forget, so
	// without this a SIGTERM would discard security events already accepted
	// from a request that has long since been answered.
	defer siemClient.Close()
	h := handler.New(authzStore, publisher, jurisdictionValidator, siemClient, cfg.PlatformScopeEntityID, cfg.EnforceTenantOnAuthorize, log)
	h.SetProbeWorkloads(cfg.ProbeWorkloads)
	log.Info("probe checks honoured from", zap.Strings("workloads", cfg.ProbeWorkloads))
	// Decision events go through the transactional outbox (migration 000020):
	// written with the decision, published by the relay below, so a Kafka
	// outage delays authorization.denied and sod.violation.detected rather than
	// losing them.
	h.UseOutbox(events.DecisionEvents)
	if cfg.CommandContractEnforce {
		h.SetCommandContract(handler.CommandContractEnforce)
	} else {
		log.Warn("AUTHZ_COMMAND_CONTRACT=warn — admin commands without reason_code are admitted and marked; set enforce once callers send it")
	}
	h.SetStepUpPolicy(handler.StepUpPolicy{
		Actions:            cfg.StepUpActions,
		MaxAuthnAgeSeconds: cfg.StepUpMaxAuthnAgeSeconds,
		UnknownAgeStepsUp:  cfg.StepUpUnknownAge != "permit",
	})
	if cfg.StepUpUnknownAge == "permit" {
		log.Warn("AUTHZ_STEP_UP_UNKNOWN_AGE=permit — a step-up action with no stated authentication age is treated as recent; set step_up once PEPs forward X-Authn-Age-Seconds")
	}
	// Session issue (registers A-03, B-01): a recent MFA step-up before a JIT
	// or break-glass session is issued or approved, and maximum lengths that
	// refuse rather than shorten.
	h.SetSessionStepUp(handler.SessionStepUpPolicy{
		Off:    cfg.SessionStepUp == "off",
		MaxAge: time.Duration(cfg.SessionStepUpMaxAgeSeconds) * time.Second,
	})
	h.SetSessionLimits(handler.SessionLimits{
		JIT: cfg.MaxJITSeconds, BreakGlass: cfg.MaxBreakGlassSeconds, Support: cfg.MaxSupportSeconds,
	})
	// AU-02: break-glass waits for this many independent, stepped-up approvers.
	h.SetBreakGlassApprovals(cfg.BreakGlassApprovals)
	if cfg.SessionStepUp == "off" {
		log.Warn("AUTHZ_SESSION_STEP_UP=off — privileged and break-glass sessions are issued without a second factor (ENV=local only)")
	}
	if cfg.EntityRegistryURL != "" {
		registryClient := registry.NewHTTPClient(cfg.EntityRegistryURL, log)
		registryURL := cfg.EntityRegistryURL
		if cfg.EntityRegistryMTLSURL != "" {
			// The registry's plain listener refuses a call with no caller
			// envelope; this check has none, so it asks as this service.
			registryIdentity := mtlsclient.Start(context.Background(), mtlsclient.Options{
				ServiceName:        "authorization-svc",
				ManagementURL:      cfg.MTLSManagementServiceURL,
				BootstrapTokenPath: cfg.MTLSBootstrapTokenPath,
			}, log)
			registryClient.WithPeer(cfg.EntityRegistryMTLSURL, registryIdentity.HTTPClient(2*time.Second))
			registryURL = cfg.EntityRegistryMTLSURL
		}
		h.SetEntityRegistry(registryClient)
		log.Info("entity registry check wired", zap.String("url", registryURL))
	} else {
		log.Warn("AUTHZ_ENTITY_REGISTRY_URL unset — tenants of unprojected entities are not verified; tenantless questions about them are evaluated across tenants")
	}
	// ZS-IAM-001 §31: the FX basis authority limits convert with is the
	// operator's choice, stated once here and named in every converted decision.
	fxRates, err := handler.ParseFXReferenceRates(cfg.FXReferenceRates)
	if err != nil {
		log.Fatal("AUTHZ_FX_REFERENCE_RATES is invalid", zap.Error(err))
	}
	if fxRates != nil {
		h.SetFXReferenceRates(fxRates)
		log.Info("authority-limit FX reference rates configured", zap.Int("currencies", len(fxRates)))
	}
	// §26 decision, cache, outbox, session and projection telemetry.
	authzMetrics := telemetry.NewAuthzMetrics(prometheus.DefaultRegisterer, "authorization-svc", authzStore.Telemetry)
	authzMetrics.RegisterSIEMDrops(prometheus.DefaultRegisterer, "authorization-svc", siemClient.Dropped)
	h.SetMetrics(authzMetrics)
	handler.RegisterRoutes(r, h)

	relayCtx, stopRelay := context.WithCancel(context.Background())
	defer stopRelay()
	go authzMetrics.RunSampler(relayCtx, pgStore.OperationalSnapshot, authzStore.Telemetry, cfg.OpsSampleInterval, log)
	go outbox.NewRelay(pool, kafkaWriter, time.Second, 100, log).Run(relayCtx)

	// Decision capture (DL-3, 25 Nov 2026; Doc 01 s7, D-DL-1): every DENY and
	// REQUIRE_APPROVAL is queued in decision_log_outbox (000047) in its
	// decision's transaction, and relayed to governance-decision-log-svc as
	// LEDGER_PRINCIPAL_ID with this service's own workload certificate. A
	// ledger outage leaves records waiting; it never fails a decision.
	ledgerQueue := decisionledger.NewPgQueue(pool)
	ledgerMetrics := ledger.NewMetrics(prometheus.DefaultRegisterer)
	go decisionledger.RunSampler(relayCtx, ledgerQueue, ledgerMetrics, 15*time.Second, cfg.LedgerRetention, log)
	if cfg.LedgerPrincipalID != "" {
		pgStore.SetDecisionLedger(ledger.Builder(cfg.LedgerPrincipalID, cfg.PlatformScopeEntityID))
		pgStore.SetDenyCollapseWindow(cfg.LedgerDenyCollapseWindow)
		log.Info("ledger: identical denials collapse per window", zap.Duration("window", cfg.LedgerDenyCollapseWindow))
	} else {
		log.Warn("LEDGER_PRINCIPAL_ID unset — denials are not relayed to the governance decision log")
	}
	if cfg.DecisionLogMTLSURL != "" && cfg.LedgerPrincipalID != "" {
		ledgerIdentity := mtlsclient.Start(relayCtx, mtlsclient.Options{
			ServiceName:        "authorization-svc",
			ManagementURL:      cfg.MTLSManagementServiceURL,
			BootstrapTokenPath: cfg.MTLSBootstrapTokenPath,
		}, log)
		ledgerRelay := decisionledger.NewRelay(ledgerQueue, &decisionledger.HTTPSender{
			BaseURL: cfg.DecisionLogMTLSURL, Principal: cfg.LedgerPrincipalID,
			KeyPrefix: "authorization-ledger", Purpose: "access_decision_evidence",
			Client: ledgerIdentity.HTTPClient(5 * time.Second),
		}, cfg.LedgerRelayInterval, log)
		ledgerRelay.Observe(ledgerMetrics)
		ledgerRelay.SetMaxPerSecond(cfg.LedgerRelayMaxPerSecond)
		ledgerRelay.Start()
		defer ledgerRelay.Stop()
		log.Info("decision-log relay: governance ledger over mTLS", zap.String("url", cfg.DecisionLogMTLSURL),
			zap.String("principal", cfg.LedgerPrincipalID))
	} else if cfg.LedgerPrincipalID != "" {
		log.Warn("GOVERNANCE_DECISION_LOG_MTLS_URL unset — denials wait in decision_log_outbox until a relay runs")
	}
	// Records what has run out: GOV-04 exceptions past expiry
	// (sod.exception.expired) and privileged assignments whose approval
	// window passed. Decisions already ignore both from the instant they
	// expire; this makes the state and the event say so.
	go pgStore.RunExpirySweeper(relayCtx)

	if cfg.PlatformScopeEntityID == "" {
		// Not fatal, but worth one loud line at boot: without it every
		// platform-wide act (authoring a platform-wide SoD or ABAC rule) is
		// refused, and every /v1/authorize call naming
		// handler.PlatformScopeSentinel answers 400. That is the correct
		// fail-closed default, and it is also invisible from the outside.
		log.Warn("AUTHZ_PLATFORM_SCOPE_ENTITY_ID is unset — platform-wide rule authoring and legal_entity_id=PLATFORM requests will be refused")
	}

	healthH := health.New(pool, log)
	r.Get("/healthz", healthH.Liveness)
	r.Get("/readyz", metrics.WrapReadiness(healthH.Readiness))
	r.Handle("/metrics", metrics.MetricsHandler(healthH.Readiness, promhttp.Handler()))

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

	// mTLS pilot (material-path only, docs/original_doc/zoiko_suite_doc5.txt:
	// 76,251): a SECOND listener, same router, gated behind MTLS_ENABLED so
	// every caller still on the plain port above keeps working unchanged.
	var mtlsSrv *http.Server
	if cfg.MTLSEnabled {
		// The token file is re-read on every provisioning, so a rotated
		// bootstrap token is picked up by the next renewal.
		provision := func(ctx context.Context) (*mtls.ServerIdentity, error) {
			return mtls.ProvisionServerIdentity(ctx, cfg.MTLSManagementServiceURL, "authorization-svc", platformScopeID,
				loadMTLSBootstrapToken(cfg.MTLSBootstrapTokenPath, log))
		}
		first, err := provision(context.Background())
		if err != nil {
			log.Fatal("mtls: failed to provision server identity", zap.Error(err))
		}
		identity, err := mtls.NewRotatingIdentity(first)
		if err != nil {
			log.Fatal("mtls: failed to build server tls config", zap.Error(err))
		}
		mtlsIdentity.Store(identity)
		// Renewed before it expires (Governance audit N-11): the 90-day
		// certificate used to be frozen at boot, so the listener refused every
		// handshake from day 91 until a restart.
		go identity.Run(relayCtx, provision, log)
		log.Info("mtls: server identity provisioned", zap.Time("not_after", identity.NotAfter()), zap.Time("renew_at", identity.RenewAt()))
		// Revocation (register M-03): client certificates on
		// mtls-management-svc's CRL are refused at the handshake, and so is
		// every client certificate while no current CRL is held.
		if cfg.MTLSRevocationCheck != "off" {
			revocation := mtls.NewRevocationChecker(cfg.MTLSCRLURL, identity.CACertificates)
			if err := revocation.Refresh(context.Background()); err != nil {
				log.Warn("mtls: initial CRL fetch failed — client certificates are refused until one is fetched", zap.Error(err))
			}
			identity.SetPeerVerifier(revocation.VerifyConnection)
			go revocation.Run(relayCtx, time.Duration(cfg.MTLSCRLRefreshSeconds)*time.Second, log)
			log.Info("mtls: client certificate revocation check on", zap.String("crl_url", cfg.MTLSCRLURL))
		} else {
			log.Warn("mtls: MTLS_REVOCATION_CHECK=off — a revoked client certificate is admitted until it expires (ENV=local only)")
		}
		tlsConfig := identity.TLSConfig()
		mtlsAddr := ":" + strconv.Itoa(cfg.MTLSPort)
		mtlsSrv = &http.Server{
			Addr:         mtlsAddr,
			Handler:      r,
			TLSConfig:    tlsConfig,
			ReadTimeout:  15 * time.Second,
			WriteTimeout: 15 * time.Second,
			IdleTimeout:  60 * time.Second,
		}
		go func() {
			log.Info("mTLS listener starting", zap.String("addr", mtlsAddr))
			if err := mtlsSrv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
				serverErr <- err
			}
		}()
	}

	// ── delegation projection consumer ──────────────────────────────────────
	//
	// Consumes delegated-authority-svc's authority.delegated /
	// authority.revoked / authority.expired into this service's own
	// delegated_authorities table, so /v1/authorize's delegation layer
	// resolves the grants the authoritative service actually made. See
	// internal/events.Consumer for why these three events and not the other
	// four v1 declined to consume.
	//
	// Started in a goroutine and never allowed to be fatal: this is the
	// platform's authorization engine and it must answer whether or not a
	// broker is reachable. An unreachable broker means the projection goes
	// stale, which the consumer logs; it does not mean requests stop being
	// evaluated.
	consumerCtx, stopConsumer := context.WithCancel(context.Background())
	defer stopConsumer()
	if cfg.Kafka.DelegationTopic == "" {
		log.Info("delegation projection disabled (KAFKA_DELEGATION_TOPIC empty) — delegated_authorities is fed only by this service's own admin API")
	} else {
		reader := kafka.NewReader(kafka.ReaderConfig{
			Brokers: cfg.Kafka.Brokers,
			GroupID: cfg.Kafka.DelegationGroupID,
			Topic:   cfg.Kafka.DelegationTopic,
			// A consumer group commits offsets, so a restart resumes where it
			// stopped rather than replaying the whole topic — and the writes
			// are idempotent either way (upsert on the upstream delegation
			// id), so a replay converges instead of duplicating grants.
			MinBytes: 1,
			MaxBytes: 10e6,
			MaxWait:  500 * time.Millisecond,
			// See kafkaErrorLogger: without this, a consumer group that joins
			// and is assigned nothing does so in complete silence.
			ErrorLogger: kafkaErrorLogger(log, cfg.Kafka.DelegationTopic),
			// See the comment on the lifecycle reader below. Same hazard,
			// same recovery: a first join that is assigned no partitions
			// otherwise stays that way for the life of the process.
			WatchPartitionChanges:  true,
			PartitionWatchInterval: partitionWatchInterval,
		})
		// authzStore, not pgStore: a projected delegation must invalidate the
		// cached delegation lookups, or an upstream revocation would keep
		// granting for up to a TTL after it was applied.
		consumer := events.NewConsumer(log, authzStore)
		consumer.SetObserver(authzMetrics)
		go consumer.Run(consumerCtx, reader)
	}

	// ── lifecycle consumer ──────────────────────────────────────────────────
	//
	// The other three consumed events Doc 03 §8.3 names, which four passes
	// recorded as having no producer. They do — under concrete names, on three
	// topics; see internal/events.LifecycleConsumer for the mapping and for
	// the one candidate that genuinely is not consumable.
	//
	// Two distinct jobs, one subscription:
	//
	//   principal.status.changed  is PROJECTED into
	//                             principal_status_projection and read as
	//                             layer 0 of /v1/authorize — a principal
	//                             identity-context-svc has suspended is denied
	//                             every action. Session eviction does not
	//                             cover this: 111 services call this endpoint
	//                             east-west on envelopes resolved before the
	//                             suspension.
	//   the rest                  INVALIDATE this replica's cached grant
	//                             reads. Admin writes reach ONE replica and
	//                             are announced to all of them, so consuming
	//                             the announcement is what stops the cache TTL
	//                             being the only bound on cross-replica
	//                             staleness.
	//
	// authzStore, not pgStore, and for both jobs: the projection has to
	// invalidate the cached layer-0 read or a suspension would take up to a
	// TTL to bite, and the invalidation hook only exists on the cache.
	//
	// Same posture as the delegation consumer on failure: never fatal, retried
	// forever, and a broker that is down means these two mechanisms degrade to
	// where they were before this consumer existed rather than stopping the
	// service.
	if len(cfg.Kafka.LifecycleTopics) == 0 {
		log.Info("lifecycle consumer disabled (KAFKA_LIFECYCLE_TOPICS empty) — principal suspensions will not be projected (layer 0 stays inert) and cross-replica cache invalidation falls back to the TTL")
	} else {
		lifecycleReader := kafka.NewReader(kafka.ReaderConfig{
			Brokers: cfg.Kafka.Brokers,
			GroupID: cfg.Kafka.LifecycleGroupID,
			// GroupTopics, not Topic: one logical subscription over three
			// topics, one offset stream per topic managed by the group. Topic
			// and GroupTopics are mutually exclusive in kafka-go.
			GroupTopics: cfg.Kafka.LifecycleTopics,
			MinBytes:    1,
			MaxBytes:    10e6,
			MaxWait:     500 * time.Millisecond,
			ErrorLogger: kafkaErrorLogger(log, strings.Join(cfg.Kafka.LifecycleTopics, ",")),

			// ── recovery from a bad first join ──────────────────────────────
			//
			// MEASURED, not precautionary. On the first run of this consumer
			// the group joined, reported Stable with one member and **zero
			// partitions assigned**, and consumed nothing — while the service
			// log said only "lifecycle consumer started". A second run under a
			// different group id was assigned all three partitions
			// immediately, from the same image against the same broker, which
			// is what identifies this as a join-time race rather than a
			// configuration error.
			//
			// kafka-go defaults WatchPartitionChanges to FALSE, so a member
			// that is assigned nothing never re-checks: it heartbeats happily,
			// the group stays Stable, ReadMessage blocks forever, and the
			// broker reports a healthy group with a member holding no
			// partitions. Nothing in the Run loop can detect it — that loop
			// only sees errors RETURNED from ReadMessage, and this failure
			// returns nothing at all.
			//
			// On this service that failure mode means principal suspensions
			// silently never take effect, which is the one thing layer 0
			// exists to prevent. With the watch on, the reader re-reads
			// partition metadata every interval and rejoins when it differs,
			// so the bad assignment is corrected within one interval instead
			// of persisting until somebody restarts the pod.
			WatchPartitionChanges:  true,
			PartitionWatchInterval: partitionWatchInterval,
		})
		lifecycleConsumer := events.NewLifecycleConsumer(log, authzStore)
		lifecycleConsumer.SetObserver(authzMetrics)
		go lifecycleConsumer.Run(consumerCtx, lifecycleReader)
		log.Info("lifecycle consumer wired", zap.Strings("topics", cfg.Kafka.LifecycleTopics))

		// Cross-replica cache invalidation. Its own consumer group PER
		// REPLICA, so every replica sees every message (a broadcast); the
		// lifecycle consumer's shared group hands each message to one replica
		// only, which left every other replica serving a revoked grant until
		// its TTL. Starts at the latest offset: a new replica has nothing
		// cached to invalidate.
		//
		// The group is named after the replica. AUTHZ_REPLICA_ID gives it a
		// stable name (a StatefulSet ordinal, a slot number) so a restart
		// rejoins its own group; the hostname fallback is a new group per pod
		// on a Deployment, and every restart then leaves one behind on the
		// broker until its offsets expire (Governance audit N-15).
		host := cfg.ReplicaID
		if host == "" {
			host, _ = os.Hostname()
		}
		invalidationTopics := append(append([]string{}, cfg.Kafka.LifecycleTopics...), cfg.Kafka.Topic)
		if cfg.Kafka.DelegationTopic != "" {
			invalidationTopics = append(invalidationTopics, cfg.Kafka.DelegationTopic)
		}
		invalidationReader := kafka.NewReader(kafka.ReaderConfig{
			Brokers:                cfg.Kafka.Brokers,
			GroupID:                cfg.Kafka.LifecycleGroupID + "-invalidate-" + host,
			GroupTopics:            invalidationTopics,
			StartOffset:            kafka.LastOffset,
			MinBytes:               1,
			MaxBytes:               10e6,
			MaxWait:                500 * time.Millisecond,
			ErrorLogger:            kafkaErrorLogger(log, strings.Join(invalidationTopics, ",")),
			WatchPartitionChanges:  true,
			PartitionWatchInterval: partitionWatchInterval,
		})
		go events.NewCacheInvalidator(log, authzStore).Run(consumerCtx, invalidationReader)
		log.Info("cache invalidator wired", zap.Strings("topics", invalidationTopics))
	}

	// ── access_decision_log retention ──────────────────────────────────────
	//
	// One row per evaluation on a table that is correctly append-only, which
	// together describe unbounded growth. 000009 partitioned it by month and
	// wrote both maintenance helpers; nothing called either until this
	// sweeper existed, so the runway was whatever the migration created and
	// the retention window was configuration with no effect.
	//
	// pgStore, NOT authzStore: these are catalogue-level maintenance calls on
	// the parent table, and routing them through the evaluation cache would
	// invalidate every namespace on a sweep for no reason — nothing the sweep
	// touches is a cached read.
	if cfg.RetentionSweepInterval <= 0 {
		log.Warn("retention sweeper disabled (AUTHZ_RETENTION_SWEEP_INTERVAL_HOURS=0) — the access_decision_log partition runway will not be extended, and rows will land in the default partition once the pre-created months elapse")
	} else {
		retentionCtx, stopRetention := context.WithCancel(context.Background())
		defer stopRetention()
		sweeper := retention.New(pgStore, log, cfg.RetentionSweepInterval,
			cfg.PartitionMonthsAhead, cfg.AccessDecisionRetentionMonths)
		sweeper.SetPurge(cfg.OutboxRetention, cfg.IdempotencyRetention)
		go sweeper.Run(retentionCtx)
	}

	// ── role-assignment expiry (ORG-06 AssignmentExpired) ──────────────────
	//
	// Announces, once each, assignments whose window has closed, as
	// iam.assignment.expired. Enforcement does not wait for this: an assignment
	// stops granting at its effective_to. This tells consumers that hold their
	// own projection. Safe on every replica: the database claims rows with
	// SKIP LOCKED.
	expiryCtx, stopExpiry := context.WithCancel(context.Background())
	defer stopExpiry()
	go assignmentexpiry.New(pgStore, log).Run(expiryCtx)

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-serverErr:
		log.Fatal("server error", zap.Error(err))
	case sig := <-quit:
		log.Info("shutdown signal received", zap.String("signal", sig.String()))
	}

	// Stop consuming before the HTTP servers drain, so no message is applied
	// against a pool that is about to close.
	stopConsumer()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error("graceful shutdown failed", zap.Error(err))
	}
	if mtlsSrv != nil {
		if err := mtlsSrv.Shutdown(shutdownCtx); err != nil {
			log.Error("mtls listener shutdown failed", zap.Error(err))
		}
	}
	log.Info("server stopped")
}

// kafkaErrorLogger adapts zap to kafka-go's LoggerFunc for a reader's
// ErrorLogger.
//
// ── WHY THIS EXISTS ─────────────────────────────────────────────────────────
//
// kafka-go reports consumer-group problems — a failed JoinGroup, a metadata
// fetch that returned no partitions, a coordinator that moved — only through
// Logger and ErrorLogger. Both default to nil, which DISCARDS them.
//
// That was measured, not assumed: the lifecycle consumer joined its group,
// reported Stable with one member and ZERO partitions assigned, and consumed
// nothing, while the service log showed only "lifecycle consumer started".
// internal/events' Run loop cannot help — it logs errors returned from
// ReadMessage, and this failure never surfaces there: ReadMessage simply blocks
// forever on a member with no assignment.
//
// So a consumer that is doing nothing at all looks exactly like a consumer with
// nothing to do. On this service that means a suspension silently never taking
// effect. ErrorLogger is now wired on every reader.
//
// Only ErrorLogger, not Logger: kafka-go's Logger is per-fetch debug chatter
// on a hot loop, and turning it on would bury the errors this is here to
// surface.
func kafkaErrorLogger(log *zap.Logger, topics string) kafka.LoggerFunc {
	return func(msg string, args ...any) {
		log.Error("kafka consumer error",
			zap.String("topics", topics),
			zap.String("detail", fmt.Sprintf(msg, args...)))
	}
}

func correlationIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Correlation-ID") == "" {
			r.Header.Set("X-Correlation-ID", chimiddleware.GetReqID(r.Context()))
		}
		w.Header().Set("X-Correlation-ID", r.Header.Get("X-Correlation-ID"))
		next.ServeHTTP(w, r)
	})
}

// loadMTLSBootstrapToken reads the shared mTLS self-provisioning secret
// from a file (see deployments/docker-compose.yml's mtls-bootstrap-keygen)
// rather than an env var, so the value never appears in `docker inspect`/
// process-list output. Returns "" when unset or unreadable — the
// provisioning call this feeds then falls through to mtls-management-svc's
// normal principal/authorize path and fails loudly, the same way it would
// have before this bootstrap path existed.
func loadMTLSBootstrapToken(path string, log *zap.Logger) string {
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		log.Warn("failed to read mtls bootstrap token file", zap.String("path", path), zap.Error(err))
		return ""
	}
	return strings.TrimSpace(string(data))
}
