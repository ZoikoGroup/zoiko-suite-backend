package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/exaring/otelpgx"
	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/riandyrn/otelchi"
	"github.com/segmentio/kafka-go"
	"go.uber.org/zap"
	idenv "zoiko.io/identity-envelope"
	apicontract "zoiko.io/identity-envelope/apicontract"

	"zoiko.io/delegated-authority-svc/internal/config"
	"zoiko.io/delegated-authority-svc/internal/domain"
	svcenvelope "zoiko.io/delegated-authority-svc/internal/envelope"
	"zoiko.io/delegated-authority-svc/internal/events"
	"zoiko.io/delegated-authority-svc/internal/expiry"
	"zoiko.io/delegated-authority-svc/internal/handler"
	"zoiko.io/delegated-authority-svc/internal/health"
	"zoiko.io/delegated-authority-svc/internal/idempotency"
	svcmiddleware "zoiko.io/delegated-authority-svc/internal/middleware"
	"zoiko.io/delegated-authority-svc/internal/mtls"
	"zoiko.io/delegated-authority-svc/internal/outbox"
	"zoiko.io/delegated-authority-svc/internal/store"
	"zoiko.io/delegated-authority-svc/internal/telemetry"
)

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

// platformScopeID mirrors authorization-svc's own constant of the same name.
//
// It is one literal shared by the whole estate and by
// deployments/scripts/seed-demo-rbac.ps1. A service that invents its own gets
// grants seeded against one id and checks made against another — silently, and
// fail-closed, so the symptom is a correctly-permissioned operator being
// refused with no indication why.
const platformScopeID = "00000000-0000-0000-0000-00000000f001"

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
	// The tenant is part of the question: the live call sends it as
	// X-Tenant-Id and authorization-svc matches a role's tenant to it, so a
	// decision cached without it answered another tenant's request for the
	// cache TTL (found in governance-decision-log-svc, 3 Dec 2026).
	tenantID := ""
	if env, ok := svcenvelope.FromContext(ctx); ok {
		tenantID = env.TenantID
	}
	key := tenantID + "|" + principalID + "|" + legalEntityID + "|" + actionType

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
	_, err := a.authorize(ctx, principalID, legalEntityID, actionType, nil, actionType)
	return err
}

// CheckHeldInOwnRight asks whether principalID holds actionType through their
// own grants, not only through a delegation to them. authorization-svc checks
// role grants first and answers basis "delegated:from=…" only when a delegation
// is the sole source, and it confers through a delegation only what the
// delegator holds in their own right — so authority held by delegation cannot
// be passed on. Never cached: it is asked once per grant decision.
func (a *httpAuthzClient) CheckHeldInOwnRight(ctx context.Context, principalID, legalEntityID, actionType string) error {
	basis, err := a.authorize(ctx, principalID, legalEntityID, actionType, nil, actionType+":own-right")
	// A delegation's own ceiling is evaluated only when a delegation is the
	// grant's sole source, so a denial on "delegation_limit:…" (a capped
	// delegation asked about with no amount) means the same as a grant on
	// "delegated:…": the principal holds this only by delegation.
	if strings.HasPrefix(basis, "delegated:") || strings.HasPrefix(basis, "delegation_limit:") {
		return domain.ErrDelegatorAuthorityDelegated
	}
	return err
}

// CheckAllowedAtLimit asks whether principalID may perform actionType at the
// given monetary ceiling: authorization-svc evaluates the principal's own
// authority limits against the amount (ORG-06 negative case 11, "delegator
// grants higher limit than own authority → reject"). Never cached — the
// answer depends on the amount.
//
// The limit is NOT required. It used to be, so a delegator with no limit for
// the action was refused any CAPPED delegation while the same delegator's
// uncapped one went through: delegating less was refused and delegating more
// allowed. A principal with no limit is held to what authorization-svc holds
// them to when they act themselves, and a ceiling within that narrows.
func (a *httpAuthzClient) CheckAllowedAtLimit(ctx context.Context, principalID, legalEntityID, actionType, amount, currency string) error {
	_, err := a.authorize(ctx, principalID, legalEntityID, actionType, map[string]string{
		"amount":   amount,
		"currency": currency,
	}, actionType+":limit:"+amount+currency)
	return err
}

