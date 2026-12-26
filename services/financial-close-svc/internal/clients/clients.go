package clients

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/go-chi/chi/v5/middleware"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	svcenvelope "zoiko.io/financial-close-svc/internal/envelope"

	"go.uber.org/zap"
	"zoiko.io/financial-close-svc/internal/domain"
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

type cachedDecision struct {
	deniedErr error
	expiresAt time.Time
}

type Clients struct {
	authzURL     string
	ledgerURL    string
	apURL        string
	arURL        string
	vaultURL     string
	assetURL     string
	inventoryURL string
	projectURL   string
	http         *http.Client
	log          *zap.Logger

	// financialControlURL is financial-control-svc, set via
	// WithFinancialControlURL so the New constructors keep their signatures.
	financialControlURL string

	// treasuryURL and bankReconURL serve the close's bank reconciliation
	// blocker; set via WithBankingURLs.
	treasuryURL  string
	bankReconURL string

	// authzHTTP, when set, is used instead of http for calls to
	// authorization-svc only — the mTLS pilot's Transport carries this
	// service's leaf certificate and trusts authorization-svc's CA (see
	// internal/mtls.NewClientHTTPClient). The GL/AP/AR/vault clients in
	// this same struct keep using the plain http field.
	authzHTTP *http.Client

	cacheMu     sync.Mutex
	cache       map[string]cachedDecision
	cacheWrites int
}

func New(authzURL, ledgerURL, apURL, arURL, vaultURL, assetURL, inventoryURL, projectURL string, log *zap.Logger) *Clients {
	return &Clients{
		authzURL:     authzURL,
		ledgerURL:    ledgerURL,
		apURL:        apURL,
		arURL:        arURL,
		vaultURL:     vaultURL,
		assetURL:     assetURL,
		inventoryURL: inventoryURL,
		projectURL:   projectURL,
		http:         &http.Client{Timeout: 5 * time.Second, Transport: newRetryTransport()},
		log:          log,
		cache:        make(map[string]cachedDecision),
	}
}

// NewWithAuthzHTTPClient is New but with a caller-supplied *http.Client used
// solely for calls to authorization-svc — used for the mTLS pilot. Every
// other outbound client (GL/AP/AR/vault/asset/inventory/project) built here
// is unaffected and keeps using the plain, non-mTLS http.Client.
func NewWithAuthzHTTPClient(authzURL, ledgerURL, apURL, arURL, vaultURL, assetURL, inventoryURL, projectURL string, log *zap.Logger, authzHTTPClient *http.Client) *Clients {
	return &Clients{
		authzURL:     authzURL,
		ledgerURL:    ledgerURL,
		apURL:        apURL,
		arURL:        arURL,
		vaultURL:     vaultURL,
		assetURL:     assetURL,
		inventoryURL: inventoryURL,
		projectURL:   projectURL,
		http:         &http.Client{Timeout: 5 * time.Second, Transport: newRetryTransport()},
		authzHTTP:    authzHTTPClient,
		log:          log,
		cache:        make(map[string]cachedDecision),
	}
}

// ---------------------------------------------------------------------------
// Authorization Client
// ---------------------------------------------------------------------------

type authzReq struct {
	PrincipalID   string `json:"principal_id"`
	LegalEntityID string `json:"legal_entity_id"`
	ActionType    string `json:"action_type"`
}

// authzResp is authorization-svc's actual reply shape.
//
// This used to decode `{"allowed": bool, "reason": string}` — two fields that
// service has never returned. It answers `{"decision_outcome": "GRANTED",
// "decision_basis": "..."}`, so `allowed` was always absent, always decoded to
// Go's zero value of false, and EVERY authorization check therefore denied.
// Register a period, list the register, check readiness, close a period: all of
// them 403, for every principal, no matter what was granted. The entire write
// surface of this service was dead.
//
// Nothing caught it because the failure is invisible from both sides: the unit
// tests stub this client out, so they never exercise the parsing, and a
// fail-closed authorization check that always fails closed looks exactly like a
// permission that was never granted. It took running the service against the
// real authorization-svc with a grant that provably existed.
//
// Matches general-ledger-svc's authz client, which had it right.
type authzResp struct {
	DecisionOutcome string `json:"decision_outcome"`
	DecisionBasis   string `json:"decision_basis"`
}

func (c *Clients) CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error {
	key := principalID + "|" + legalEntityID + "|" + actionType

	if decision, hit := c.lookupCache(key); hit {
		return decision
	}

	err := c.checkAllowedLive(ctx, principalID, legalEntityID, actionType)

	// Cache the decision itself (GRANTED or DENIED), never an unavailable
	// outcome — see the doc comment on decisionCacheTTL.
	if err == nil || errors.Is(err, domain.ErrAuthorizationDenied) {
		c.storeCache(key, err)
	}

	return err
}

// lookupCache returns the cached decision for key and whether it is still
// within decisionCacheTTL. An expired entry is evicted on read.
func (c *Clients) lookupCache(key string) (error, bool) {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()

	d, ok := c.cache[key]
	if !ok {
		return nil, false
	}
	if time.Now().After(d.expiresAt) {
		delete(c.cache, key)
		return nil, false
	}
	return d.deniedErr, true
}

// storeCache records a real GRANTED/DENIED decision. Every 1000th write
// sweeps expired entries so a long-lived instance with many distinct
// (principal, entity, action) combinations doesn't grow the map
// unboundedly between reads of the same key.
func (c *Clients) storeCache(key string, decision error) {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()

	c.cache[key] = cachedDecision{deniedErr: decision, expiresAt: time.Now().Add(decisionCacheTTL)}

	c.cacheWrites++
	if c.cacheWrites%1000 == 0 {
		now := time.Now()
		for k, v := range c.cache {
			if now.After(v.expiresAt) {
				delete(c.cache, k)
			}
		}
	}
}

