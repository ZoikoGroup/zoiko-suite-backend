package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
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

	"zoiko.io/payroll-run-svc/internal/accounting"
	"zoiko.io/payroll-run-svc/internal/bankingrefresh"
	"zoiko.io/payroll-run-svc/internal/benefits"
	"zoiko.io/payroll-run-svc/internal/compensation"
	"zoiko.io/payroll-run-svc/internal/config"
	"zoiko.io/payroll-run-svc/internal/contract"
	"zoiko.io/payroll-run-svc/internal/counterparty"
	"zoiko.io/payroll-run-svc/internal/domain"
	"zoiko.io/payroll-run-svc/internal/employee"
	svcenvelope "zoiko.io/payroll-run-svc/internal/envelope"
	"zoiko.io/payroll-run-svc/internal/filings"
	"zoiko.io/payroll-run-svc/internal/fxrates"
	"zoiko.io/payroll-run-svc/internal/handler"
	"zoiko.io/payroll-run-svc/internal/health"
	"zoiko.io/payroll-run-svc/internal/inputpull"
	"zoiko.io/payroll-run-svc/internal/ledger"
	svcmiddleware "zoiko.io/payroll-run-svc/internal/middleware"
	"zoiko.io/payroll-run-svc/internal/mtls"
	"zoiko.io/payroll-run-svc/internal/outbox"
	"zoiko.io/payroll-run-svc/internal/paydeps"
	"zoiko.io/payroll-run-svc/internal/paymentstatus"
	"zoiko.io/payroll-run-svc/internal/payrolltax"
	"zoiko.io/payroll-run-svc/internal/retention"
	"zoiko.io/payroll-run-svc/internal/store"
	"zoiko.io/payroll-run-svc/internal/sweeps"
	"zoiko.io/payroll-run-svc/internal/telemetry"
	"zoiko.io/payroll-run-svc/internal/workerctx"
	"zoiko.io/payroll-run-svc/internal/workforcehandoff"
)

// platformScopeID mirrors authorization-svc's own constant of the same
// name — this service's mTLS identity is infrastructure, not tenant data.
const platformScopeID = "00000000-0000-0000-0000-00000000f001"

// decisionCacheTTL bounds how long a GRANTED/DENIED decision from
// authorization-svc may be reused locally before it is asked again.
//
// Doc 05 (Security Architecture Specification) §6.5 anticipates exactly
// this cost: "For Tier 0 and latency-sensitive services, policy and
// authorization evaluation may use high-speed distributed enforcement
// patterns, including local policy caches... provided policy source
// remains centralized, policy provenance is auditable, stale decision
// risk is bounded, fail-safe behavior is defined." This constant is that
// bound — short enough that a permission revocation or role change
// propagates within one cache generation, long enough to absorb the
// repeat checks a single user action or request burst produces.
//
// Only real GRANTED/DENIED decisions are ever cached. An unreachable or
// misbehaving authorization-svc is never cached — that would turn one
// transient outage into a standing permit-or-deny for every subsequent
// caller on this instance, which defeats fail-closed.
const decisionCacheTTL = 5 * time.Second

type cachedDecision struct {
	deniedErr error
	expiresAt time.Time
}

type httpAuthzClient struct {
	baseURL string
	client  *http.Client
	log     *zap.Logger

	cacheMu     sync.Mutex
	cache       map[string]cachedDecision
	cacheWrites int
}

func (a *httpAuthzClient) CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error {
	// The tenant is part of the decision, so it is part of the key.
	// authorization-svc refuses a claimed tenant that disagrees with the
	// verified one; a key without it would let one tenant's cached decision
	// answer another's request and hide that refusal.
	key := svcmiddleware.TenantFromContext(ctx) + "|" + principalID + "|" + legalEntityID + "|" + actionType

	if decision, hit := a.lookupCache(key); hit {
		return decision
	}

	err := a.checkAllowedLive(ctx, principalID, legalEntityID, actionType)

	// Cache the decision itself (GRANTED or DENIED), never an unavailable
	// outcome — see the doc comment on decisionCacheTTL.
	if err == nil || errors.Is(err, domain.ErrAuthorizationDenied) {
		a.storeCache(key, err)
	}

	return err
}