// authorize returns the decision's basis, for a denial as well as a grant.
func (a *httpAuthzClient) authorize(ctx context.Context, principalID, legalEntityID, actionType string, attributes map[string]string, idemSuffix string) (string, error) {
	body := map[string]any{
		"principal_id":    principalID,
		"legal_entity_id": legalEntityID,
		"action_type":     actionType,
	}
	if len(attributes) > 0 {
		body["attributes"] = attributes
	}
	reqBody, _ := json.Marshal(body)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+"/v1/authorize", bytes.NewReader(reqBody))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	// authorization-svc validates the same canonical envelope contract this
	// service does and answers 400 envelope_incomplete without it; a non-200
	// is treated as unavailable below. One decision per (request, question).
	forwardEnvelope(ctx, req, principalID, legalEntityID, idemSuffix)
	resp, err := a.client.Do(req)
	if err != nil {
		a.log.Error("failed to call authorization-svc", zap.Error(err))
		return "", domain.ErrAuthzServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", domain.ErrAuthzServiceUnavailable
	}

	var res struct {
		DecisionOutcome string `json:"decision_outcome"`
		DecisionBasis   string `json:"decision_basis"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return "", err
	}
	if res.DecisionOutcome != "GRANTED" {
		return res.DecisionBasis, domain.ErrAuthorizationDenied
	}
	return res.DecisionBasis, nil
}

// Ping reports whether authorization-svc is reachable, for readiness.
//
// It asks /healthz rather than replaying an authorize call: a probe must not
// write entries into the access decision log, which is an append-only record of
// real decisions about real principals, and a synthetic check every few seconds
// would bury the real ones.
//
// The path is /healthz, not /health. identity-context-svc shipped a registry
// probe against /health for a service that serves /healthz — it returned 503
// permanently and its unit test asserted the wrong path, so the test encoded
// the defect instead of catching it. Verified against the running container
// here rather than against a stub.
func (a *httpAuthzClient) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.baseURL+"/healthz", nil)
	if err != nil {
		return err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("authorization-svc /healthz returned %d", resp.StatusCode)
	}
	return nil
}

// httpSoDClient asks authorization-svc's SoD engine whether giving the
// delegate this action would combine duties that must stay apart (ORG-06 §4.6
// "cannot delegate around SoD").
//
// It speaks authorization-svc's real contract — POST /v1/sod/validate with
// candidate_actions and the principal whose CURRENT holdings are checked — and
// that principal is the DELEGATE: the question is whether the person receiving
// the authority would then hold a conflicting pair. It used to POST to
// /v1/sod/check, a route nothing serves, so every create answered 503; and it
// decoded a "conflict" field the engine never sends, so correcting the path
// alone would have read every answer as "no conflict". The answer is now
// decoded strictly: a response without conflict_free is unreadable, and an
// unreadable answer refuses (fail closed), never permits.
type httpSoDClient struct {
	baseURL string
	client  *http.Client
	log     *zap.Logger
}

// CheckConflict implements handler.SoDClient.
func (s *httpSoDClient) CheckConflict(ctx context.Context, tenantID, legalEntityID, delegatorPrincipalID, delegatePrincipalID, actionType string) error {
	reqBody, _ := json.Marshal(map[string]any{
		"candidate_actions": []string{actionType},
		"principal_id":      delegatePrincipalID,
		"legal_entity_id":   legalEntityID,
		"tenant_id":         tenantID,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+"/v1/sod/validate", bytes.NewReader(reqBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	// The caller asks; the delegator is only the fallback when the envelope
	// carries no actor (service-to-service paths).
	caller := delegatorPrincipalID
	if env, ok := svcenvelope.FromContext(ctx); ok && env.ActorSubjectID != "" {
		caller = env.ActorSubjectID
	}
	forwardEnvelope(ctx, req, caller, legalEntityID, "sod:"+actionType)
	if req.Header.Get("X-Tenant-Id") == "" && tenantID != "" {
		req.Header.Set("X-Tenant-Id", tenantID)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		s.log.Error("failed to call authorization-svc SoD validate", zap.Error(err))
		return domain.ErrAuthzServiceUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		s.log.Error("authorization-svc SoD validate returned non-200", zap.Int("status", resp.StatusCode))
		return domain.ErrAuthzServiceUnavailable
	}
	var res struct {
		ConflictFree *bool `json:"conflict_free"`
		Conflicts    []struct {
			CandidateAction string `json:"candidate_action"`
			ConflictsWith   string `json:"conflicts_with"`
			Source          string `json:"source"`
		} `json:"conflicts"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&res); err != nil || res.ConflictFree == nil {
		s.log.Error("authorization-svc SoD validate answered without conflict_free; refusing", zap.Error(err))
		return domain.ErrAuthzServiceUnavailable
	}
	if !*res.ConflictFree {
		if len(res.Conflicts) > 0 {
			c := res.Conflicts[0]
			return fmt.Errorf("%w: %s conflicts with %s (%s)", domain.ErrSODConflict, c.CandidateAction, c.ConflictsWith, c.Source)
		}
		return domain.ErrSODConflict
	}
	return nil
}