// checkAllowedLive is the real, uncached call to authorization-svc.
func (c *Clients) checkAllowedLive(ctx context.Context, principalID, legalEntityID, actionType string) error {
	reqBody, _ := json.Marshal(authzReq{
		PrincipalID:   principalID,
		LegalEntityID: legalEntityID,
		ActionType:    actionType,
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.authzURL+"/v1/authorize", bytes.NewReader(reqBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	// authorization-svc validates the same canonical envelope contract this
	// service does and answers 400 envelope_incomplete without it. A non-200 is
	// treated as unavailable below, so an unforwarded envelope turned EVERY
	// gated write into a 503 that reads like an outage rather than a missing
	// header. Same defect, same fix as 3c618c2 (HR) and dbf6e45 (notification).
	//
	// The values are the CALLER's, taken from the envelope the middleware
	// already parsed into this request's context. Minting fresh ones would
	// satisfy the contract and lose the only thing it is for: a decision in
	// access_decision_log traceable to the request that caused it.
	req.Header.Set("X-Principal-Id", principalID)
	req.Header.Set("X-Legal-Entity-Id", legalEntityID)

	authzRequestID := middleware.GetReqID(ctx)
	// Service-to-service. "system" is in the contract's accepted set; the
	// caller's own channel replaces it when the envelope carries one.
	authzSourceChannel := "system"
	if env, ok := svcenvelope.FromContext(ctx); ok {
		if env.TenantID != "" {
			req.Header.Set("X-Tenant-Id", env.TenantID)
		}
		if env.RequestID != "" {
			authzRequestID = env.RequestID
		}
		if env.SourceChannel != "" {
			authzSourceChannel = string(env.SourceChannel)
		}
		if env.CorrelationID != "" {
			req.Header.Set("X-Correlation-ID", env.CorrelationID)
		}
		if env.CausationID != "" {
			req.Header.Set("X-Causation-Id", env.CausationID)
		}
	}
	req.Header.Set("X-Request-Id", authzRequestID)
	req.Header.Set("X-Source-Channel", authzSourceChannel)
	// One decision per (request, action): an inbound request may authorize
	// several actions, and each is its own decision to record.
	req.Header.Set("Idempotency-Key", authzRequestID+":"+actionType)
	httpClient := c.http
	if c.authzHTTP != nil {
		httpClient = c.authzHTTP
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		c.log.Error("failed to call authorization-svc", zap.Error(err))
		return domain.ErrAuthzServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return domain.ErrAuthzServiceUnavailable
	}

	var authResp authzResp
	if err := json.NewDecoder(resp.Body).Decode(&authResp); err != nil {
		return err
	}

	// Anything other than an explicit GRANTED is a denial, including an empty
	// outcome — a reply this service cannot understand must never read as
	// permission.
	if authResp.DecisionOutcome != "GRANTED" {
		return domain.ErrAuthorizationDenied
	}
	return nil
}

// ---------------------------------------------------------------------------
// General Ledger Client
// ---------------------------------------------------------------------------

type glJournal struct {
	JournalID      string `json:"journal_id"`
	Status         string `json:"status"`
	FiscalPeriod   string `json:"fiscal_period"`
	ApprovalStatus string `json:"approval_status"`
}

// neverPosts reports a journal whose approval lifecycle has ended without posting. GL leaves its
// status PENDING, so counting by status alone made a withdrawn or rejected draft block the close for good.
func (j glJournal) neverPosts() bool {
	return j.ApprovalStatus == "CANCELLED" || j.ApprovalStatus == "REJECTED"
}

type glJournalLine struct {
	AccountCode  string  `json:"account_code"`
	DebitAmount  float64 `json:"debit_amount"`
	CreditAmount float64 `json:"credit_amount"`
}

type glJournalWithLines struct {
	JournalID     string          `json:"journal_id"`
	Status        string          `json:"status"`
	LegalEntityID string          `json:"legal_entity_id"`
	FiscalPeriod  string          `json:"fiscal_period"`
	Lines         []glJournalLine `json:"lines"`
}

// unpostedStatuses are the journal states that have NOT reached the books. A
// period cannot be closed while any of them exist for it.
var unpostedStatuses = []string{"PENDING", "VALIDATED"}

// GetUnpostedJournalsCount counts journals in the period that are still drafts.
//
// Asks the ledger for each unposted state by name rather than fetching the
// whole period and filtering here: the register is bounded, so "fetch
// everything and count the ones I care about" silently under-counts as soon as
// a period has more journals than one page — and under-counting here reads as
// "ready to close".
func (c *Clients) GetUnpostedJournalsCount(ctx context.Context, tenantID, legalEntityID, fiscalPeriod string) (int, error) {
	unposted := 0
	for _, status := range unpostedStatuses {
		journals, err := c.listJournals(ctx, tenantID, legalEntityID, fiscalPeriod, status)
		if err != nil {
			return 0, err
		}
		for _, j := range journals {
			if !j.neverPosts() {
				unposted++
			}
		}
	}
	return unposted, nil
}

// postingBacklogSampleLimit is how many backlog items a blocker message
// names. The count comes from the population's declared total, so this only
// bounds the detail, never the answer.
const postingBacklogSampleLimit = 5

// unpostedEventsPopulation mirrors the one part of general-ledger-svc's
// control-population response the close reads (its controlPopulationResponse;
// duplicated rather than imported, as with glJournal — no shared module).
type unpostedEventsPopulation struct {
	Records []struct {
		Reference  string            `json:"reference"`
		Attributes map[string]string `json:"attributes"`
	} `json:"records"`
	DeclaredTotals struct {
		RowCount int64 `json:"row_count"`
	} `json:"declared_totals"`
}

// GetPostingBacklog asks general-ledger-svc for accounting events created
// before cutoff that have not been COMMITTED — ACC-14's "posting backlog"
// close input (ZS-SVC-B-001 §17), read through GL's own unposted-events
// control population (docs/architecture/control-population-contract.md).
//
// This is what the close used to approximate by counting unpaid invoices,
// which answered a different question: an unpaid invoice is a correct
// receivable, while an accepted event that never reached the ledger is a
// month whose books are incomplete.
//
// The population is authorized per principal (GL_CONTROL_POPULATION_READ), so
// the closing principal is forwarded; a 403 is reported as such rather than as
// an outage. Any other failure is an error, never an empty backlog — "could
// not check" must not read as "nothing to report".
func (c *Clients) GetPostingBacklog(ctx context.Context, tenantID, principalID, legalEntityID string, cutoff time.Time) (domain.PostingBacklog, error) {
	u, err := url.Parse(c.ledgerURL + "/v1/control-populations/unposted-events")
	if err != nil {
		return domain.PostingBacklog{}, err
	}
	q := u.Query()
	q.Set("legal_entity_id", legalEntityID)
	q.Set("created_before", cutoff.UTC().Format(time.RFC3339))
	q.Set("limit", strconv.Itoa(postingBacklogSampleLimit))
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return domain.PostingBacklog{}, err
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)

	resp, err := c.http.Do(req)
	if err != nil {
		return domain.PostingBacklog{}, domain.ErrGLServiceUnavailable
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden:
		return domain.PostingBacklog{}, domain.ErrPostingBacklogForbidden
	case http.StatusUnprocessableEntity:
		// population_too_large: GL will not enumerate it. More unposted events
		// than the population limit is a blocker in its own right.
		return domain.PostingBacklog{TooLarge: true}, nil
	default:
		return domain.PostingBacklog{}, domain.ErrGLServiceUnavailable
	}

	var pop unpostedEventsPopulation
	if err := json.NewDecoder(resp.Body).Decode(&pop); err != nil {
		return domain.PostingBacklog{}, fmt.Errorf("decode posting backlog: %w", err)
	}
	backlog := domain.PostingBacklog{Count: pop.DeclaredTotals.RowCount}
	// A page with records but a zero declared total would be a GL defect; trust
	// the larger number so it can only over-block, never under-block.
	if int64(len(pop.Records)) > backlog.Count {
		backlog.Count = int64(len(pop.Records))
	}
	for _, r := range pop.Records {
		backlog.Samples = append(backlog.Samples, domain.PostingBacklogItem{
			Reference:     r.Reference,
			Status:        r.Attributes["status"],
			FailureReason: r.Attributes["failure_reason"],
		})
	}
	return backlog, nil
}

// ledgerPageLimit is the largest page general-ledger-svc will serve
// (store.MaxListLimit there). Asked for explicitly rather than relying on its
// default, which is 200 — see the truncation check below for why that number
// silently mattered.
const ledgerPageLimit = 1000

// tbCompileRequest/tbCompileResponse mirror general-ledger-svc's own
// domain.CompileTrialBalanceRequest/TrialBalanceSnapshot wire shapes —
// duplicated rather than imported, same posture this file already takes
// with glJournal/glJournalLine, since these two services share no Go
// module.
type tbCompileRequest struct {
	LegalEntityID string `json:"legal_entity_id"`
	FiscalPeriod  string `json:"fiscal_period"`
}

// NetBalance is a decimal string on the wire (general-ledger-svc fixed a
// ZS-DATA-001 D06 violation: NUMERIC(18,2) was previously round-tripped
// through a Go float64). Parsed to float64 immediately below, at the one
// place this service's existing map[string]float64 contract meets GL's
// wire format, rather than threading a wire-format change through every
// caller of CompileTrialBalance — those callers have their own float64
// domain types (e.g. domain.AllocationRun.SourceAmount) that are a
// separate, pre-existing D06 gap, out of scope here.
type tbLine struct {
	AccountCode string `json:"account_code"`
	NetBalance  string `json:"net_balance"`
}

type tbSnapshot struct {
	TrialBalanceSnapshotID string   `json:"trial_balance_snapshot_id"`
	Status                 string   `json:"status"`
	LedgerWatermark        int64    `json:"ledger_watermark"`
	Lines                  []tbLine `json:"lines"`
}

// CompileTrialBalance asks general-ledger-svc's own authoritative,
// watermarked trial-balance endpoint to compile the period — replacing
// what used to be this service re-deriving one client-side by paging raw
// journals itself (see master-register-findings-2026-08-27.md §3.32).
// general-ledger-svc owns the "FINALIZED alone double-counts a reversal"
// correctness rule now — this client's only job is to ask and parse the
// answer, not re-implement ledger semantics a second time.
//
// principalID is forwarded as X-Principal-Id: the new endpoint records who
// compiled each durable snapshot, and there is no separate "financial-
// close-svc" system identity anywhere on this platform to invent — the
// principal already driving this close is the real caller.
func (c *Clients) CompileTrialBalance(ctx context.Context, tenantID, legalEntityID, fiscalPeriod, principalID string) (map[string]float64, error) {
	snap, err := c.compileTrialBalance(ctx, tenantID, legalEntityID, fiscalPeriod, principalID)
	if err != nil {
		return nil, err
	}
	return floatBalances(snap)
}

// CompileValidatedTrialBalance is CompileTrialBalance for a certification: the dataset general-ledger-svc compiled is
// also validated there against the ledger at its watermark (ACC-15 ValidateTrialBalance) before a balance is returned.
// A dataset that does not reconcile returns domain.ErrTrialBalanceMismatch: nothing is certified or signed from an
// unvalidated trial balance (ACC-15 negative path 4). The hard close uses this; working calculations (allocation,
// subledger control, revaluation) keep CompileTrialBalance.
func (c *Clients) CompileValidatedTrialBalance(ctx context.Context, tenantID, legalEntityID, fiscalPeriod, principalID string) (map[string]float64, error) {
	snap, err := c.compileTrialBalance(ctx, tenantID, legalEntityID, fiscalPeriod, principalID)
	if err != nil {
		return nil, err
	}
	if snap, err = c.validateTrialBalance(ctx, tenantID, legalEntityID, snap, principalID); err != nil {
		return nil, err
	}
	return floatBalances(snap)
}

func floatBalances(snap *tbSnapshot) (map[string]float64, error) {
	balances := make(map[string]float64, len(snap.Lines))
	for _, l := range snap.Lines {
		bal, err := strconv.ParseFloat(l.NetBalance, 64)
		if err != nil {
			return nil, fmt.Errorf("account %s: net_balance %q is not a decimal number: %w", l.AccountCode, l.NetBalance, err)
		}
		balances[l.AccountCode] = bal
	}
	return balances, nil
}

// TrialBalanceForSnapshot is CompileTrialBalanceDecimal's result: the exact
// decimal lines, never converted through float64, plus the two identifiers
// ACC-16 records as evidence of what a snapshot was built from.
type TrialBalanceForSnapshot struct {
	TrialBalanceSnapshotID string
	LedgerWatermark        int64
	// Lines maps account_code -> net_balance as an exact decimal string
	// (ZS-DATA-001 D06).
	Lines map[string]string
}

// CompileTrialBalanceDecimal is CompileTrialBalance's sibling for callers
// that need the exact decimal balances, not a float64 approximation --
// REP-01's ACC-16 snapshot-from-trial-balance command (see
// CreateFinancialSnapshotFromTrialBalance) is the one caller today. Kept as
// a separate method rather than changing CompileTrialBalance's own return
// type, so the three existing float64 callers (subledger control matching,
// allocation runs) are untouched.
//
// The dataset is validated in general-ledger-svc before it is returned: an ACC-16 snapshot is never built from an
// unvalidated trial balance (ACC-15 negative path 4); a mismatch returns domain.ErrTrialBalanceMismatch.
func (c *Clients) CompileTrialBalanceDecimal(ctx context.Context, tenantID, legalEntityID, fiscalPeriod, principalID string) (*TrialBalanceForSnapshot, error) {
	snap, err := c.compileTrialBalance(ctx, tenantID, legalEntityID, fiscalPeriod, principalID)
	if err != nil {
		return nil, err
	}
	if snap, err = c.validateTrialBalance(ctx, tenantID, legalEntityID, snap, principalID); err != nil {
		return nil, err
	}
	lines := make(map[string]string, len(snap.Lines))
	for _, l := range snap.Lines {
		lines[l.AccountCode] = l.NetBalance
	}
	return &TrialBalanceForSnapshot{
		TrialBalanceSnapshotID: snap.TrialBalanceSnapshotID,
		LedgerWatermark:        snap.LedgerWatermark,
		Lines:                  lines,
	}, nil
}

// setLedgerEnvelope sets the §4 envelope general-ledger-svc's middleware
// requires on a write in its default write-strict mode: tenant, actor, legal
// entity, request id, correlation id and source channel. Without them every
// write to GL is refused with 400 envelope_incomplete before it reaches a
// handler (SPEC_DEVIATIONS A13). Inbound request, correlation and causation
// ids carry through so GL's record is traceable to the command that caused
// it; ones that are absent are minted. Returns the request id, which callers
// whose write has no business key of its own build an Idempotency-Key from.
func setLedgerEnvelope(ctx context.Context, req *http.Request, tenantID, principalID, legalEntityID string) string {
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	req.Header.Set("X-Legal-Entity-Id", legalEntityID)

	requestID := middleware.GetReqID(ctx)
	sourceChannel := "system"
	correlationID := ""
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
			correlationID = env.CorrelationID
		}
		if env.CausationID != "" {
			req.Header.Set("X-Causation-Id", env.CausationID)
		}
	}
	if requestID == "" {
		requestID = uuid.NewString()
	}
	if correlationID == "" {
		correlationID = uuid.NewString()
	}
	req.Header.Set("X-Request-Id", requestID)
	req.Header.Set("X-Source-Channel", sourceChannel)
	req.Header.Set("X-Correlation-ID", correlationID)
	return requestID
}

