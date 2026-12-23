// Command server is the entrypoint for identity-context-svc.
//
// Tier 0 — must be running before any domain or governance service starts.
// See docs/architecture/06-blueprint.md Phase 1 exit criteria.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/exaring/otelpgx"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
	"github.com/riandyrn/otelchi"
	"github.com/segmentio/kafka-go"
	"go.uber.org/zap"

	"zoiko.io/eventing/kafkaout"
	eventingoutbox "zoiko.io/eventing/outbox"
	"zoiko.io/identity-context-svc/internal/auth"
	"zoiko.io/identity-context-svc/internal/authz"
	"zoiko.io/identity-context-svc/internal/config"
	identityctx "zoiko.io/identity-context-svc/internal/context"
	"zoiko.io/identity-context-svc/internal/credential"
	"zoiko.io/identity-context-svc/internal/domain"
	svcenvelope "zoiko.io/identity-context-svc/internal/envelope"
	"zoiko.io/identity-context-svc/internal/events"
	"zoiko.io/identity-context-svc/internal/health"
	"zoiko.io/identity-context-svc/internal/idempotency"
	ic8metrics "zoiko.io/identity-context-svc/internal/metrics"
	"zoiko.io/identity-context-svc/internal/mfa"
	"zoiko.io/identity-context-svc/internal/mtlslistener"
	"zoiko.io/identity-context-svc/internal/oidc"
	"zoiko.io/identity-context-svc/internal/outbox"
	"zoiko.io/identity-context-svc/internal/retention"
	"zoiko.io/identity-context-svc/internal/session"
	"zoiko.io/identity-context-svc/internal/siem"
	"zoiko.io/identity-context-svc/internal/sod"
	"zoiko.io/identity-context-svc/internal/store"
	"zoiko.io/identity-context-svc/internal/telemetry"
	"zoiko.io/identity-context-svc/internal/upstream"
	"zoiko.io/identity-context-svc/internal/webauthn"
	idenv "zoiko.io/identity-envelope"
	"zoiko.io/identity-envelope/apicontract"
	"zoiko.io/identity-envelope/mtlsclient"
)

// kafkaWriterAdapter bridges the relay's broker-agnostic MessageWriter to
// kafka-go's concrete *kafka.Writer.
//
// The adapter exists so package outbox does not import kafka-go: a test fake
// for the relay would otherwise drag the whole broker client in with it, and
// the relay's logic — claim, publish, mark, back off — has nothing to do with
// which broker is on the other end.
type kafkaWriterAdapter struct{ w *kafka.Writer }

func (a kafkaWriterAdapter) WriteMessages(ctx context.Context, msgs ...outbox.KafkaMessage) error {
	out := make([]kafka.Message, len(msgs))
	for i, m := range msgs {
		// Topic is set on the Writer itself, not per message — kafka-go
		// rejects a Message that also specifies one when the Writer has it.
		out[i] = kafka.Message{Key: m.Key, Value: m.Value}
	}
	return a.w.WriteMessages(ctx, out...)
}