// lookupCache returns the cached decision for key and whether it is still
// within decisionCacheTTL. An expired entry is evicted on read.
func (a *httpAuthzClient) lookupCache(key string) (error, bool) {
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()

	d, ok := a.cache[key]
	if !ok {
		return nil, false
	}
	if time.Now().After(d.expiresAt) {
		delete(a.cache, key)
		return nil, false
	}
	return d.deniedErr, true
}

// storeCache records a real GRANTED/DENIED decision. Every 1000th write
// sweeps expired entries so a long-lived instance with many distinct
// (principal, entity, action) combinations doesn't grow the map
// unboundedly between reads of the same key.
func (a *httpAuthzClient) storeCache(key string, decision error) {
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()

	a.cache[key] = cachedDecision{deniedErr: decision, expiresAt: time.Now().Add(decisionCacheTTL)}

	a.cacheWrites++
	if a.cacheWrites%1000 == 0 {
		now := time.Now()
		for k, v := range a.cache {
			if now.After(v.expiresAt) {
				delete(a.cache, k)
			}
		}
	}
}

// checkAllowedLive is the real, uncached call to authorization-svc.
func (a *httpAuthzClient) checkAllowedLive(ctx context.Context, principalID, legalEntityID, actionType string) error {
	reqBody, _ := json.Marshal(map[string]string{
		"principal_id":    principalID,
		"legal_entity_id": legalEntityID,
		"action_type":     actionType,
	})

	req, err := a.newAuthorizeRequest(ctx, principalID, legalEntityID, actionType, reqBody)
	if err != nil {
		return err
	}

	resp, err := a.client.Do(req)
	if err != nil {
		a.log.Error("failed to call authorization-svc", zap.Error(err))
		return domain.ErrAuthzServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return domain.ErrAuthzServiceUnavailable
	}

	// authorization-svc's /v1/authorize always responds 200, and signals the
	// actual decision via decision_outcome: "GRANTED" | "DENIED" — there is
	// no "allowed" boolean field in its response.
	var res struct {
		DecisionOutcome string `json:"decision_outcome"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return err
	}
	if res.DecisionOutcome != "GRANTED" {
		return domain.ErrAuthorizationDenied
	}
	return nil
}

// newAuthorizeRequest builds a POST /v1/authorize carrying the caller's request envelope.
func (a *httpAuthzClient) newAuthorizeRequest(ctx context.Context, principalID, legalEntityID, actionType string, reqBody []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+"/v1/authorize", bytes.NewReader(reqBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	// authorization-svc validates the same canonical envelope contract this
	// service does, and answers 400 envelope_incomplete without it. A non-200 is
	// treated as unavailable below, so an unforwarded envelope turned every
	// gated request into a 503 that read like an outage rather than a missing
	// header.
	//
	// The values are the CALLER's, taken from the envelope the middleware
	// already parsed into this request's context. Minting fresh ones here would
	// satisfy the contract and lose the only thing it is for: a decision in
	// access_decision_log that can be traced back to the request that caused it.
	req.Header.Set("X-Principal-Id", principalID)
	req.Header.Set("X-Legal-Entity-Id", legalEntityID)

	tenantID := svcmiddleware.TenantFromContext(ctx)
	requestID := middleware.GetReqID(ctx)
	// Service-to-service. "system" is in the contract's accepted set; the
	// caller's own channel replaces it when there is one.
	sourceChannel := "system"

	if env, ok := svcenvelope.FromContext(ctx); ok {
		if env.TenantID != "" {
			tenantID = env.TenantID
		}
		if env.RequestID != "" {
			requestID = env.RequestID
		}
		if env.SourceChannel != "" {
			sourceChannel = string(env.SourceChannel)
		}
		if env.CorrelationID != "" {
			req.Header.Set("X-Correlation-ID", env.CorrelationID)
		}
		if env.CausationID != "" {
			req.Header.Set("X-Causation-Id", env.CausationID)
		}
	}

	if tenantID != "" {
		req.Header.Set("X-Tenant-Id", tenantID)
	}
	req.Header.Set("X-Request-Id", requestID)
	req.Header.Set("X-Source-Channel", sourceChannel)

	// One decision per (request, action). An inbound request may authorize
	// several actions, and each is a separate decision to record — a key of the
	// request alone would make the second look like a replay of the first.
	req.Header.Set("Idempotency-Key", requestID+":"+actionType)
	return req, nil
}

// DecideSigner asks authorization-svc whether the principal may sign a payroll run for this
// amount: its grant, delegated authority, authority limit for the amount and currency (a
// missing limit is DENIED: authority_limit_required), and the own-object rule against the
// run's preparer. Never cached: every signature is its own recorded decision.
func (a *httpAuthzClient) DecideSigner(ctx context.Context, principalID, legalEntityID string, c handler.SignerCheck) (*handler.SignerDecision, error) {
	attrs := map[string]string{
		"amount": c.Amount, "currency": c.Currency, "authority_limit_required": "true",
		"authority_type": c.AuthorityType, "preparer_id": c.PreparerID, "requestor_id": c.RequestorID,
	}
	body := map[string]any{
		"principal_id": principalID, "legal_entity_id": legalEntityID, "action_type": c.Action, "attributes": attrs,
	}
	if c.ResourceOwner != "" {
		body["resource_owner_principal_id"] = c.ResourceOwner
	}
	reqBody, _ := json.Marshal(body)
	req, err := a.newAuthorizeRequest(ctx, principalID, legalEntityID, c.Action, reqBody)
	if err != nil {
		return nil, domain.ErrAuthzServiceUnavailable
	}
	resp, err := a.client.Do(req)
	if err != nil {
		a.log.Error("failed to call authorization-svc", zap.Error(err))
		return nil, domain.ErrAuthzServiceUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, domain.ErrAuthzServiceUnavailable
	}
	var res struct {
		DecisionOutcome  string   `json:"decision_outcome"`
		DecisionBasis    string   `json:"decision_basis"`
		AccessDecisionID string   `json:"access_decision_id"`
		PolicySetVersion string   `json:"policy_set_version"`
		ReasonCodes      []string `json:"reason_codes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil || res.DecisionOutcome == "" {
		return nil, domain.ErrAuthzServiceUnavailable
	}
	return &handler.SignerDecision{Outcome: res.DecisionOutcome, Basis: res.DecisionBasis, AccessDecisionID: res.AccessDecisionID,
		PolicySetVersion: res.PolicySetVersion, ReasonCodes: res.ReasonCodes}, nil
}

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

	log.Info("payroll-run-svc starting",
		zap.Int("port", cfg.Port),
		zap.String("db_host", cfg.DB.Host),
		zap.String("employee_master_url", cfg.EmployeeMasterURL),
		zap.String("employment_contracts_url", cfg.EmploymentContractsURL),
		zap.String("compensation_url", cfg.CompensationURL),
		zap.String("authz_url", cfg.AuthZServiceURL),
	)

	// ── 2b. Tracing ──────────────────────────────────────────────────────────
	shutdownTracing, err := telemetry.InitTracing(context.Background(), "payroll-run-svc", cfg.OTELExporterEndpoint)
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

	metrics := telemetry.NewMetrics("payroll-run-svc")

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

	pingCtx, pingCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer pingCancel()
	if err := pool.Ping(pingCtx); err != nil {
		log.Fatal("db unreachable at startup", zap.Error(err))
	}
	log.Info("db pool connected")

	// ── 4. Store, Kafka producer, clients ─────────────────────────────────────
	pgStore := store.New(pool, cfg.DB.Schema)
	pgStore.SetRequiredRunApprovals(cfg.RequiredRunApprovals)
	// Reconciliation tolerance (owner decision D03): exact unless the owner approves one.
	reconTol, err := domain.ParseReconTolerance(cfg.ReconTolerance)
	if err != nil {
		log.Fatal("PAYROLL_RECON_TOLERANCE refused", zap.Error(err))
	}
	pgStore.SetReconTolerance(reconTol)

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
	}
	defer func() { _ = kafkaWriter.Close() }()

	var httpClientForAuthz *http.Client
	authzBaseURL := cfg.AuthZServiceURL
	if cfg.AuthzMTLSEnabled {
		mtlsHTTPClient, err := mtls.NewClientHTTPClient(context.Background(), cfg.MTLSManagementServiceURL, "payroll-run-svc", platformScopeID)
		if err != nil {
			log.Fatal("mtls: failed to provision client identity", zap.Error(err))
		}
		log.Info("mTLS enabled for authorization-svc calls", zap.String("authz_mtls_url", cfg.AuthzMTLSURL))
		httpClientForAuthz = mtlsHTTPClient
		authzBaseURL = cfg.AuthzMTLSURL
	} else {
		httpClientForAuthz = &http.Client{Timeout: 5 * time.Second}
	}
	authzClient := &httpAuthzClient{baseURL: authzBaseURL, client: httpClientForAuthz, log: log, cache: make(map[string]cachedDecision)}
	empClient := employee.NewClient(cfg.EmployeeMasterURL, &http.Client{Timeout: 5 * time.Second})
	ctrClient := contract.NewClient(cfg.EmploymentContractsURL, &http.Client{Timeout: 5 * time.Second})
	compClient := compensation.NewClient(cfg.CompensationURL, &http.Client{Timeout: 5 * time.Second})

	// ── 5. Router + handler ───────────────────────────────────────────────────
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)
	r.Use(otelchi.Middleware("payroll-run-svc", otelchi.WithChiRoutes(r)))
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

	h := handler.New(pgStore, authzClient, empClient, ctrClient, compClient, cfg.DefaultTaxRate, log)
	// Tax engine mode: the calculation asks payroll-tax-svc for each employee's tax and the worker financial profile
	// for their payroll jurisdiction, and fails closed on either. "placeholder" keeps the legacy rate (results are
	// labelled PLACEHOLDER_TAX_RATE).
	if cfg.PayrollTaxMode != "placeholder" {
		h.WithTaxEngine(payrolltax.NewClient(cfg.PayrollTaxURL, nil), workerctx.NewClient(cfg.EmployeeMasterURL, &http.Client{Timeout: 5 * time.Second}))
	} else {
		log.Warn("tax engine mode is OFF: payroll runs use the placeholder tax rate")
	}
	handler.RegisterRoutes(r, h)

	// ZS-SVC-L-001 Wave 1: worker/run identity, source trust, rule manifests.
	handler.RegisterWFPRoutes(r, handler.NewWFP(pgStore, authzClient, log))

	// WFP-03: payroll input batches, pulled from contract, compensation and benefits.
	wfpHTTP := &http.Client{Timeout: 5 * time.Second}
	inputPuller := inputpull.New(empClient, ctrClient, compClient,
		benefits.NewClient(cfg.BenefitsURL, wfpHTTP),
		workerctx.NewClient(cfg.EmployeeMasterURL, wfpHTTP), log)
	wfpInput := handler.NewWFPInput(pgStore, authzClient, inputPuller, pgStore, log)
	handler.RegisterWFPInputRoutes(r, wfpInput)
	handler.RegisterWFPManualInputRoutes(r, wfpInput)

	// WFP-NP-041: the disposition guard, read-only against retention-registry-svc (legal holds and retention
	// policy). It deletes nothing and fails closed when the registry cannot answer.
	handler.RegisterWFPDispositionRoutes(r, handler.NewWFPDisposition(retention.NewClient(cfg.RetentionRegistryURL, wfpHTTP), authzClient, log))

	// WFP-04: payroll result acceptance (external submission and promotion of a Zoiko run).
	handler.RegisterWFPResultRoutes(r, handler.NewWFPResult(pgStore, authzClient, workerctx.NewClient(cfg.EmployeeMasterURL, wfpHTTP), log).
		WithTaxEngineCertified(cfg.PayrollTaxEngineCertified))

	// WFP-05: payroll journal bridge. The dispatcher is the only code that talks to the
	// ledger, and only through general-ledger-svc's posting API.
	ledgerClient := ledger.New(cfg.LedgerServiceURL, cfg.GLPostingPrincipalID, nil, log).WithKernelBook(cfg.LedgerKernelBookID)
	handler.RegisterWFPAccountingRoutes(r, handler.NewWFPAccounting(pgStore, authzClient, ledgerClient, cfg.AccountingBook, log))

	// WFP-06: payroll liabilities. Authorities are validated against counterparty-management-svc and
	// settlement is evidenced only by payment-status-svc; both fail closed.
	handler.RegisterWFPLiabilityRoutes(r, handler.NewWFPLiability(pgStore, authzClient,
		counterparty.NewClient(cfg.CounterpartyURL, wfpHTTP), paymentstatus.NewClient(cfg.PaymentStatusURL, wfpHTTP), log))

	// WFP-07: payroll payment instructions. The beneficiary, paying account, approval threshold and
	// Banking handoff are all resolved from their authorities and fail closed.
	handler.RegisterWFPPaymentRoutes(r, handler.NewWFPPayment(pgStore, authzClient, handler.PaymentDeps{
		Payees: paydeps.NewPayeeMaster(cfg.PayeeBankingURL, wfpHTTP), Workers: paydeps.NewWorkerPayee(cfg.EmployeeMasterURL, wfpHTTP),
		Payers: paydeps.NewPayerAccounts(cfg.TreasuryURL, wfpHTTP), Policy: paydeps.NewApprovalPolicy(cfg.PolicyURL, wfpHTTP),
		Banking: paydeps.NewBankingHandoff(cfg.PaymentAdapterURL, &http.Client{Timeout: 15 * time.Second}), HighValueSi: cfg.HighValueSignatures,
		Status: paymentstatus.NewClient(cfg.PaymentStatusURL, wfpHTTP),
	}, log))

	// Wave 8: reconciliation, exceptions, the close gate, Banking outcome evidence and the correction
	// chain. Banking is asked through the same clients as WFP-06/07; nothing it says reopens anything.
	bankingClient := paydeps.NewBankingHandoff(cfg.PaymentAdapterURL, &http.Client{Timeout: 10 * time.Second})
	paymentLookup := paymentstatus.NewClient(cfg.PaymentStatusURL, wfpHTTP)
	refresher := bankingrefresh.New(pgStore, bankingClient, paymentLookup, cfg.BankingRefreshPrincipalID,
		time.Duration(cfg.BankingRefreshIntervalSecs)*time.Second, 10, log)
	// Statutory filings (spec F09, AT-18/19): read from filing-tracker-svc, which owns them;
	// every close gate includes them and fails closed when they cannot be read.
	filingClient := filings.NewClient(cfg.FilingTrackerURL, wfpHTTP)
	filingGate := &handler.FilingGate{Reader: filingClient, Require: cfg.CloseRequiresFiling, Log: log}
	handler.RegisterWFPReconRoutes(r, handler.NewWFPRecon(pgStore, authzClient, paymentLookup, refresher, log).WithFilings(filingGate))
	handler.RegisterReadinessRoutes(r, handler.NewReadiness(pgStore, authzClient, log).WithFilings(filingGate))
	handler.RegisterRunFilingsRoutes(r, handler.NewRunFilings(pgStore, authzClient, filingClient, log))
	// Reporting-currency translation (spec F10, D06): rates come from the tenant registry; the
	// policy is configuration only and is empty until the owner decides it.
	handler.RegisterRunTranslationRoutes(r, handler.NewRunTranslation(pgStore, authzClient, fxrates.NewClient(cfg.TenantRegistryURL, wfpHTTP),
		domain.FXPolicy{ReportingCurrency: cfg.ReportingCurrency, RateType: cfg.FXRateType, DateBasis: cfg.FXDateBasis, SetName: cfg.FXSetName, Via: cfg.FXVia}, log))
	handler.RegisterEngineBoundaryRoutes(r, handler.NewEngineBoundary(handler.EngineBoundary{TaxMode: cfg.PayrollTaxMode, TaxCertified: cfg.PayrollTaxEngineCertified,
		ReconTolerance: cfg.ReconTolerance, RequiredApprovals: cfg.RequiredRunApprovals}, authzClient, log))
	handler.RegisterRunAuditRoutes(r, handler.NewRunAudit(pgStore, authzClient, log))
	handler.RegisterRunApprovalRoutes(r, handler.NewRunApproval(pgStore, authzClient, authzClient, log))
	handler.RegisterCoverageRoutes(r, handler.NewCoverage(pgStore, authzClient, log))

	// WFP events are written to wfp_outbox in the transaction that changes state
	// and delivered here, so a broker outage delays them and never loses them.
	relayCtx, stopRelay := context.WithCancel(context.Background())
	relayDone := make(chan struct{})
	go func() {
		defer close(relayDone)
		outbox.NewRelay(pgStore, kafkaWriter, log).Run(relayCtx)
	}()

	// The WFP-05 dispatcher stops with the relay (the same context).
	go accounting.New(pgStore, ledgerClient, time.Duration(cfg.PostingIntervalSecs)*time.Second, 10, log).Start(relayCtx)

	// Wave 8 loops: Banking outcome refresh and the liability DUE sweep. Both claim work with
	// FOR UPDATE SKIP LOCKED / idempotent updates, so replicas never double-process.
	if cfg.BankingRefreshIntervalSecs > 0 {
		go refresher.Start(relayCtx)
	}
	if cfg.LiabilityDueSweepIntervalSecs > 0 {
		go sweeps.NewDueSweeper(pgStore, time.Duration(cfg.LiabilityDueSweepIntervalSecs)*time.Second, log).Start(relayCtx)
	}

	// HR to Payroll handoff (spec J06, AT-14; owner decision D01): consume workforce-console-svc's
	// handoff requests, check the worker, and answer. Stops with the relay.
	if cfg.WorkforceHandoffEnabled {
		go workforcehandoff.Run(relayCtx,
			workforcehandoff.NewKafkaSource(cfg.Kafka.Brokers, cfg.WorkforceHandoffTopic, cfg.WorkforceHandoffGroupID),
			&workforcehandoff.Processor{
				Workers:   workerctx.NewClient(cfg.EmployeeMasterURL, wfpHTTP),
				Acker:     workforcehandoff.NewAckClient(cfg.WorkforceConsoleURL, cfg.WorkforceHandoffPrincipalID, nil),
				Principal: cfg.WorkforceHandoffPrincipalID,
				Log:       log,
				// Served on /metrics with the service's other metrics.
				Metrics: workforcehandoff.NewMetrics(prometheus.DefaultRegisterer),
			}, 2*time.Second, time.Minute)
	}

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
	stopRelay()
	select {
	case <-relayDone:
	case <-time.After(10 * time.Second):
		log.Warn("outbox relay did not stop within 10s; undelivered events remain queued and will drain at next start")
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