// compileTrialBalance is the shared HTTP call both public methods above
// wrap: ask general-ledger-svc's ACC-15 endpoint to compile the period and
// decode its answer, without picking a representation for the balances —
// that choice belongs to the caller-facing method, not here.
func (c *Clients) compileTrialBalance(ctx context.Context, tenantID, legalEntityID, fiscalPeriod, principalID string) (*tbSnapshot, error) {
	body, err := json.Marshal(tbCompileRequest{LegalEntityID: legalEntityID, FiscalPeriod: fiscalPeriod})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ledgerURL+"/v1/trial-balance/compile", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	requestID := setLedgerEnvelope(ctx, req, tenantID, principalID, legalEntityID)
	req.Header.Set("Idempotency-Key", requestID+":compile-trial-balance:"+fiscalPeriod)

	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("failed to compile trial balance via general-ledger-svc", zap.Error(err))
		return nil, domain.ErrGLServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden {
		c.log.Warn("general-ledger-svc denied the trial balance compile to this principal",
			zap.String("fiscal_period", fiscalPeriod), zap.String("principal_id", principalID))
		return nil, domain.ErrGLAccessDenied
	}
	// 200 is general-ledger-svc replaying the dataset this Idempotency-Key already compiled (its tracker ID-13): the
	// same success as 201.
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		c.log.Error("general-ledger-svc refused to compile trial balance",
			zap.Int("status", resp.StatusCode), zap.String("fiscal_period", fiscalPeriod))
		return nil, domain.ErrGLServiceUnavailable
	}

	var snap tbSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		return nil, err
	}
	return &snap, nil
}

// validateTrialBalance asks general-ledger-svc to validate a compiled dataset against the ledger at its watermark
// (POST /v1/trial-balance/{id}/validate) and returns the validated dataset. 422 is a mismatch
// (domain.ErrTrialBalanceMismatch), 403 a missing GL_TRIAL_BALANCE_VALIDATE, anything else unavailable. A 200 whose
// status is not VALIDATED is not accepted.
func (c *Clients) validateTrialBalance(ctx context.Context, tenantID, legalEntityID string, snap *tbSnapshot, principalID string) (*tbSnapshot, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ledgerURL+"/v1/trial-balance/"+url.PathEscape(snap.TrialBalanceSnapshotID)+"/validate", nil)
	if err != nil {
		return nil, err
	}
	requestID := setLedgerEnvelope(ctx, req, tenantID, principalID, legalEntityID)
	req.Header.Set("Idempotency-Key", requestID+":validate-trial-balance:"+snap.TrialBalanceSnapshotID)
	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("failed to validate trial balance via general-ledger-svc", zap.Error(err))
		return nil, domain.ErrGLServiceUnavailable
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnprocessableEntity:
		c.log.Warn("the trial balance does not reconcile to the ledger", zap.String("trial_balance_snapshot_id", snap.TrialBalanceSnapshotID))
		return nil, domain.ErrTrialBalanceMismatch
	case http.StatusForbidden:
		return nil, domain.ErrGLAccessDenied
	default:
		c.log.Error("general-ledger-svc refused to validate the trial balance", zap.Int("status", resp.StatusCode))
		return nil, domain.ErrGLServiceUnavailable
	}
	var out tbSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, domain.ErrGLServiceUnavailable
	}
	if out.Status != "VALIDATED" || out.TrialBalanceSnapshotID != snap.TrialBalanceSnapshotID {
		c.log.Error("general-ledger-svc answered validate without a validated dataset", zap.String("status", out.Status))
		return nil, domain.ErrGLServiceUnavailable
	}
	return &out, nil
}