// forwardEnvelope sets the canonical §4 envelope authorization-svc validates
// on every call. The values are the CALLER's, from the envelope the middleware
// already parsed, so a decision is traceable to the request that caused it.
// idemSuffix makes one Idempotency-Key per (request, question).
func forwardEnvelope(ctx context.Context, req *http.Request, principalID, legalEntityID, idemSuffix string) {
	req.Header.Set("X-Principal-Id", principalID)
	req.Header.Set("X-Legal-Entity-Id", legalEntityID)
	requestID := chimiddleware.GetReqID(ctx)
	sourceChannel := "system"
	if requestID == "" {
		// A background path has no inbound request; an empty id is a 400 at
		// authorization-svc, so mint one rather than send none.
		requestID = uuid.NewString()
	}
	if env, ok := svcenvelope.FromContext(ctx); ok {
		if env.TenantID != "" {
			req.Header.Set("X-Tenant-Id", env.TenantID)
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
	if req.Header.Get("X-Correlation-ID") == "" {
		req.Header.Set("X-Correlation-ID", requestID)
	}
	req.Header.Set("X-Request-Id", requestID)
	req.Header.Set("X-Source-Channel", sourceChannel)
	req.Header.Set("Idempotency-Key", requestID+":"+idemSuffix)
}

// httpWorkflowClient opens and reads the workflow-svc approvals of
// approval-bound delegations (handler.WorkflowClient). Every call carries the
// caller's envelope, so workflow-svc authorizes and isolates as for the
// caller: the approver must hold WORKFLOW_APPROVE there, and the initiator may
// not approve their own workflow.
type httpWorkflowClient struct {
	baseURL string
	client  *http.Client
}

type workflowAnswer struct {
	WorkflowInstanceID string  `json:"workflow_instance_id"`
	WorkflowStatus     string  `json:"workflow_status"`
	SubjectType        *string `json:"subject_type"`
	SubjectID          *string `json:"subject_id"`
	InitiatedBy        string  `json:"initiated_by"`
	Stages             []struct {
		ActedBy *string `json:"acted_by"`
	} `json:"stages"`
}

// stamp forwards the caller's envelope and names the grant's legal entity:
// workflow-svc refuses a header that disagrees with the body's entity.
func (c *httpWorkflowClient) stamp(ctx context.Context, req *http.Request, legalEntityID, idemSuffix string) {
	svcenvelope.ForwardTo(ctx, req)
	idenv.Forward(ctx, req)
	if t := svcmiddleware.TenantFromContext(ctx); t != "" && req.Header.Get("X-Tenant-Id") == "" {
		req.Header.Set("X-Tenant-Id", t)
	}
	if legalEntityID != "" {
		req.Header.Set("X-Legal-Entity-Id", legalEntityID)
	}
	req.Header.Set("Accept", "application/json")
	if req.Header.Get("X-Request-Id") == "" {
		req.Header.Set("X-Request-Id", uuid.NewString())
	}
	if req.Header.Get("X-Correlation-ID") == "" {
		req.Header.Set("X-Correlation-ID", req.Header.Get("X-Request-Id"))
	}
	if req.Header.Get("X-Source-Channel") == "" {
		req.Header.Set("X-Source-Channel", "system")
	}
	if idemSuffix != "" {
		key := req.Header.Get("Idempotency-Key")
		if key == "" {
			key = req.Header.Get("X-Request-Id")
		}
		req.Header.Set("Idempotency-Key", key+":"+idemSuffix)
		req.Header.Set("X-Occurred-At", time.Now().UTC().Format(time.RFC3339Nano))
	}
}

func (c *httpWorkflowClient) OpenApproval(ctx context.Context, d *domain.DelegationGrant, approverID, reason string) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"tenant_id":       d.TenantID,
		"legal_entity_id": d.LegalEntityID,
		"workflow_type":   handler.ApprovalWorkflowType,
		"subject_type":    handler.ApprovalSubjectType,
		"subject_id":      d.DelegationID,
		"stages":          []map[string]any{{"stage_type": "SINGLE", "approver_principal_id": approverID}},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/workflows", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("%w: %v", domain.ErrWorkflowUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/json")
	c.stamp(ctx, req, d.LegalEntityID, "delegation-approval")
	resp, err := c.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: %v", domain.ErrWorkflowUnavailable, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	switch {
	case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated:
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return "", fmt.Errorf("%w: workflow-svc answered %d: %s", domain.ErrApprovalNotValid, resp.StatusCode, briefBody(raw))
	default:
		return "", fmt.Errorf("%w: workflow-svc answered %d: %s", domain.ErrWorkflowUnavailable, resp.StatusCode, briefBody(raw))
	}
	var wf workflowAnswer
	if err := json.Unmarshal(raw, &wf); err != nil || wf.WorkflowInstanceID == "" {
		return "", fmt.Errorf("%w: workflow-svc answered without a workflow id", domain.ErrWorkflowUnavailable)
	}
	_ = reason // workflow-svc has no description field; the reason is kept in this service's history.
	return wf.WorkflowInstanceID, nil
}