func main() {
	// ── Logger (structured JSON, production-grade) ────────────────────────
	log, err := zap.NewProduction()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to initialise logger: %v\n", err)
		os.Exit(1)
	}
	defer func() { _ = log.Sync() }()

	// ── Config ────────────────────────────────────────────────────────────
	cfg, err := config.Load()
	if err != nil {
		log.Fatal("config load failed", zap.Error(err))
	}

	// ── Redis client ──────────────────────────────────────────────────────
	redisOpts, err := redisOptions(cfg.Redis)
	if err != nil {
		log.Fatal("Redis configuration invalid", zap.Error(err))
	}
	rdb := redis.NewClient(redisOpts)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		// Tier 0 — Redis is a hard dependency. Fail fast on startup.
		//
		// tls is logged because it is the field that is wrong when a managed
		// endpoint times out here: the server closes a cleartext connection
		// without ever answering, so the symptom is a timeout and not the
		// authentication failure the missing TLS really is.
		log.Fatal("Redis unreachable on startup — aborting",
			zap.String("addr", redisOpts.Addr),
			zap.Bool("tls", redisOpts.TLSConfig != nil),
			zap.Error(err),
		)
	}
	log.Info("Redis connection established",
		zap.String("addr", redisOpts.Addr),
		zap.Bool("tls", redisOpts.TLSConfig != nil),
	)

	// ── Tracing (Observability Baseline, 03-microservices.md §3.8) ─────────
	shutdownTracing, err := telemetry.InitTracing(context.Background(), "identity-context-svc", cfg.OTELExporterEndpoint)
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

	metrics := telemetry.NewMetrics("identity-context-svc")

	// GOV-01 instruments. These are the numbers the golden-signals dashboard
	// cannot infer from request rates — most importantly the outbox depth,
	// because a stopped relay produces no errors and no latency while every
	// governance event this service emits piles up in a table.
	govMetrics := telemetry.NewGovMetrics("identity-context-svc")

	// IC-8 observability instruments.
	ic8Metrics := ic8metrics.New(prometheus.DefaultRegisterer)
	ic8metrics.SetDefault(ic8Metrics)

	// ── Postgres pool ─────────────────────────────────────────────────────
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
		// Tier 0 — Postgres is a hard dependency. Fail fast on startup.
		log.Fatal("Postgres unreachable on startup — aborting", zap.Error(err))
	}
	log.Info("Postgres connection established", zap.String("db_name", cfg.DB.Name))

	// ZS-EVENT-001: events are written to the shared eventing_outbox. The
	// region is stamped on every event (an event with no region is refused),
	// and the table must exist before the first request tries to enqueue.
	if cfg.EventResidencyRegion == "" {
		log.Fatal("EVENT_RESIDENCY_REGION is required")
	}
	outbox.SetEventRegion(cfg.EventResidencyRegion)
	if err := eventingoutbox.VerifySchema(pingCtx, pool); err != nil {
		log.Fatal("eventing outbox schema missing (apply migration 000020)", zap.Error(err))
	}

	// ── Kafka producer ────────────────────────────────────────────────────
	// Connects lazily on first write — unlike Postgres/Redis this is not a
	// fail-fast startup dependency. Publish failures are handled per-call by
	// the resolver's existing error-return/log path (Gap 1 fix).
	// AllowAutoTopicCreation is required even though the broker itself has
	// auto.create.topics.enable=true: segmentio/kafka-go's Writer defaults
	// this to false and never asks the broker to auto-create in its
	// metadata request, so every write to a not-yet-existing topic fails
	// with "Unknown Topic Or Partition" regardless of the broker-side
	// setting.
	kafkaWriter := &kafka.Writer{
		Addr:                   kafka.TCP(cfg.Kafka.Brokers...),
		Topic:                  cfg.Kafka.Topic,
		Balancer:               &kafka.LeastBytes{},
		AllowAutoTopicCreation: true,
		// BatchTimeout is how long the writer holds a PARTIALLY FULL batch
		// before flushing it, and kafka-go's default is one second. Every
		// synchronous WriteMessages that does not fill a batch therefore
		// waits a second before returning. That is the whole cost: the
		// outbox relay measured 1.03 events/second against a 14,800-event
		// backlog until the relay was changed to send its batch in one call
		// and this was brought down to match.
		//
		// 20ms bounds the wait for the batches that do not fill — the tail of
		// a drain, and the single-event publishes on the resolve path.
		BatchTimeout: 20 * time.Millisecond,
	}
	defer func() { _ = kafkaWriter.Close() }()

	// ── Domain dependencies ───────────────────────────────────────────────
	principalRepo := store.New(pool, log)
	riskCache := session.NewRiskSignalCache(rdb)

	// Redis is the hot cache; Postgres session_contexts is the durable evidence
	// record (migration 000005). DurableCache composes them and is what carries
	// the tenant scoping — a Redis session key names no owner, so the handlers
	// cannot enforce isolation on the cache alone.
	redisSessions := session.NewCache(rdb, cfg.Redis.SessionTTLSeconds)
	sessionCache := session.NewDurableCache(redisSessions, principalRepo, log, cfg.MaxSessionsPerPrincipal)

	// ── Kafka consumer ────────────────────────────────────────────────────
	// Revocation events reach the estate through here: authority.revoked,
	// role.updated and entity.updated all invalidate live sessions, and
	// session.risk.changed is the ONLY writer of the risk cache the resolver
	// reads. None of it ran before, because this reader was never constructed
	// and the Consumer was unreachable code.
	//
	// Started before the HTTP listener so a revocation published while the
	// service was down is consumed rather than skipped. An absent broker is not
	// fatal — the reader retries in the background and authentication, which
	// needs no Kafka, serves throughout.
	consumerCtx, stopConsumer := context.WithCancel(context.Background())
	defer stopConsumer()

	kafkaReader := kafka.NewReader(kafka.ReaderConfig{
		Brokers: cfg.Kafka.Brokers,
		// GroupTopics, not Topic. The reader used to be pointed at this
		// service's OWN publish topic, while every revocation it handles is
		// published by another service on that service's topic — so
		// authority.revoked, role.updated and entity.updated never arrived.
		// Topic and GroupTopics are mutually exclusive in kafka-go.
		GroupTopics: cfg.Kafka.ConsumeTopics,
		GroupID:     cfg.Kafka.GroupID,
		// kafka-go defaults this to false, so a member assigned zero partitions
		// at join never re-checks and blocks in ReadMessage forever while the
		// group reports Stable — a dead consumer that looks idle.
		WatchPartitionChanges: true,
		// WARN, not DEBUG. This logger is the only place consumer-group
		// failures (JoinGroup, coordinator moves, empty metadata) surface —
		// ReadMessage does not return them — and zap.NewProduction drops DEBUG,
		// so at DEBUG a consumer that never joined produced no output at all.
		ErrorLogger: kafka.LoggerFunc(func(msg string, args ...interface{}) {
			log.Warn("kafka reader: " + fmt.Sprintf(msg, args...))
		}),
	})
	consumer := events.NewConsumer(log, sessionCache, principalRepo, riskCache, principalRepo, events.NewRedisDeduper(rdb)).
		// A session lives at most the envelope TTL, so a revocation older than
		// that cannot reach a live session issued before it. Without this the
		// first deploy after subscribing to the producer topics above would
		// replay their whole history against today's sessions. One minute of
		// clock-skew allowance between producer and consumer.
		WithRevocationHorizon(time.Duration(cfg.EnvelopeJWTTTLSeconds)*time.Second + time.Minute)
	go consumer.Run(consumerCtx, kafkaReader)
	upstreamRegistry := upstream.NewRegistryClient(cfg, log)
	// One workload identity for every upstream that admits this service only
	// as a registered mTLS peer: the tenant registry and access-control-svc
	// (RG-4). A context resolve has no envelope yet, so neither can be called
	// with one. Calls fail their handshake until the first certificate is
	// installed, so a resolve in the first seconds after start fails closed
	// (503) rather than open.
	var acMTLSClient *http.Client
	if cfg.TenantRegistryMTLSURL != "" || cfg.AccessControlMTLSURL != "" {
		upstreamIdentity := mtlsclient.Start(context.Background(), mtlsclient.Options{
			ServiceName:        "identity-context-svc",
			ManagementURL:      cfg.MTLSManagementURL,
			BootstrapTokenPath: cfg.MTLSBootstrapTokenPath,
		}, log)
		upstreamClient := upstreamIdentity.HTTPClient(3 * time.Second)
		if cfg.TenantRegistryMTLSURL != "" {
			upstreamRegistry.WithMTLS(cfg.TenantRegistryMTLSURL, upstreamClient)
			log.Info("tenant registry over mTLS", zap.String("url", cfg.TenantRegistryMTLSURL))
		}
		if cfg.AccessControlMTLSURL != "" {
			upstreamRegistry.WithAccessControlMTLS(cfg.AccessControlMTLSURL, upstreamClient)
			acMTLSClient = upstreamIdentity.HTTPClient(5 * time.Second)
			log.Info("access-control over mTLS", zap.String("url", cfg.AccessControlMTLSURL))
		}
	}

	// ── Transactional outbox ──────────────────────────────────────────────
	//
	// The publisher no longer writes to Kafka. It writes to event_outbox, in
	// the same Postgres the business facts land in, and the relay drains that
	// to the broker. See package outbox: the previous fire-and-forget
	// goroutines lost events on a broker blip or a SIGTERM, with the business
	// write already committed and the caller already holding an envelope.
	outboxStore := outbox.NewStore(pool, log)
	publisher := events.NewPublisher(log, cfg.Kafka.Topic, outboxStore)

	relayCfg := outbox.DefaultRelayConfig()
	relayCfg.BatchSize = cfg.OutboxRelayBatchSize
	relayCfg.PollInterval = time.Duration(cfg.OutboxRelayPollMillis) * time.Millisecond
	relay := outbox.NewRelay(pool, kafkaWriterAdapter{kafkaWriter}, relayCfg, log)

	relayCtx, stopRelay := context.WithCancel(context.Background())
	defer stopRelay()
	go relay.Run(relayCtx)

	// The eventing relay delivers what the publisher now writes to
	// eventing_outbox, with acknowledged (RequireAll) Kafka writes. The legacy
	// relay above only drains rows still in event_outbox; nothing new is
	// written there.
	eventingWriter, err := kafkaout.New(kafkaout.Config{
		Brokers:                cfg.Kafka.Brokers,
		Topic:                  cfg.Kafka.Topic,
		AllowAutoTopicCreation: true,
	})
	if err != nil {
		log.Fatal("eventing outbox kafka writer", zap.Error(err))
	}
	defer func() { _ = eventingWriter.Close() }()
	eventingRelay, err := eventingoutbox.NewRelay(pool, eventingWriter, eventingoutbox.DefaultConfig(), log)
	if err != nil {
		log.Fatal("eventing outbox relay", zap.Error(err))
	}
	go eventingRelay.Run(relayCtx)

	// Sampled rather than incremented at the enqueue site: the depth is a
	// property of the TABLE, and several replicas share one outbox. A per-process
	// counter would miss a backlog left behind by a replica that has since been
	// replaced, which is exactly the case worth alerting on.
	go telemetry.SampleOutbox(relayCtx, relay, govMetrics, 30*time.Second, log)

	// ── Signing keyring (AU-05) ──────────────────────────────────────────────
	// The keyring is shared by JWTVerifier, JWTSigner, IdPTokenIssuer, the
	// OIDC provider and the JWKS handler.
	//
	// JWT_SIGNING_KEYS ("kid=source,kid=source", sources a PEM path or
	// gcpkms://...) and JWT_VERIFY_ONLY_KEYS publish more than one key, which
	// is what makes rotation possible without breaking live envelopes. Until
	// 19 Oct they were loaded and read by nothing: the ring was always the one
	// PEM file below (Group 1 re-audit F-5). That single key stays the
	// fallback when JWT_SIGNING_KEYS is unset.
	keyring, err := loadKeyring(cfg)
	if err != nil {
		log.Fatal("failed to load signing keyring", zap.Error(err))
	}
	log.Info("signing keyring loaded", zap.String("active_kid", keyring.ActiveKid()), zap.Strings("published_kids", keyring.Kids()))

	verifier := auth.NewJWTVerifier(cfg, keyring)
	signer := auth.NewJWTSigner(keyring)

	// ── Password hashing ───────────────────────────────────────────────────
	// Built before the server starts listening: NewHasher performs one
	// derivation to precompute its timing decoy, and misconfigured cost
	// factors must abort startup rather than silently hashing every password
	// weakly for the life of the process.
	hasher, err := credential.NewHasher(credential.Params{
		MemoryKiB:   uint32(cfg.ArgonMemoryKiB),
		Iterations:  uint32(cfg.ArgonIterations),
		Parallelism: uint8(cfg.ArgonParallelism),
		SaltLength:  credential.DefaultParams().SaltLength,
		KeyLength:   credential.DefaultParams().KeyLength,
	}, cfg.ArgonMaxConcurrent)
	if err != nil {
		log.Fatal("failed to initialise password hasher", zap.Error(err))
	}
	log.Info("password hasher ready",
		zap.Int("argon2_memory_kib", cfg.ArgonMemoryKiB),
		zap.Int("argon2_iterations", cfg.ArgonIterations),
		zap.Int("max_concurrent", cfg.ArgonMaxConcurrent),
		zap.Int("peak_memory_mib", (cfg.ArgonMemoryKiB*cfg.ArgonMaxConcurrent)/1024),
	)

	idpIssuer, err := auth.NewIdPTokenIssuer(cfg, keyring)
	if err != nil {
		log.Fatal("failed to initialise IdP token issuer", zap.Error(err))
	}

	siemClient := siem.New(cfg.SIEMServiceURL, "identity-context-svc", log)

	// A session the concurrency cap ends leaves the service as
	// identity.session.revoked, like every other revocation, and is streamed
	// to SIEM as a security signal.
	sessionCache.WithRevocationHook(capRevocationHook(publisher, siemClient, log)).
		WithWorkloadCap(cfg.SessionCapWorkload)

	// Drain accepted SIEM events on shutdown. Stream returns before delivery,
	// so without this a SIGTERM would discard security events already accepted.
	defer siemClient.Close()

	// ── AuthZ client ───────────────────────────────────────────────────────
	// Fail fast rather than starting and 503-ing every guarded route. An empty
	// base URL builds requests that always fail, so CheckAllowed refuses —
	// correctly, but at request time rather than at boot, which hides a
	// deployment mistake until a user finds it.
	if cfg.AuthzServiceURL == "" {
		log.Fatal("AUTHZ_SERVICE_URL is required: every authorized route would return 503 without it")
	}
	authzClient, err := authz.NewClient(cfg.AuthzEnv, cfg.AuthzServiceURL, log)
	if err != nil {
		log.Fatal("failed to initialize authz client", zap.Error(err))
	}

	// ── GOV-04 segregation of duties ──────────────────────────────────────
	// Paired with the authz client above: a deployment that wired a real
	// GOV-03 but a stubbed GOV-04 would satisfy "authorization enforced" while
	// having no segregation control at all. NewChecker refuses the stub in
	// staging and production for exactly that reason.
	sodChecker, err := sod.NewChecker(cfg.Environment, cfg.SoDServiceURL, log)
	if err != nil {
		log.Fatal("failed to initialize segregation-of-duties checker", zap.Error(err))
	}

	// ── Resolver ──────────────────────────────────────────────────────────
	resolver := identityctx.NewResolver(
		cfg,
		log,
		principalRepo,
		sessionCache,
		riskCache,
		upstreamRegistry,
		publisher,
		verifier,
		signer,
		siemClient,
	).
		// Negative path #2: an unknown or foreign ingress cannot fall back to
		// another tenant. The checker can only ever refuse — it never supplies
		// a tenant, so a forged host header grants nothing.
		WithIngressChecker(identityctx.NewIngressChecker(
			principalRepo,
			identityctx.IngressPolicy(cfg.IngressPolicy),
			log,
			// Without a TTL every binding reads FRESH forever, so §4's STALE state
			// was unreachable in any deployment. Labels only — STALE is admitted.
		).WithBindingTTL(time.Duration(cfg.IngressBindingTTLSeconds) * time.Second)).
		// Residency has been recorded on every session since migration 000005
		// and never enforced. Empty allow-list keeps enforcement off.
		WithResidencyPolicy(identityctx.NewResidencyPolicy(
			cfg.DeploymentRegion,
			cfg.AllowedResidencyPolicies,
			log,
		)).
		WithRetention(time.Duration(cfg.SessionEvidenceRetentionDays) * 24 * time.Hour).
		WithMetrics(govMetrics)

	// ── Authenticator ─────────────────────────────────────────────────────
	// The credential exchange that precedes resolution. principalRepo satisfies
	// both PrincipalStore (for the resolver) and CredentialStore (for this) —
	// they are separate interfaces over the same Postgres store because the
	// two paths have no business reaching each other's tables.
	authenticator := identityctx.NewAuthenticator(
		log,
		principalRepo,
		hasher,
		idpIssuer,
		publisher,
		siemClient,
		identityctx.LockoutPolicy{
			MaxFailedAttempts: cfg.AuthMaxFailedAttempts,
			LockDuration:      time.Duration(cfg.AuthLockDurationSeconds) * time.Second,
			UntilUnlocked:     cfg.AuthLockUntilUnlocked,
		},
	).WithMFAStatus(principalRepo)

	// ── Login clients (Group 1 register R-1) ──────────────────────────────
	// A confidential client proving its secret at /v1/authenticate is what
	// puts a VERIFIED azp on the token, so IDP_CLIENT_CHANNELS can turn a human
	// login into a verified source channel.
	clientRegistry, err := auth.LoadClientRegistry(cfg.IDPClientSecretsFile, cfg.IDPClientAuth == "required")
	if err != nil {
		log.Fatal("failed to load login client registry", zap.Error(err))
	}
	authenticator.WithClients(clientRegistry)
	log.Info("login client authentication",
		zap.String("mode", cfg.IDPClientAuth), zap.Int("clients", clientRegistry.Count()))

	// ── Second factor (TOTP) and step-up ──────────────────────────────────
	// Without a key the routes answer 503 (local only: config.Load refuses a
	// staging or production boot without MFA_SECRET_KEY).
	var mfaKeys *mfa.Keyring
	if len(cfg.MFASecretKeys) > 0 {
		mfaKeys, err = mfa.NewKeyring(cfg.MFASecretKeyID, cfg.MFASecretKeys)
		if err != nil {
			log.Fatal("failed to initialise MFA keyring", zap.Error(err))
		}
	} else {
		log.Warn("MFA_SECRET_KEY unset: TOTP enrolment and step-up are unavailable, so no privileged session can be issued")
	}
	mfaService := identityctx.NewMFAService(log, principalRepo, mfaKeys,
		auth.NewEnvelopeVerifier(keyring, cfg.JWTIssuer, cfg.JWTAudienceInternal),
		idpIssuer, publisher, siemClient,
		identityctx.MFAPolicy{
			MaxFailedAttempts: cfg.MFAMaxFailedAttempts,
			LockDuration:      time.Duration(cfg.MFALockDurationSeconds) * time.Second,
			RecentAuth:        time.Duration(cfg.MFARecentAuthSeconds) * time.Second,
			SkewSteps:         cfg.MFATOTPSkewSteps,
			IssuerLabel:       cfg.MFAIssuerLabel,
		})

	// ── Passkeys (WebAuthn, AU-11) ────────────────────────────────────────
	//
	// The relying party is the issuer's host unless WEBAUTHN_RP_ID says
	// otherwise. Ceremony challenges live in Redis so a begin answered by one
	// replica can be finished on another, and each is taken exactly once.
	passkeys, err := webauthn.New(webauthn.Config{
		RPID:          cfg.AuthPlane.WebAuthnRPID,
		RPDisplayName: cfg.AuthPlane.WebAuthnRPName,
		RPOrigins:     cfg.AuthPlane.WebAuthnOrigins,
	}, principalRepo, webauthn.NewRedisCeremonies(rdb), siemClient, log)
	if err != nil {
		log.Fatal("failed to build the passkey factor", zap.Error(err))
	}
	mfaService.WithPasskeys(passkeys)
	log.Info("passkeys ready",
		zap.String("rp_id", cfg.AuthPlane.WebAuthnRPID),
		zap.Strings("rp_origins", cfg.AuthPlane.WebAuthnOrigins))

	// ── Auth plane: throttle, OIDC provider, subject lifecycle (F-5) ──────
	//
	// Built 14–15 Oct and constructed by nothing until 19 Oct: the provider's
	// routes did not exist, /v1/authenticate was unthrottled and open, DPoP was
	// never checked at resolve, and a principal disable told no one (F-3).
	loginLimiter := newLoginLimiter(cfg, rdb, log)
	oidcClients, err := oidc.LoadRegistry(cfg.AuthPlane.ClientsFile)
	if err != nil {
		log.Fatal("failed to load OIDC client registry", zap.Error(err))
	}
	mergeClientChannels(cfg, oidcClients)
	// A nil *MFAService in the interface would be a non-nil SecondFactor, so
	// the second factor is passed only when it can work.
	var loginMFA oidc.SecondFactor
	if mfaKeys != nil {
		loginMFA = mfaService
	}
	provider, err := oidc.New(oidc.Options{
		Cfg: cfg, Clients: oidcClients, Store: principalRepo, Pending: oidc.NewRedisPending(rdb), Ring: keyring,
		AccessTokens: idpIssuer, AccessVerifier: verifier, Passwords: authenticator, MFA: loginMFA, Passkeys: passkeys,
		Sessions: resolver, Events: publisher, Limiter: loginLimiter, SIEM: siemClient, Log: log,
		Metrics: oidc.NewMetrics(prometheus.DefaultRegisterer),
	})
	if err != nil {
		log.Fatal("failed to build the OIDC provider", zap.Error(err))
	}
	log.Info("OIDC provider ready",
		zap.String("issuer", cfg.AuthPlane.IssuerURL),
		zap.Int("clients", oidcClients.Count()),
		zap.String("authenticate_endpoint", cfg.AuthPlane.PasswordEndpoint))

	// One session ender for every credential recovery: a password reset, a
	// status change and an administrator's second-factor reset all end the
	// person's sessions the same way.
	endSessions := principalSessionEnder(principalRepo, provider, sessionCache, publisher, log)
	lifecycleSvc, devLinks, err := newLifecycle(cfg, principalRepo, hasher, endSessions, loginLimiter, log)
	if err != nil {
		log.Fatal("failed to build the subject lifecycle", zap.Error(err))
	}
	mfaService.WithSessionEnder(endSessions)

	// ── HTTP router ───────────────────────────────────────────────────────
	r := chi.NewRouter()

	// Platform middleware
	r.Use(apicontract.RequestID)    // echoes a well-formed client Zoiko-Request-Id, else generates one
	r.Use(apicontract.DefaultCache) // Cache-Control: private, no-store
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer) // never let a panic crash the Tier 0 service
	r.Use(otelchi.Middleware("identity-context-svc", otelchi.WithChiRoutes(r)))
	r.Use(metrics.HTTPMiddleware)

	// Canonical Service Input Contract (ZS-ARCH-SVC-001 v2.0 §4). Runs after
	// Recoverer and telemetry so a refusal is still traced, and ahead of every
	// handler so no request reaches business logic without a resolved tenant,
	// actor, correlation and — on material writes — an idempotency key.
	// Enforcement mode: ZS_ENVELOPE_ENFORCEMENT (default write-strict).
	// §4's Engineering Interaction Wireframe classifies ResolveTenantContext as
	// a QUERY. The envelope contract's default rule is "any non-GET/HEAD/OPTIONS
	// is a material state change", which made this POST a material write and so
	// demanded an Idempotency-Key — a replay key for an operation the spec says
	// changes nothing the caller owns.
	//
	// Worse, it is circular in the same way /v1/authenticate is: resolve is the
	// endpoint that MINTS the envelope every other service consumes, so
	// requiring a complete envelope as INPUT can only ever be satisfied by a
	// caller asserting the values this endpoint exists to establish.
	//
	// Declassifying it does NOT open it up. The handler still refuses a request
	// with no bearer token (401 CONTEXT_UNRESOLVED), the tenant still comes from
	// the verified token rather than any header, and a support context asserted
	// on it is now verified. The envelope is still parsed, reported and
	// propagated — it simply is not a precondition for obtaining one.
	envelopePolicy := svcenvelope.ServicePolicy()
	envelopePolicy.MaterialWrite = func(req *http.Request) bool {
		if req.URL.Path == "/v1/context/resolve" {
			return false
		}
		switch req.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			return false
		default:
			return true
		}
	}
	// The OAuth/OIDC protocol endpoints are called by browsers and OAuth
	// clients speaking RFC 6749; they carry no §4 envelope by design.
	envelopePolicy.Exempt = protocolExempt(envelopePolicy.ExemptPaths)
	// The vendored envelope middleware answers refusals as legacy JSON; render
	// them as RFC 9457 problem+json like every other error (ZS-API-001 §12).
	r.Use(apicontract.EnvelopeRefusals)
	r.Use(svcenvelope.Middleware(envelopePolicy, svcenvelope.DefaultReporter()))
	// The handlers act for X-Principal-Id / X-Tenant-Id: a presented envelope must agree with them, as
	// authorization-svc's gate requires (14 Dec 2026). Audiences: the platform envelope and one exchanged
	// for this service.
	r.Use(auth.BindHeadersToEnvelope(auth.NewEnvelopeVerifier(keyring, cfg.JWTIssuer, cfg.JWTAudienceInternal, "identity-context-svc")))

	// Replay protection, AFTER the envelope contract.
	//
	// Order is load-bearing. The envelope is what establishes the tenant an
	// idempotency key is scoped to, and a request refused for an incomplete
	// envelope must not first claim a key — otherwise a malformed retry
	// storm would fill the table with claims for commands that never ran.
	//
	// §4 has always required Idempotency-Key on every COMMAND and the
	// envelope has always enforced its presence. Nothing read it until now:
	// replaying POST /v1/context/support minted a second break-glass grant.
	r.Use(skipProtocolPaths(idempotency.Middleware(principalRepo, log)))

	// Structured request logging
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			start := time.Now()
			ww := middleware.NewWrapResponseWriter(w, req.ProtoMajor)
			next.ServeHTTP(ww, req)
			log.Info("request",
				zap.String("method", req.Method),
				zap.String("path", req.URL.Path),
				zap.Int("status", ww.Status()),
				zap.Duration("duration", time.Since(start)),
				zap.String("correlation_id", req.Header.Get("X-Correlation-ID")),
			)
		})
	})

	// Health probe (no auth required).
	//
	// The outbox depth is the one number worth alerting on in this
	// architecture: everything else about the service can look healthy while
	// governance events pile up in a table, because a stopped relay is
	// invisible from the request path.
	//
	// The tenant registry probe closes the long-standing TODO here. It is a
	// fail-closed dependency of Dimension 2, so a registry outage means every
	// resolution 503s — the readiness probe should say what the request path
	// already knows rather than keeping the pod in rotation.
	r.Handle("/health", metrics.WrapReadinessHandler(
		health.NewHandler(rdb, pool).
			WithOutbox(relay, cfg.OutboxRelayBatchSize*100).
			WithUpstream(upstreamRegistry),
	))
	r.Handle("/metrics", promhttp.Handler())

	r.Get("/.well-known/jwks.json", auth.NewJWKSHandler(keyring))

	// ── GOV-01 command services ───────────────────────────────────────────
	supportService := identityctx.NewSupportService(
		principalRepo,
		publisher,
		sodChecker,
		siemClient,
		identityctx.SupportPolicy{
			MaxTTL:                 time.Duration(cfg.SupportContextMaxTTLSeconds) * time.Second,
			DefaultTTL:             time.Duration(cfg.SupportContextDefaultTTLSeconds) * time.Second,
			MinJustificationLength: identityctx.DefaultSupportPolicy().MinJustificationLength,
		},
		log,
	).WithMetrics(govMetrics)

	// Resolution must be able to CHECK an asserted elevation, not merely record
	// it. X-Support-Context-Id is client-supplied and is not sanitized at the
	// edge, so without this the resolver stamped whatever the caller sent onto
	// the session evidence. Wired here rather than passed to NewResolver
	// because supportService depends on the publisher and SoD checker, which
	// are built after the resolver.
	resolver.WithSupportVerifier(supportService)

	// §4 entitlement context reference from COM-03 (commercial-account-svc).
	// Non-blocking: a commercial outage records UPSTREAM_UNAVAILABLE, never
	// refuses a login.
	if cfg.CommercialAccountURL != "" {
		resolver.WithEntitlementResolver(upstream.NewEntitlementClient(cfg.CommercialAccountURL, cfg.ServicePrincipalID, 30*time.Second))
	}

	// ── Break-glass reconciliation (§1) ───────────────────────────────────
	//
	// SupportService.Reconcile has always documented a "reconciler goroutine in
	// cmd/server". There was none. An elevation expired, nobody was told, and
	// the SupportContextsUnreviewed gauge — which exists — was never set by
	// anything, so no alert on it could fire.
	//
	// Cross-tenant by construction: a sweep has no tenant, and a per-tenant
	// version would only cover tenants somebody thought to ask about.
	reconcileCtx, stopReconciler := context.WithCancel(context.Background())
	defer stopReconciler()
	// SUPPORT_REVIEW_INTERVAL_MINUTES was already declared, already loaded, and
	// read by nothing — the config knob for this control shipped before the
	// control did. Zero still means "deliberately disabled", as its own comment
	// says, and RunReconciler logs loudly when it is.
	go supportService.RunReconciler(
		reconcileCtx,
		time.Duration(cfg.SupportReviewIntervalMinutes)*time.Minute,
		500,
	)

	cacheService := identityctx.NewContextCacheService(
		principalRepo,
		sessionCache,
		publisher,
		siemClient,
		log,
	)

	cursorSigner, err := apicontract.NewCursorSigner(cfg.CursorSigningKey)
	if err != nil {
		log.Fatal("cursor signer", zap.Error(err))
	}

	// Domain routes (all under /v1/)
	h := identityctx.NewHandler(resolver, authenticator, sessionCache, principalRepo, authzClient, log).
		WithEnvironment(domain.Environment(cfg.Environment)).
		WithSupport(supportService).
		WithContextCache(cacheService).
		WithMFA(mfaService).
		WithLoginThrottle(loginLimiter, cfg.AuthPlane.TrustedProxyCIDRs).
		WithAuthenticateEndpoint(cfg.AuthPlane.PasswordEndpoint, idenv.VerifiedPeerName).
		WithLoginSessionEnder(func(ctx context.Context, tenantID, sid, reason, actor, correlationID string) error {
			_, err := provider.EndLoginSession(ctx, tenantID, sid, reason, actor, correlationID)
			return err
		}).
		WithDPoP(provider.DPoPVerifier()).
		WithStatusChanger(statusChanger{svc: lifecycleSvc}).
		WithLifecycle(lifecycleSvc).
		WithConsole(principalRepo, cursorSigner).
		WithIdentityReader(principalRepo).
		WithIdentityMerger(identityMerger{svc: lifecycleSvc}).
		WithMetrics(ic8Metrics)
	// Local/development only (config refuses the flag elsewhere): the links a
	// local stack would have emailed, readable so an end-to-end run can follow
	// them. Mounted only over the development link store.
	if devLinks != nil && cfg.AuthPlane.DevCredentialLinksReadable {
		h.WithDevCredentialLinks(func(tenantID, principalID, purpose string) (string, time.Time, bool) {
			n, ok := devLinks.Last(tenantID, principalID, lifecycleSvc.IntentFor(purpose))
			return n.Link, n.ExpiresAt, ok
		})
		log.Warn("development credential links are readable at GET /v1/dev/credential-links/{principalID}",
			zap.String("environment", cfg.Environment))
	}
	provider.RegisterRoutes(r)
	identityctx.RegisterRoutes(r, h)
	rootHandler, stopFederation := mountFederation(r, config.LoadFederation(), config.LoadProvisioning(), cfg, principalRepo, idpIssuer, authzClient, siemClient, sessionEvictor{cache: sessionCache}, acMTLSClient, log)
	defer stopFederation()

	// Expired codes, revoked-jti rows and dead refresh families are only ever
	// read to refuse them, so they are purged rather than kept.
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for range t.C {
			if n, err := principalRepo.PurgeExpiredOAuth(context.Background(), time.Now().UTC().Add(-24*time.Hour)); err != nil {
				log.Warn("OAuth purge failed", zap.Error(err))
			} else if n > 0 {
				log.Info("expired OAuth rows purged", zap.Int64("rows", n))
			}
		}
	}()

	// ── Retention / disposition sweep (GOV-09) ────────────────────────────
	//
	// Refuses to dispose of anything a GOV-10 legal hold covers, and reports
	// what it held back separately from what it disposed. See package
	// retention for why those two numbers must not be collapsed.
	retentionWorker := retention.New(principalRepo, publisher, retention.Config{
		Interval:        time.Duration(cfg.RetentionSweepIntervalMinutes) * time.Minute,
		BatchSize:       500,
		OutboxRetention: time.Duration(cfg.OutboxRetentionDays) * 24 * time.Hour,
		// Seven days comfortably outlives any sane client retry budget while
		// keeping the replay table bounded. Without a purge the table only
		// grows, since every command ever issued leaves a row.
		IdempotencyRetention: 7 * 24 * time.Hour,
	}, log).WithMetrics(govMetrics)
	retentionCtx, stopRetention := context.WithCancel(context.Background())
	defer stopRetention()
	go retentionWorker.Run(retentionCtx)

	// IAM-6: identity_sessions_active is sampled from the durable store once
	// a minute — the complete source, unlike a per-replica counter.
	gaugeCtx, stopGauge := context.WithCancel(context.Background())
	defer stopGauge()
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			sampleCtx, cancel := context.WithTimeout(context.WithoutCancel(gaugeCtx), 10*time.Second)
			if n, err := principalRepo.CountActiveSessions(sampleCtx); err == nil {
				ic8Metrics.SessionsActive.Set(float64(n))
			} else {
				log.Warn("identity_sessions_active not sampled", zap.Error(err))
			}
			cancel()
			select {
			case <-gaugeCtx.Done():
				return
			case <-t.C:
			}
		}
	}()

	// S1-B3: ingress bindings are re-read from tenant-entity-registry-svc at
	// half their TTL, so a binding is STALE only while the registry is down.
	if cfg.IngressBindingTTLSeconds > 0 && cfg.TenantRegistryURL != "" {
		refreshCtx, stopRefresh := context.WithCancel(context.Background())
		defer stopRefresh()
		go identityctx.NewIngressRefresher(principalRepo, upstreamRegistry, domain.Environment(cfg.Environment),
			time.Duration(cfg.IngressBindingTTLSeconds)*time.Second, log).Run(refreshCtx)
	}

	// ── Server ────────────────────────────────────────────────────────────
	srv := &http.Server{
		Addr:         fmt.Sprintf(":%d", cfg.Port),
		Handler:      rootHandler,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// Graceful shutdown on SIGTERM / SIGINT
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGTERM, syscall.SIGINT)

	go func() {
		log.Info("identity-context-svc starting",
			zap.Int("port", cfg.Port),
			zap.String("tier", "0"),
		)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal("server error", zap.Error(err))
		}
	}()

	// Mutual-TLS listener for gateway-auth-svc and other platform callers
	// (SEC-INV-05, S5-B1). Same router; provisioned in the background, so an
	// unavailable mtls-management-svc never stops the plaintext listener.
	mtlsCtx, stopMTLS := context.WithCancel(context.Background())
	defer stopMTLS()
	var mtlsListener *mtlslistener.Listener
	if cfg.MTLSEnabled {
		mtlsListener = mtlslistener.Start(mtlsCtx, mtlslistener.Options{
			ServiceName:        "identity-context-svc",
			Port:               cfg.MTLSPort,
			ManagementURL:      cfg.MTLSManagementURL,
			BootstrapTokenPath: cfg.MTLSBootstrapTokenPath,
			AllowedClients:     cfg.MTLSAllowedClients,
		}, r, log)
	}

	<-quit
	log.Info("shutdown signal received — draining connections")

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error("graceful shutdown failed", zap.Error(err))
	}
	if mtlsListener != nil {
		stopMTLS()
		if err := mtlsListener.Shutdown(shutdownCtx); err != nil {
			log.Error("mtls listener shutdown failed", zap.Error(err))
		}
	}
	log.Info("stopping event consumer")
	stopConsumer()
	log.Info("stopping retention worker")
	stopRetention()

	// ── Final outbox drain ────────────────────────────────────────────────
	//
	// The relay loop is stopped first so it is not competing for the same
	// rows, then ONE deterministic pass runs to deliver whatever the handlers
	// enqueued in their last seconds.
	//
	// This is best-effort by design, and it is fine that it is: unlike the old
	// goroutine drain, nothing is LOST if it fails. The events are committed
	// in Postgres and the next process to start delivers them. That is the
	// whole point of the outbox — shutdown stopped being a correctness
	// problem and became a latency one.
	log.Info("stopping outbox relay")
	stopRelay()

	drainCtx, drainCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer drainCancel()

	if n, err := relay.DrainOnce(drainCtx); err != nil {
		log.Warn("final outbox drain incomplete — events remain durable and will be delivered on next start",
			zap.Error(err))
	} else if n > 0 {
		log.Info("final outbox drain delivered pending events", zap.Int("events", n))
	}
	if pending, err := relay.PendingCount(drainCtx); err == nil && pending > 0 {
		log.Info("outbox has undelivered events — they survive this shutdown",
			zap.Int("pending", pending))
	}

	// The remaining goroutines are the SIEM streams and the few event publishes
	// that still run detached — the enqueue is now a Postgres write rather than
	// a broker round trip, so these complete in milliseconds instead of
	// blocking on an unreachable Kafka. Bounded regardless: a stop that never
	// completes is indistinguishable from a crash in every dashboard that
	// watches for clean termination.
	log.Info("draining in-flight event goroutines")
	if err := resolver.Drain(drainCtx); err != nil {
		log.Warn("resolver drain incomplete", zap.Error(err))
	}
	if err := authenticator.Drain(drainCtx); err != nil {
		log.Warn("authenticator drain incomplete", zap.Error(err))
	}
	if err := mfaService.Drain(drainCtx); err != nil {
		log.Warn("mfa drain incomplete", zap.Error(err))
	}
	log.Info("identity-context-svc stopped")
}

// redisOptions turns RedisConfig into a go-redis client configuration.
//
// REDIS_URL wins outright when set. Managed providers issue one string that
// already carries host, port, credentials and — through the `rediss` scheme —
// TLS; splitting it back into four variables by hand is how one of the four
// ends up stale. Host/Port/Password/TLSEnabled remain for the local container
// and for deployments that inject the parts separately.
//
// Nothing here logs. Addr is safe for the caller to log because ParseURL keeps
// the password in Options.Password rather than in Addr; the URL itself is not.
func redisOptions(cfg config.RedisConfig) (*redis.Options, error) {
	if cfg.URL != "" {
		opts, err := redis.ParseURL(cfg.URL)
		if err != nil {
			// ParseURL echoes its input in the error, password included, so the
			// message is replaced rather than wrapped.
			return nil, errors.New("REDIS_URL is malformed — expected rediss://user:password@host:port")
		}
		return opts, nil
	}

	opts := &redis.Options{
		Addr:     fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
		Password: cfg.Password,
	}
	if cfg.TLSEnabled {
		opts.TLSConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: cfg.Host,
		}
	}
	return opts, nil
}