// glAccountMapping mirrors general-ledger-svc's ACC-02
// domain.AccountMapping wire shape — only the field this client needs.
type glAccountMapping struct {
	AccountCode string `json:"account_code"`
}

// GetControlAccountCode resolves an ACC-06 caller-declared
// control_account_mapping_key to the real, chart-registered account code
// it currently names, via general-ledger-svc's ACC-02 mapping endpoint.
// ACC-06 must never guess or hardcode which GL account a subledger
// reconciles against — the mapping is the single source of truth, same
// doctrine CompileTrialBalance already applies to journal semantics.
func (c *Clients) GetControlAccountCode(ctx context.Context, tenantID, mappingKey string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.ledgerURL+"/v1/account-mappings/"+url.PathEscape(mappingKey), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("X-Tenant-Id", tenantID)

	resp, err := c.http.Do(req)
	if err != nil {
		return "", domain.ErrGLServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return "", domain.ErrControlAccountMappingNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return "", domain.ErrGLServiceUnavailable
	}

	var m glAccountMapping
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return "", err
	}
	return m.AccountCode, nil
}

// glCreateJournalRequest/glJournalLineInput/glJournalCreateResponse mirror
// general-ledger-svc's own CreateJournalRequest/CreateJournalLineInput/
// journal-create response wire shapes.
type glCreateJournalRequest struct {
	TenantID      string               `json:"tenant_id"`
	LegalEntityID string               `json:"legal_entity_id"`
	FiscalPeriod  string               `json:"fiscal_period"`
	Description   string               `json:"description"`
	CorrelationID string               `json:"correlation_id"`
	Lines         []glJournalLineInput `json:"lines"`

	// ACC-03 required source inputs; general-ledger-svc refuses a journal
	// missing any of them (400 missing_field). Dates are YYYY-MM-DD.
	JournalType     string `json:"journal_type"`
	TransactionDate string `json:"transaction_date"`
	PostingDate     string `json:"posting_date"`
	CurrencyCode    string `json:"currency_code"`

	// JournalPurpose is the accounting-kernel's controlled classification
	// (standard §9), now required by general-ledger-svc for the adjusting
	// types this service posts (ACCRUAL, RECLASS, ADJUSTMENT, OPENING).
	// Omitted only for a journal type that does not require one.
	JournalPurpose string `json:"journal_purpose,omitempty"`

	// ACC-14 CLOSE_REVIEW / SOFT_CLOSE context. The designation is the
	// journal-level fact GL validates; the override pair is the separate
	// SOFT_CLOSE mechanism. Both are omitted for ordinary postings.
	CloseJournalDesignation string `json:"close_journal_designation,omitempty"`
	OverrideSoftClose       bool   `json:"override_soft_close,omitempty"`
	SoftCloseOverrideReason string `json:"soft_close_override_reason,omitempty"`
}

const glDateLayout = "2006-01-02"

// newGLCreateJournalRequest is the one place a create body is assembled, so
// no posting path can leave out ACC-03's required inputs again.
func newGLCreateJournalRequest(tenantID, legalEntityID, fiscalPeriod, description, correlationID string, meta domain.GLJournalMeta, lines []glJournalLineInput) glCreateJournalRequest {
	return glCreateJournalRequest{
		TenantID:                tenantID,
		LegalEntityID:           legalEntityID,
		FiscalPeriod:            fiscalPeriod,
		Description:             description,
		CorrelationID:           correlationID,
		Lines:                   lines,
		JournalType:             meta.JournalType,
		JournalPurpose:          meta.JournalPurpose,
		TransactionDate:         meta.TransactionDate.UTC().Format(glDateLayout),
		PostingDate:             meta.PostingDate.UTC().Format(glDateLayout),
		CurrencyCode:            meta.CurrencyCode,
		CloseJournalDesignation: meta.CloseJournalDesignation,
		OverrideSoftClose:       meta.OverrideSoftClose,
		SoftCloseOverrideReason: meta.SoftCloseOverrideReason,
	}
}

type glJournalLineInput struct {
	AccountCode  string  `json:"account_code"`
	DebitAmount  float64 `json:"debit_amount,omitempty"`
	CreditAmount float64 `json:"credit_amount,omitempty"`
	Description  string  `json:"description,omitempty"`
}

type glJournalCreateResponse struct {
	JournalID string `json:"journal_id"`
	Status    string `json:"status"`
}

// PostAccrualRecognitionJournal creates, validates and posts a balanced
// journal entry for one period's accrual recognition — ACC-07 "must never
// own: Direct ledger writes," so this is the ONLY way a recognition
// becomes an accounting fact: through general-ledger-svc's own
// Create/Validate/Post lifecycle, same as goods-service-receipt-svc's
// PostGRNI client and every other capability that posts to the ledger.
//
// correlationID is the caller's idempotency key (this schedule's own
// schedule_id + fiscal_period). general-ledger-svc's CreateJournal is
// itself idempotent on correlation_id — a replayed recognition run for an
// already-posted period gets the SAME journal back (created=false)
// instead of a duplicate, satisfying the spec's own negative-path
// requirement for "Recognition run replay" without this client needing to
// implement replay detection itself.
func (c *Clients) PostAccrualRecognitionJournal(ctx context.Context, tenantID, legalEntityID, fiscalPeriod, correlationID, principalID, description, debitAccountCode, creditAccountCode string, amount float64, meta domain.GLJournalMeta) (journalID string, err error) {
	body := newGLCreateJournalRequest(tenantID, legalEntityID, fiscalPeriod, description, correlationID, meta, []glJournalLineInput{
		{AccountCode: debitAccountCode, DebitAmount: amount, Description: description},
		{AccountCode: creditAccountCode, CreditAmount: amount, Description: description},
	})
	return c.createValidatePost(ctx, tenantID, principalID, body)
}

// createValidatePost runs general-ledger-svc's Create -> Validate -> Post
// lifecycle for one journal, resuming wherever a replayed create finds it
// (CreateJournal is idempotent on correlation_id).
func (c *Clients) createValidatePost(ctx context.Context, tenantID, principalID string, body glCreateJournalRequest) (string, error) {
	journal, err := c.createGLJournal(ctx, tenantID, principalID, body)
	if err != nil {
		return "", err
	}
	if journal.Status == "PENDING" {
		if err := c.transitionGLJournal(ctx, tenantID, principalID, body.LegalEntityID, journal.JournalID, "validate"); err != nil {
			return "", err
		}
		journal.Status = "VALIDATED"
	}
	if journal.Status == "VALIDATED" {
		if err := c.transitionGLJournal(ctx, tenantID, principalID, body.LegalEntityID, journal.JournalID, "post"); err != nil {
			return "", err
		}
	}
	return journal.JournalID, nil
}

// glReverseJournalResponse mirrors general-ledger-svc's own
// domain.JournalWithLines — only the field this client needs.
type glReverseJournalResponse struct {
	JournalID string `json:"journal_id"`
}

// ReverseGLJournal is ACC-07's own closure of "Auto-reversal duplicates" —
// it calls general-ledger-svc's real ReverseJournal (the same primitive
// ACC-04/ACC-05/ACC-12 all use), which is itself idempotent on
// correlation_id: a retried reversal for the same journal returns the
// SAME reversing journal rather than a second one. correlationID here is
// the caller's own idempotency anchor, distinct from the recognition's
// own correlation_id (schedule_id+fiscal_period) — reversing a posting is
// a different idempotent operation from creating it.
func (c *Clients) ReverseGLJournal(ctx context.Context, tenantID, principalID, legalEntityID, journalID, reason, correlationID string) (reversingJournalID string, err error) {
	payload, err := json.Marshal(map[string]string{"reason": reason, "correlation_id": correlationID})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ledgerURL+"/v1/journals/"+journalID+"/reverse", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	setLedgerEnvelope(ctx, req, tenantID, principalID, legalEntityID)
	req.Header.Set("Idempotency-Key", "gl-journal-reverse:"+correlationID)

	resp, err := c.http.Do(req)
	if err != nil {
		return "", domain.ErrGLServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", domain.ErrJournalPostingFailed
	}
	var out glReverseJournalResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	if out.JournalID == "" {
		return "", domain.ErrGLServiceUnavailable
	}
	return out.JournalID, nil
}