func (c *httpWorkflowClient) GetApproval(ctx context.Context, workflowID string) (*domain.WorkflowApproval, error) {
	if _, err := uuid.Parse(workflowID); err != nil {
		return nil, fmt.Errorf("%w: the reference is not a workflow id", domain.ErrApprovalNotValid)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/workflows/"+workflowID, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrWorkflowUnavailable, err)
	}
	c.stamp(ctx, req, "", "")
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrWorkflowUnavailable, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusBadRequest:
		return nil, fmt.Errorf("%w: no such approval in this tenant", domain.ErrApprovalNotValid)
	case http.StatusForbidden:
		return nil, fmt.Errorf("%w: the approval is not readable by the caller", domain.ErrApprovalNotValid)
	default:
		return nil, fmt.Errorf("%w: workflow-svc answered %d: %s", domain.ErrWorkflowUnavailable, resp.StatusCode, briefBody(raw))
	}
	var wf workflowAnswer
	if err := json.Unmarshal(raw, &wf); err != nil {
		return nil, fmt.Errorf("%w: malformed workflow: %v", domain.ErrWorkflowUnavailable, err)
	}
	out := &domain.WorkflowApproval{WorkflowID: wf.WorkflowInstanceID, Status: wf.WorkflowStatus, InitiatedBy: wf.InitiatedBy}
	if wf.SubjectType != nil {
		out.SubjectType = *wf.SubjectType
	}
	if wf.SubjectID != nil {
		out.SubjectID = *wf.SubjectID
	}
	for _, st := range wf.Stages {
		if st.ActedBy != nil && *st.ActedBy != "" {
			out.Deciders = append(out.Deciders, *st.ActedBy)
		}
	}
	return out, nil
}