func (c *Clients) createGLJournal(ctx context.Context, tenantID, principalID string, body glCreateJournalRequest) (*glJournalCreateResponse, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ledgerURL+"/v1/journals", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	setLedgerEnvelope(ctx, req, tenantID, principalID, body.LegalEntityID)
	// Keyed on the journal's own business key, so a retried posting presents
	// the same key GL saw the first time.
	req.Header.Set("Idempotency-Key", "gl-journal-create:"+body.CorrelationID)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, domain.ErrGLServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, domain.ErrJournalPostingFailed
	}
	var out glJournalCreateResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	if out.JournalID == "" {
		return nil, domain.ErrGLServiceUnavailable
	}
	return &out, nil
}

func (c *Clients) transitionGLJournal(ctx context.Context, tenantID, principalID, legalEntityID, journalID, action string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ledgerURL+"/v1/journals/"+journalID+"/"+action, nil)
	if err != nil {
		return err
	}
	setLedgerEnvelope(ctx, req, tenantID, principalID, legalEntityID)
	req.Header.Set("Idempotency-Key", "gl-journal-"+action+":"+journalID)

	resp, err := c.http.Do(req)
	if err != nil {
		return domain.ErrGLServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return domain.ErrJournalPostingFailed
	}
	return nil
}

// ChartOfAccountsEntry mirrors general-ledger-svc's ACC-01 domain.Account
// wire shape — only the fields a caller needs to classify a trial-balance
// line onto a statement.
type ChartOfAccountsEntry struct {
	AccountCode string `json:"account_code"`
	AccountName string `json:"account_name"`
	// AccountType is one of ASSET/LIABILITY/EQUITY/REVENUE/EXPENSE -- the
	// same five-value vocabulary general-ledger-svc's chart of accounts and
	// financial-statements-svc's SnapshotContent both use; this client does
	// not translate between two different category vocabularies because
	// there is only ever the one.
	AccountType string `json:"account_type"`
	// Status is ACTIVE or INACTIVE. ACC-09 approval, ACC-10 calculation and
	// ACC-17 validation read every account they check from one chart listing
	// instead of one GET per driver, item or crosswalk entry.
	Status string `json:"status"`
}

// ListChartOfAccounts reads the WHOLE chart in one call — ACC-16's own
// snapshot-from-trial-balance command needs every account's category to
// classify a trial balance's lines, and the chart is tenant-wide reference
// data (not entity- or period-scoped), so one list serves every entity and
// period a tenant ever compiles.
func (c *Clients) ListChartOfAccounts(ctx context.Context, tenantID, principalID string) ([]ChartOfAccountsEntry, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.ledgerURL+"/v1/chart-of-accounts", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)

	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("failed to list chart of accounts via general-ledger-svc", zap.Error(err))
		return nil, domain.ErrGLServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		c.log.Error("general-ledger-svc refused to list the chart of accounts", zap.Int("status", resp.StatusCode))
		return nil, domain.ErrGLServiceUnavailable
	}
	var accounts []ChartOfAccountsEntry
	if err := json.NewDecoder(resp.Body).Decode(&accounts); err != nil {
		return nil, err
	}
	return accounts, nil
}

// PostAllocationJournal posts ONE balanced journal crediting the
// allocation's source account for the full amount and debiting every
// recipient for its computed share — a genuine multi-line posting, unlike
// ACC-07/08's fixed two-line PostAccrualRecognitionJournal, reusing the
// same underlying createGLJournal/transitionGLJournal Create-Validate-Post
// primitives rather than duplicating them.
func (c *Clients) PostAllocationJournal(ctx context.Context, tenantID, legalEntityID, fiscalPeriod, correlationID, principalID, description, sourceAccountCode string, sourceAmount float64, debitLines []domain.AllocationJournalLine, meta domain.GLJournalMeta) (journalID string, err error) {
	lines := make([]glJournalLineInput, 0, len(debitLines)+1)
	for _, l := range debitLines {
		lines = append(lines, glJournalLineInput{AccountCode: l.AccountCode, DebitAmount: l.Amount, Description: description})
	}
	lines = append(lines, glJournalLineInput{AccountCode: sourceAccountCode, CreditAmount: sourceAmount, Description: description})

	return c.createValidatePost(ctx, tenantID, principalID,
		newGLCreateJournalRequest(tenantID, legalEntityID, fiscalPeriod, description, correlationID, meta, lines))
}

// PostMultiLineJournal posts one journal with arbitrary mixed debit/credit
// lines — ACC-10's FX revaluation needs both signs in a single posting
// (some monetary items move by a debit, others by a credit), unlike
// ACC-09's fixed all-debits-plus-one-credit shape. Reuses the same
// createGLJournal/transitionGLJournal Create-Validate-Post primitives
// every other ACC posting client in this file already relies on.
func (c *Clients) PostMultiLineJournal(ctx context.Context, tenantID, legalEntityID, fiscalPeriod, correlationID, principalID, description string, lines []domain.JournalLineInput, meta domain.GLJournalMeta) (journalID string, err error) {
	glLines := make([]glJournalLineInput, len(lines))
	for i, l := range lines {
		glLines[i] = glJournalLineInput{AccountCode: l.AccountCode, DebitAmount: l.DebitAmount, CreditAmount: l.CreditAmount, Description: description}
	}
	return c.createValidatePost(ctx, tenantID, principalID,
		newGLCreateJournalRequest(tenantID, legalEntityID, fiscalPeriod, description, correlationID, meta, glLines))
}

// listJournals fetches one page of journals and REFUSES a full page.
//
// general-ledger-svc bounds its register, so a period with more journals than
// the cap comes back truncated with nothing in the response to say so. A
// trial balance compiled from a truncated ledger is not a smaller trial
// balance, it is a wrong one — and this one is about to be hashed, signed, and
// locked as the period's permanent evidence. Refusing to produce it is the only
// honest option; a close that fails loudly can be retried, a close that quietly
// omits journals cannot be detected afterwards.
func (c *Clients) listJournals(ctx context.Context, tenantID, legalEntityID, fiscalPeriod, status string) ([]glJournal, error) {
	u, err := url.Parse(c.ledgerURL + "/v1/journals")
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("tenant_id", tenantID)
	q.Set("legal_entity_id", legalEntityID)
	q.Set("fiscal_period", fiscalPeriod)
	q.Set("status", status)
	q.Set("limit", strconv.Itoa(ledgerPageLimit))
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Tenant-Id", tenantID)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, domain.ErrGLServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, domain.ErrGLServiceUnavailable
	}

	var list []glJournal
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, err
	}

	if len(list) >= ledgerPageLimit {
		c.log.Error("ledger page came back full — the trial balance may be incomplete",
			zap.String("fiscal_period", fiscalPeriod),
			zap.String("status", status),
			zap.Int("returned", len(list)))
		return nil, domain.ErrLedgerPageTruncated
	}

	return list, nil
}

func (c *Clients) getJournalLines(ctx context.Context, tenantID, journalID string) ([]glJournalLine, error) {
	detail, err := c.getJournal(ctx, tenantID, journalID)
	if err != nil {
		return nil, err
	}
	return detail.Lines, nil
}

func (c *Clients) getJournal(ctx context.Context, tenantID, journalID string) (*glJournalWithLines, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/v1/journals/%s", c.ledgerURL, url.PathEscape(journalID)), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Tenant-Id", tenantID)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, domain.ErrGLServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, domain.ErrGLServiceUnavailable
	}

	var detail glJournalWithLines
	if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
		return nil, err
	}
	return &detail, nil
}

// GetPostedJournal/CheckAPInvoiceExists/CheckARInvoiceExists were ACC-17's
// own closure of its migration-batch write side (source-to-target
// reconciliation and "Open AR/AP included both in history and opening
// state") and were retired along with it — see SPEC_DEVIATIONS.md A9.
// apInvoice itself stays: GetAPSubledgerTotal (ACC-06) still uses it.

// ---------------------------------------------------------------------------
// Accounts Payable Client
// ---------------------------------------------------------------------------

type apInvoice struct {
	InvoiceID string `json:"invoice_id"`
	Status    string `json:"status"`
	// DueDate is the only business date accounts-payable-svc carries — there is
	// no invoice_date column — so it is what places an invoice in a period.
	DueDate       time.Time `json:"due_date"`
	Amount        float64   `json:"amount"`
	InvoiceNumber string    `json:"invoice_number"`
	VendorID      string    `json:"vendor_id"`
}

// subledgerPageLimit is the largest page AP/AR will serve one request
// (each service's own maxLimit). Asked for explicitly, same reasoning as
// ledgerPageLimit above: a caller that never asks silently gets the
// service's default page instead.
const subledgerPageLimit = 500

// GetAPSubledgerTotal sums the OUTSTANDING (not yet PAYMENT_REQUESTED)
// balance of every payable for the legal entity — the AP subledger's own
// total, the other half of ACC-06's reconciliation. Unlike
// GetUnsettledAPInvoicesCount, this is NOT period-bounded by due date: a
// control account balance is a point-in-time total of everything still
// open, not just what happens to fall due within the period being closed.
//
// A full page is refused rather than summed, same doctrine as
// listJournals: a control run is recorded as permanent evidence, and a
// total that might be understated must never be persisted as if it were
// complete.
func (c *Clients) GetAPSubledgerTotal(ctx context.Context, tenantID, legalEntityID string) (float64, error) {
	u, err := url.Parse(c.apURL + "/v1/invoices")
	if err != nil {
		return 0, err
	}
	q := u.Query()
	q.Set("tenant_id", tenantID)
	q.Set("legal_entity_id", legalEntityID)
	q.Set("limit", strconv.Itoa(subledgerPageLimit))
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Tenant-Id", tenantID)

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, domain.ErrAPServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, domain.ErrAPServiceUnavailable
	}

	var list []apInvoice
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return 0, err
	}

	if len(list) >= subledgerPageLimit {
		c.log.Error("AP invoice page came back full — the subledger total may be incomplete",
			zap.String("legal_entity_id", legalEntityID), zap.Int("returned", len(list)))
		return 0, domain.ErrSubledgerPageTruncated
	}

	var total float64
	for _, inv := range list {
		if inv.Status != "PAYMENT_REQUESTED" {
			total += inv.Amount
		}
	}
	return total, nil
}

// ---------------------------------------------------------------------------
// Accounts Receivable Client
// ---------------------------------------------------------------------------

type arInvoice struct {
	InvoiceID     string    `json:"invoice_id"`
	Status        string    `json:"status"`
	DueDate       time.Time `json:"due_date"`
	Amount        float64   `json:"amount"`
	InvoiceNumber string    `json:"invoice_number"`
	CustomerID    string    `json:"customer_id"`
}

// GetARSubledgerTotal sums the OUTSTANDING (not yet PAID) balance of every
// receivable for the legal entity — the AR half of ACC-06, same posture as
// GetAPSubledgerTotal: not period-bounded by due date, and a full page is
// refused rather than summed.
func (c *Clients) GetARSubledgerTotal(ctx context.Context, tenantID, legalEntityID string) (float64, error) {
	u, err := url.Parse(c.arURL + "/v1/invoices")
	if err != nil {
		return 0, err
	}
	q := u.Query()
	q.Set("tenant_id", tenantID)
	q.Set("legal_entity_id", legalEntityID)
	q.Set("limit", strconv.Itoa(subledgerPageLimit))
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Tenant-Id", tenantID)

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, domain.ErrARServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, domain.ErrARServiceUnavailable
	}

	var list []arInvoice
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return 0, err
	}

	if len(list) >= subledgerPageLimit {
		c.log.Error("AR invoice page came back full — the subledger total may be incomplete",
			zap.String("legal_entity_id", legalEntityID), zap.Int("returned", len(list)))
		return 0, domain.ErrSubledgerPageTruncated
	}

	var total float64
	for _, inv := range list {
		if inv.Status != "PAID" {
			total += inv.Amount
		}
	}
	return total, nil
}

// assetNetBookValueResponse mirrors asset-management-svc's own
// GET /v1/assets/net-book-value wire shape — only the field this client
// needs.
type assetNetBookValueResponse struct {
	NetBookValueTotal float64 `json:"net_book_value_total"`
}

// GetAssetNetBookValueTotal asks asset-management-svc for the real, live
// sum of cost_basis minus latest accumulated depreciation across every
// ACTIVE depreciation schedule for one legal entity and one caller-
// declared book — the ASSETS half of ACC-06, extended to satisfy the
// AST/INV/PRJ domain spec's own §9 "Assets → GL" reconciliation
// assertion. Not period-bounded, same posture as GetAPSubledgerTotal/
// GetARSubledgerTotal: a control account balance is a point-in-time
// total, not scoped to a fiscal period's own transactions.
func (c *Clients) GetAssetNetBookValueTotal(ctx context.Context, tenantID, legalEntityID, bookID string) (float64, error) {
	u, err := url.Parse(c.assetURL + "/v1/assets/net-book-value")
	if err != nil {
		return 0, err
	}
	q := u.Query()
	q.Set("legal_entity_id", legalEntityID)
	q.Set("book_id", bookID)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Tenant-Id", tenantID)

	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("failed to fetch net book value from asset-management-svc", zap.Error(err))
		return 0, domain.ErrAssetServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, domain.ErrAssetServiceUnavailable
	}

	var out assetNetBookValueResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	return out.NetBookValueTotal, nil
}

// assetDepreciationCompletenessResponse mirrors asset-management-svc's
// own GET /v1/depreciation-schedules/completeness wire shape.
type assetDepreciationCompletenessResponse struct {
	CoveredCount  int `json:"covered_count"`
	EligibleCount int `json:"eligible_count"`
}

// GetAssetDepreciationCompleteness is ACC-06's DEPRECIATION_COMPLETENESS
// source — a coverage check, not a balance, satisfying the AST/INV/PRJ
// domain spec's own §9 "Depreciation completeness" assertion.
func (c *Clients) GetAssetDepreciationCompleteness(ctx context.Context, tenantID, legalEntityID, fiscalPeriod string) (covered, eligible int, err error) {
	u, err := url.Parse(c.assetURL + "/v1/depreciation-schedules/completeness")
	if err != nil {
		return 0, 0, err
	}
	q := u.Query()
	q.Set("legal_entity_id", legalEntityID)
	q.Set("fiscal_period", fiscalPeriod)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("X-Tenant-Id", tenantID)

	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("failed to fetch depreciation completeness from asset-management-svc", zap.Error(err))
		return 0, 0, domain.ErrAssetServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, 0, domain.ErrAssetServiceUnavailable
	}

	var out assetDepreciationCompletenessResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, 0, err
	}
	return out.CoveredCount, out.EligibleCount, nil
}

// inventoryNegativeOnHandResponse mirrors inventory-management-svc's own
// GET /v1/on-hand/negative-count wire shape.
type inventoryNegativeOnHandResponse struct {
	NegativeOnHandCount int `json:"negative_on_hand_count"`
}

// GetInventoryNegativeOnHandCount is ACC-06's INVENTORY_QUANTITY
// source — satisfies the AST/INV/PRJ domain spec's own §9 "Inventory
// quantity" assertion. Like DEPRECIATION_COMPLETENESS, this is an
// integrity check with no GL side, not a balance comparison.
func (c *Clients) GetInventoryNegativeOnHandCount(ctx context.Context, tenantID, legalEntityID string) (int, error) {
	u, err := url.Parse(c.inventoryURL + "/v1/on-hand/negative-count")
	if err != nil {
		return 0, err
	}
	q := u.Query()
	q.Set("legal_entity_id", legalEntityID)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Tenant-Id", tenantID)

	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("failed to fetch negative on-hand count from inventory-management-svc", zap.Error(err))
		return 0, domain.ErrInventoryServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, domain.ErrInventoryServiceUnavailable
	}

	var out inventoryNegativeOnHandResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	return out.NegativeOnHandCount, nil
}