func briefBody(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > 300 {
		s = s[:300]
	}
	return s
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

	log.Info("delegated-authority-svc starting",
		zap.Int("port", cfg.Port),
		zap.String("db_host", cfg.DB.Host),
		zap.String("authz_url", cfg.AuthZServiceURL),
	)

	// ── 2b. Tracing ──────────────────────────────────────────────────────────
	shutdownTracing, err := telemetry.InitTracing(context.Background(), "delegated-authority-svc", cfg.OTELExporterEndpoint)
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

	metrics := telemetry.NewMetrics("delegated-authority-svc")
	domainMetrics := telemetry.NewDomain("delegated-authority-svc")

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
	pgStore := store.New(pool)

	kafkaWriter := &kafka.Writer{
		Addr:     kafka.TCP(cfg.Kafka.Brokers...),
		Topic:    cfg.Kafka.Topic,
		Balancer: &kafka.LeastBytes{},
		// The broker has KAFKA_AUTO_CREATE_TOPICS_ENABLE=true, but kafka-go's
		// Writer refuses to produce to a topic it doesn't already know about
		// unless this is also set client-side — without it, every publish to
		// a not-yet-existing topic fails with "Unknown Topic Or Partition"
		// even though the broker would have created it.
		AllowAutoTopicCreation: true,
		// The library default is 1s, so every delegation event sat in the
		// writer's batch buffer for a full second before it left the process.
		// On this service that delay is not cosmetic: authority.revoked is the
		// signal that tells identity-context-svc to invalidate a session, so a
		// revocation the operator has already been told succeeded stayed
		// invisible to the consumer that acts on it.
		BatchTimeout: 10 * time.Millisecond,
	}
	defer func() { _ = kafkaWriter.Close() }()

	publisher := events.NewPublisher(log, cfg.Kafka.Topic, kafkaWriter)
	// mTLS to authorization-svc, off by default and identical to the siblings'
	// wiring. Every call this service makes to authorization-svc decides
	// whether somebody may hand another principal their authority, which is
	// exactly the traffic the material-path rollout exists for.
	var httpClientForAuthz *http.Client
	authzBaseURL := cfg.AuthZServiceURL
	if cfg.AuthzMTLSEnabled {
		mtlsHTTPClient, err := mtls.NewClientHTTPClient(context.Background(), cfg.MTLSManagementServiceURL, "delegated-authority-svc", platformScopeID)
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
	// SoD client reuses the same HTTP client and base URL as the authz client.
	sodClient := &httpSoDClient{baseURL: authzBaseURL, client: httpClientForAuthz, log: log}

	// ── 4b. Outbox relay ──────────────────────────────────────────────────────
	//
	// Events are written by the store inside the transaction that changes the
	// state; this loop is what delivers them. Started before the server so a
	// backlog left by the previous process is already draining when the first
	// request arrives.
	relayCtx, relayCancel := context.WithCancel(context.Background())
	defer relayCancel()
	relay := outbox.NewRelay(pgStore, publisher, domainMetrics, log)
	relayDone := make(chan struct{})
	go func() {
		defer close(relayDone)
		relay.Run(relayCtx)
	}()

	// ── 4c. Expiry sweeper ────────────────────────────────────────────────────
	//
	// Ends delegations whose window has closed, in every tenant, without
	// waiting for somebody to read the register. The read paths still sweep
	// their own tenant so a register read never shows a lapsed grant as ACTIVE;
	// this loop is what makes authority.expired timely and its coverage
	// complete. Started alongside the relay so the events it enqueues are
	// drained by a relay that is already running.
	sweeperCtx, sweeperCancel := context.WithCancel(context.Background())
	defer sweeperCancel()
	sweeper := expiry.New(pgStore, domainMetrics, log).WithInterval(cfg.ExpirySweepInterval)
	sweeperDone := make(chan struct{})
	go func() {
		defer close(sweeperDone)
		sweeper.Run(sweeperCtx)
	}()

	// ── 5. Router + handler ───────────────────────────────────────────────────
	// Identity gate (X5 / X-R3, decision 21 Oct 2026): identity-context-svc's
	// signed envelope is verified (JWKS) with its session status (AU-01), and
	// its claims become the only source of X-Principal-Id / X-Tenant-Id; a peer
	// over verified mTLS may vouch for them instead. Until now this service took
	// those headers as sent. IDENTITY_VERIFY: require (default outside local) | warn.
	gate, gateSettings, err := idenv.NewGateFromEnv("delegated-authority-svc", log, idenv.EnvOptions{DefaultPeers: nil})
	if err != nil {
		log.Fatal("identity gate configuration refused", zap.Error(err))
	}
	log.Info("identity gate", gateSettings.Fields()...)

	r := chi.NewRouter()
	r.Use(apicontract.RequestID)
	r.Use(apicontract.DefaultCache)
	r.Use(chimiddleware.RealIP)
	r.Use(chimiddleware.Recoverer)
	r.Use(otelchi.Middleware("delegated-authority-svc", otelchi.WithChiRoutes(r)))
	r.Use(metrics.HTTPMiddleware)
	r.Use(correlationIDMiddleware)
	r.Use(gate.Middleware)
	r.Use(svcmiddleware.TenantContext())
	r.Use(chimiddleware.Logger)

	// Canonical Service Input Contract (ZS-ARCH-SVC-001 v2.0 §4). Runs after
	// Recoverer and telemetry so a refusal is still traced, and ahead of every
	// handler so no request reaches business logic without a resolved tenant,
	// actor, correlation and — on material writes — an idempotency key.
	// Enforcement mode: ZS_ENVELOPE_ENFORCEMENT (default write-strict).
	// Refusals rendered as RFC 9457 problem+json, like every other error here.
	r.Use(apicontract.EnvelopeRefusals)
	r.Use(svcenvelope.Middleware(svcenvelope.ServicePolicy(), svcenvelope.DefaultReporter()))

	// Idempotency-Key replay (cross-service finding 2): after the envelope has
	// resolved tenant and actor, before any handler runs the command.
	r.Use(idempotency.Middleware(pgStore, log))

	h := handler.New(pgStore, authzClient, sodClient, log, domainMetrics)
	// Approval-bound action types (DA-4): their delegations are activated only
	// through an APPROVED workflow-svc approval.
	var wfClient handler.WorkflowClient
	if cfg.WorkflowServiceURL != "" {
		wfClient = &httpWorkflowClient{baseURL: strings.TrimRight(cfg.WorkflowServiceURL, "/"), client: &http.Client{Timeout: 5 * time.Second}}
	}
	h.WithApprovalBinding(cfg.ApprovalBoundActions, wfClient)
	log.Info("approval-bound action types", zap.Strings("actions", cfg.ApprovalBoundActions), zap.String("workflow_service_url", cfg.WorkflowServiceURL))
	handler.RegisterRoutes(r, h)

	// ── 6. Health probes + metrics ────────────────────────────────────────────
	// authorization-svc is a readiness dependency, not merely a runtime one.
	// Every endpoint here calls it before doing anything and this service fails
	// closed, so with it unreachable the pool can be perfectly healthy while
	// 100% of requests answer 503. Readiness used to report ready throughout
	// exactly that outage.
	healthH := health.New(pool, log, health.Dependency{Name: "authorization-svc", Check: authzClient.Ping})
	r.Get("/healthz", healthH.Liveness)
	r.Get("/readyz", metrics.WrapReadiness(healthH.Readiness))
	r.Handle("/metrics", metrics.MetricsHandler(healthH.Readiness, promhttp.Handler()))

	// ── 7. HTTP server with graceful shutdown ─────────────────────────────────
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

	// Stop the relay AFTER the server, and wait for it.
	//
	// The order is the point: in-flight requests are still committing events
	// while Shutdown drains them, so a relay stopped first would leave that last
	// handful of authority.revoked rows sitting until the next process starts.
	// They would not be lost — that is what the outbox is for — but a revocation
	// should not wait on a deployment.
	// Stop the sweeper BEFORE the relay, and wait for it.
	//
	// Same ordering argument one link further down the chain: a sweep pass that
	// is mid-flight is committing authority.expired rows, and stopping the
	// relay first would leave exactly those sitting until the next process
	// starts. Stopping the producer before its consumer means the relay's own
	// shutdown below drains whatever the last pass produced.
	sweeperCancel()
	select {
	case <-sweeperDone:
	case <-time.After(10 * time.Second):
		log.Warn("expiry sweeper did not stop within 10s; due delegations remain ACTIVE and will be expired at next start")
	}

	relayCancel()
	select {
	case <-relayDone:
	case <-time.After(10 * time.Second):
		log.Warn("outbox relay did not stop within 10s; undelivered events remain queued and will be drained at next start")
	}
	log.Info("server stopped")
}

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