// WithFinancialControlURL sets the financial-control-svc base URL used by
// GetCloseGate and returns c for chaining.
func (c *Clients) WithFinancialControlURL(u string) *Clients {
	c.financialControlURL = u
	return c
}

// GetCloseGate asks financial-control-svc whether the mandatory controls for
// the entity/period are certified (ZS-CONTROL-001 s22). Any transport error,
// non-200 status or undecodable body is ErrFinancialControlUnavailable: "could
// not ask" must never be read as "gate open". The principal is forwarded as
// X-Principal-Id, same as CompileTrialBalance; like the other non-authz
// service-to-service calls it uses the plain http client (mTLS is pilot-only
// for authorization-svc).
func (c *Clients) GetCloseGate(ctx context.Context, tenantID, principalID, legalEntityID, periodID string) (*domain.CloseGateResponse, error) {
	u, err := url.Parse(c.financialControlURL + "/controls/v1/close-gate")
	if err != nil {
		return nil, domain.ErrFinancialControlUnavailable
	}
	q := u.Query()
	q.Set("legal_entity_id", legalEntityID)
	q.Set("period_id", periodID)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, domain.ErrFinancialControlUnavailable
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)

	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("failed to fetch close gate from financial-control-svc", zap.Error(err))
		return nil, domain.ErrFinancialControlUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		c.log.Error("financial-control-svc close gate returned non-200", zap.Int("status", resp.StatusCode))
		return nil, domain.ErrFinancialControlUnavailable
	}

	var out domain.CloseGateResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		c.log.Error("failed to decode close gate from financial-control-svc", zap.Error(err))
		return nil, domain.ErrFinancialControlUnavailable
	}
	return &out, nil
}

// inventoryUnapprovedVarianceResponse mirrors inventory-management-svc's
// own GET /v1/stock-counts/unapproved-variance-count wire shape.
type inventoryUnapprovedVarianceResponse struct {
	UnapprovedVarianceCount int `json:"unapproved_variance_count"`
}

// GetInventoryUnapprovedVarianceCount is ACC-06's STOCK_COUNT source —
// an integrity check with no GL side, satisfying the AST/INV/PRJ domain
// spec's own §9 "Stock count" assertion the same way
// GetInventoryNegativeOnHandCount satisfies "Inventory quantity."
func (c *Clients) GetInventoryUnapprovedVarianceCount(ctx context.Context, tenantID, legalEntityID, fiscalPeriod string) (int, error) {
	u, err := url.Parse(c.inventoryURL + "/v1/stock-counts/unapproved-variance-count")
	if err != nil {
		return 0, err
	}
	q := u.Query()
	q.Set("legal_entity_id", legalEntityID)
	q.Set("fiscal_period", fiscalPeriod)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Tenant-Id", tenantID)

	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("failed to fetch unapproved variance count from inventory-management-svc", zap.Error(err))
		return 0, domain.ErrInventoryServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, domain.ErrInventoryServiceUnavailable
	}

	var out inventoryUnapprovedVarianceResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	return out.UnapprovedVarianceCount, nil
}

// inventoryValueTotalResponse mirrors inventory-management-svc's own
// GET /v1/valuation/inventory-value-total wire shape.
type inventoryValueTotalResponse struct {
	InventoryValueTotal float64 `json:"inventory_value_total"`
}

// GetInventoryValueTotal is ACC-06's INVENTORY_VALUE source — a REAL GL
// balance comparison (unlike INVENTORY_QUANTITY/DEPRECIATION_COMPLETENESS),
// satisfying the AST/INV/PRJ domain spec's own §9 "Inventory value → GL"
// assertion the same way GetAssetNetBookValueTotal satisfies "Assets →
// GL": a live sum of open cost-layer value, reconciled against a
// caller-resolved GL control account.
func (c *Clients) GetInventoryValueTotal(ctx context.Context, tenantID, legalEntityID string) (float64, error) {
	u, err := url.Parse(c.inventoryURL + "/v1/valuation/inventory-value-total")
	if err != nil {
		return 0, err
	}
	q := u.Query()
	q.Set("legal_entity_id", legalEntityID)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Tenant-Id", tenantID)

	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("failed to fetch inventory value total from inventory-management-svc", zap.Error(err))
		return 0, domain.ErrInventoryServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, domain.ErrInventoryServiceUnavailable
	}

	var out inventoryValueTotalResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	return out.InventoryValueTotal, nil
}

// projectPostedRevenueResponse mirrors project-accounting-svc's own
// GET /v1/recognition/posted-revenue wire shape.
type projectPostedRevenueResponse struct {
	PostedRevenueTotal float64 `json:"posted_revenue_total"`
}

// GetProjectPostedRevenueTotal is ACC-06's PROJECT_REVENUE source — a
// REAL GL balance comparison, satisfying the AST/INV/PRJ domain spec's
// own §9 "Project revenue/WIP → GL" assertion the same way
// GetAssetNetBookValueTotal/GetInventoryValueTotal satisfy their own
// GL-comparison assertions: a live sum of only-actually-posted revenue,
// reconciled against a caller-resolved GL revenue control account.
func (c *Clients) GetProjectPostedRevenueTotal(ctx context.Context, tenantID, legalEntityID, fiscalPeriod string) (float64, error) {
	u, err := url.Parse(c.projectURL + "/v1/recognition/posted-revenue")
	if err != nil {
		return 0, err
	}
	q := u.Query()
	q.Set("legal_entity_id", legalEntityID)
	q.Set("fiscal_period", fiscalPeriod)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Tenant-Id", tenantID)

	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("failed to fetch posted revenue total from project-accounting-svc", zap.Error(err))
		return 0, domain.ErrProjectServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, domain.ErrProjectServiceUnavailable
	}

	var out projectPostedRevenueResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	return out.PostedRevenueTotal, nil
}

// ---------------------------------------------------------------------------
// Document Vault Client
// ---------------------------------------------------------------------------

type docReq struct {
	TenantID        string `json:"tenant_id"`
	LegalEntityID   string `json:"legal_entity_id"`
	Title           string `json:"title"`
	Classification  string `json:"classification"`
	RetentionPolicy string `json:"retention_policy"`
	ContentType     string `json:"content_type"`
	ContentBase64   string `json:"content_base64"`
}

// docResp is document-vault-svc's actual reply to a create.
//
// It returns the document object itself, NOT wrapped in a "document" envelope —
// this used to decode `{"document": {"document_id": …}}`, so the id was always
// empty and every close ended in "document_id was missing in vault response".
// The third response-shape mismatch in this service's outbound clients, all of
// them invisible to a test suite that stubs the dependency out.
type docResp struct {
	DocumentID string `json:"document_id"`
}

func (c *Clients) UploadCloseEvidence(ctx context.Context, tenantID, legalEntityID, periodName string, trialBalance map[string]float64, principalID string) (string, error) {
	contentBytes, err := json.Marshal(trialBalance)
	if err != nil {
		return "", err
	}

	contentBase64 := base64.StdEncoding.EncodeToString(contentBytes)

	reqBody, _ := json.Marshal(docReq{
		TenantID:        tenantID,
		LegalEntityID:   legalEntityID,
		Title:           fmt.Sprintf("Close Evidence Trail Balance — %s", periodName),
		Classification:  "CONFIDENTIAL",
		RetentionPolicy: "DEFAULT",
		ContentType:     "application/json",
		ContentBase64:   contentBase64,
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.vaultURL+"/v1/documents", bytes.NewReader(reqBody))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Principal-Id", principalID) // the creator recorded on the document
	req.Header.Set("X-Tenant-Id", tenantID)       // tenant scope, as every other call here sends
	req.Header.Set("X-Legal-Entity-Id", legalEntityID)

	// document-vault-svc validates the same canonical envelope contract this
	// service does and answers 400 envelope_incomplete without it — and because
	// every non-2xx below maps to ErrVaultServiceUnavailable, a missing header
	// surfaced as a 503 blaming the vault for a fault in this client, so the
	// close died at its final step with nothing wrong downstream. Same defect
	// and same fix as the authorization-svc call above.
	//
	// The values are the CALLER's, taken from the envelope the middleware
	// already parsed into this request's context. Minting fresh ones would
	// satisfy the contract and lose the only thing it is for: close evidence
	// traceable to the close that produced it.
	vaultRequestID := middleware.GetReqID(ctx)
	// Service-to-service. "system" is in the contract's accepted set; the
	// caller's own channel replaces it when the envelope carries one.
	vaultSourceChannel := "system"
	if env, ok := svcenvelope.FromContext(ctx); ok {
		if env.RequestID != "" {
			vaultRequestID = env.RequestID
		}
		if env.SourceChannel != "" {
			vaultSourceChannel = string(env.SourceChannel)
		}
		if env.CorrelationID != "" {
			req.Header.Set("X-Correlation-ID", env.CorrelationID)
		}
		if env.CausationID != "" {
			req.Header.Set("X-Causation-Id", env.CausationID)
		}
	}
	if req.Header.Get("X-Correlation-ID") == "" {
		req.Header.Set("X-Correlation-ID", vaultRequestID)
	}
	req.Header.Set("X-Request-Id", vaultRequestID)
	req.Header.Set("X-Source-Channel", vaultSourceChannel)
	// The trial balance is governed financial content, so the vault requires a
	// stated reason for access before it will hold it.
	req.Header.Set("X-Purpose-Context", "financial_close_evidence")
	// One evidence document per (close attempt, period): a retry of the SAME
	// close must not file a second trial balance, while a genuinely new attempt
	// carries a new request id and is a distinct document.
	req.Header.Set("Idempotency-Key", vaultRequestID+":close-evidence:"+periodName)

	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("failed to call document-vault-svc", zap.Error(err))
		return "", domain.ErrVaultServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		// The status is logged because the two failure modes need different
		// responses and the error type alone cannot tell them apart: a 4xx is a
		// fault in this request, a 5xx is the vault genuinely being down.
		c.log.Error("document-vault-svc returned non-200/201 status", zap.Int("status", resp.StatusCode))
		return "", domain.ErrVaultServiceUnavailable
	}

	var dResp docResp
	if err := json.NewDecoder(resp.Body).Decode(&dResp); err != nil {
		return "", err
	}

	if dResp.DocumentID == "" {
		return "", errors.New("document_id was missing in vault response")
	}

	return dResp.DocumentID, nil
}

// WithBankingURLs sets treasury-svc (the entity's bank accounts, BNK-01) and
// bank-reconciliation-svc (their reconciliation status, BNK-05).
func (c *Clients) WithBankingURLs(treasuryURL, bankReconURL string) *Clients {
	c.treasuryURL, c.bankReconURL = treasuryURL, bankReconURL
	return c
}

// ListBankAccounts returns the entity's bank accounts from treasury-svc.
// Any failure is an error, never an empty list: "no accounts" would close a
// period with no cash reconciliation at all.
func (c *Clients) ListBankAccounts(ctx context.Context, tenantID, principalID, legalEntityID string) ([]domain.BankAccountRef, error) {
	if c.treasuryURL == "" || strings.TrimSpace(legalEntityID) == "" {
		return nil, domain.ErrTreasuryUnavailable
	}
	u, err := url.Parse(c.treasuryURL + "/v1/treasury/accounts")
	if err != nil {
		return nil, domain.ErrTreasuryUnavailable
	}
	q := u.Query()
	q.Set("legal_entity_id", legalEntityID)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, domain.ErrTreasuryUnavailable
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("treasury-svc unreachable", zap.Error(err))
		return nil, domain.ErrTreasuryUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		c.log.Error("treasury-svc account list returned non-200", zap.Int("status", resp.StatusCode))
		return nil, domain.ErrTreasuryUnavailable
	}
	var accounts []domain.BankAccountRef
	if err := json.NewDecoder(resp.Body).Decode(&accounts); err != nil {
		return nil, fmt.Errorf("%w: decode accounts: %v", domain.ErrTreasuryUnavailable, err)
	}
	// Defence in depth: treasury filters by entity, but an account of another
	// entity must never be counted, or excluded, on this one's behalf.
	out := accounts[:0]
	for _, a := range accounts {
		if a.LegalEntityID == legalEntityID {
			out = append(out, a)
		}
	}
	return out, nil
}

// GetTreasuryCloseBlockers asks treasury-svc which settled cross-entity transfers keep the legal entity's books from
// closing through the given day (tracker TR-05c4; treasury B49, GET /v1/treasury/close-blockers). Any failure is an
// error, never an empty list: "nothing blocks" is the only answer that lets a close through. treasury's 403 is a
// permission (ErrTreasuryCloseBlockersForbidden), not an outage. An answer about another entity or day, or a blocker
// that names neither leg's entity as this one, is refused as malformed.
func (c *Clients) GetTreasuryCloseBlockers(ctx context.Context, tenantID, principalID, legalEntityID string, through time.Time) ([]domain.TreasuryCloseBlocker, error) {
	if c.treasuryURL == "" || strings.TrimSpace(legalEntityID) == "" {
		return nil, domain.ErrTreasuryUnavailable
	}
	u, err := url.Parse(c.treasuryURL + "/v1/treasury/close-blockers")
	if err != nil {
		return nil, domain.ErrTreasuryUnavailable
	}
	day := through.UTC().Format("2006-01-02")
	q := u.Query()
	q.Set("legal_entity_id", legalEntityID)
	q.Set("through", day)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, domain.ErrTreasuryUnavailable
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("treasury-svc unreachable", zap.Error(err))
		return nil, domain.ErrTreasuryUnavailable
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden:
		return nil, domain.ErrTreasuryCloseBlockersForbidden
	default:
		c.log.Error("treasury-svc close blockers returned non-200", zap.Int("status", resp.StatusCode))
		return nil, fmt.Errorf("%w: close blockers answered %d", domain.ErrTreasuryUnavailable, resp.StatusCode)
	}
	var out struct {
		LegalEntityID string                         `json:"legal_entity_id"`
		Through       string                         `json:"through"`
		Blockers      *[]domain.TreasuryCloseBlocker `json:"blockers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("%w: decode close blockers: %v", domain.ErrTreasuryUnavailable, err)
	}
	if out.Blockers == nil || out.LegalEntityID != legalEntityID || out.Through != day {
		return nil, fmt.Errorf("%w: close blockers answered for %q through %q (asked %q through %s), or without a blocker list",
			domain.ErrTreasuryUnavailable, out.LegalEntityID, out.Through, legalEntityID, day)
	}
	for _, b := range *out.Blockers {
		if b.TransferID == "" || (b.SourceLegalEntityID != legalEntityID && b.TargetLegalEntityID != legalEntityID) {
			return nil, fmt.Errorf("%w: close blocker %q is not this entity's", domain.ErrTreasuryUnavailable, b.TransferID)
		}
	}
	return *out.Blockers, nil
}

// GetBankReconciliationStatus asks bank-reconciliation-svc for each account's
// latest certified and latest run with a statement date in [start, end].
func (c *Clients) GetBankReconciliationStatus(ctx context.Context, tenantID, principalID, legalEntityID string, start, end time.Time) ([]domain.BankAccountReconStatus, error) {
	if c.bankReconURL == "" {
		return nil, domain.ErrBankReconciliationUnavailable
	}
	u, err := url.Parse(c.bankReconURL + "/v1/reconciliation-runs/period-status")
	if err != nil {
		return nil, domain.ErrBankReconciliationUnavailable
	}
	q := u.Query()
	q.Set("legal_entity_id", legalEntityID)
	q.Set("period_start", start.UTC().Format("2006-01-02"))
	q.Set("period_end", end.UTC().Format("2006-01-02"))
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, domain.ErrBankReconciliationUnavailable
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("bank-reconciliation-svc unreachable", zap.Error(err))
		return nil, domain.ErrBankReconciliationUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		c.log.Error("bank-reconciliation-svc period status returned non-200", zap.Int("status", resp.StatusCode))
		return nil, domain.ErrBankReconciliationUnavailable
	}
	var out struct {
		Accounts []domain.BankAccountReconStatus `json:"accounts"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("%w: decode period status: %v", domain.ErrBankReconciliationUnavailable, err)
	}
	return out.Accounts, nil
}
