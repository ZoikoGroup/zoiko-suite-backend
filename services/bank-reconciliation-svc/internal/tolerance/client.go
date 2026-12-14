// Package tolerance resolves the governed tolerance a matching rule set
// references, from its single authority, financial-control-svc, and refuses
// anything it cannot prove: the answer is re-checked field by field and its
// digest recomputed before it is allowed to become part of a run's pin.
// Nothing here guesses a default; every failure is a refusal.
package tolerance

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/envelope"
)

const maxBody = 1 << 20

// Query names the tolerance wanted. AsOf is the pin date (YYYY-MM-DD).
type Query struct {
	TenantID      string
	PrincipalID   string
	LegalEntityID string
	Metric        string
	Context       string
	AsOf          string
	CorrelationID string
}

// Resolver resolves a governed tolerance. The pinning store depends on this
// interface so tests (and an exact-only rule set) need no network.
type Resolver interface {
	Resolve(ctx context.Context, q Query) (*domain.PinnedTolerance, error)
}

// HTTPClient calls financial-control-svc's resolution endpoint.
type HTTPClient struct {
	baseURL string
	http    *http.Client
}

// NewHTTPClient returns a client for the service at baseURL.
func NewHTTPClient(baseURL string) *HTTPClient {
	return &HTTPClient{baseURL: baseURL, http: &http.Client{Timeout: 10 * time.Second}}
}

type wire struct {
	ToleranceID         string     `json:"tolerance_id"`
	TenantID            string     `json:"tenant_id"`
	LegalEntityID       string     `json:"legal_entity_id"`
	Metric              string     `json:"metric"`
	ToleranceVersion    int        `json:"tolerance_version"`
	AbsoluteTolerance   string     `json:"absolute_tolerance"`
	PercentageTolerance string     `json:"percentage_tolerance"`
	PercentageBase      string     `json:"percentage_base"`
	DateToleranceDays   int        `json:"date_tolerance_days"`
	DateBasis           string     `json:"date_basis"`
	Currency            string     `json:"currency"`
	PermittedContexts   []string   `json:"permitted_contexts"`
	EffectiveFrom       string     `json:"effective_from"`
	ApprovedBy          *string    `json:"approved_by"`
	ApprovedAt          *time.Time `json:"approved_at"`
	Context             string     `json:"context"`
	AsOf                string     `json:"as_of"`
	PolicyDigest        string     `json:"policy_digest"`
}

// Resolve asks financial-control-svc and verifies the answer.
func (c *HTTPClient) Resolve(ctx context.Context, q Query) (*domain.PinnedTolerance, error) {
	params := url.Values{}
	params.Set("legal_entity_id", q.LegalEntityID)
	params.Set("metric", q.Metric)
	params.Set("context", q.Context)
	params.Set("as_of", q.AsOf)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/controls/v1/tolerance-policies/resolve?"+params.Encode(), nil)
	if err != nil {
		return nil, domain.ErrToleranceUnavailable
	}
	req.Header.Set(envelope.HeaderTenantID, q.TenantID)
	req.Header.Set(envelope.HeaderActorSubjectID, q.PrincipalID)
	req.Header.Set(envelope.HeaderLegalEntityID, q.LegalEntityID)
	req.Header.Set(envelope.HeaderCorrelationID, q.CorrelationID)
	req.Header.Set(envelope.HeaderRequestID, uuid.NewString())
	req.Header.Set(envelope.HeaderSourceChannel, string(envelope.ChannelSystem))

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, domain.ErrToleranceUnavailable
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, domain.ErrToleranceUnavailable
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, domain.ErrToleranceNotConfigured
	case http.StatusUnprocessableEntity:
		return nil, domain.ErrToleranceContextNotPermitted
	default:
		return nil, domain.ErrToleranceUnavailable
	}
	var w wire
	if err := json.Unmarshal(body, &w); err != nil {
		return nil, domain.ErrToleranceUnavailable
	}
	return verify(q, w)
}

// verify refuses an answer that is not exactly the approved, effective policy
// asked for, then recomputes its digest.
func verify(q Query, w wire) (*domain.PinnedTolerance, error) {
	if w.ApprovedBy == nil || *w.ApprovedBy == "" || w.ApprovedAt == nil || w.ApprovedAt.IsZero() {
		return nil, domain.ErrToleranceIntegrity // never approved
	}
	if w.TenantID != q.TenantID || w.LegalEntityID != q.LegalEntityID || w.Metric != q.Metric ||
		w.Context != q.Context || w.AsOf != q.AsOf {
		return nil, domain.ErrToleranceIntegrity // not the policy asked for
	}
	if w.EffectiveFrom == "" || w.EffectiveFrom > q.AsOf { // ISO dates order lexically
		return nil, domain.ErrToleranceIntegrity // not yet in effect
	}
	p := domain.PinnedTolerance{
		PolicyID: w.ToleranceID, TenantID: w.TenantID, LegalEntityID: w.LegalEntityID, Metric: w.Metric,
		PolicyVersion: w.ToleranceVersion, AbsoluteTolerance: w.AbsoluteTolerance,
		PercentageTolerance: w.PercentageTolerance, PercentageBase: w.PercentageBase,
		DateToleranceDays: w.DateToleranceDays, DateBasis: w.DateBasis, Currency: w.Currency,
		PermittedContexts: w.PermittedContexts, EffectiveFrom: w.EffectiveFrom, ApprovedBy: *w.ApprovedBy,
		ApprovedAt: *w.ApprovedAt, Context: w.Context, AsOf: w.AsOf, PolicyDigest: w.PolicyDigest,
	}
	if p.PolicyID == "" || p.PolicyVersion < 1 || p.DateToleranceDays < 0 {
		return nil, domain.ErrToleranceIntegrity
	}
	if p.PolicyDigest == "" || p.ComputeDigest() != p.PolicyDigest {
		return nil, domain.ErrToleranceIntegrity
	}
	permitted := false
	for _, c := range p.PermittedContexts {
		if c == q.Context {
			permitted = true
		}
	}
	if !permitted { // an empty list permits nothing
		return nil, domain.ErrToleranceContextNotPermitted
	}
	switch p.DateBasis {
	case "CALENDAR":
	case "BUSINESS":
		return nil, domain.ErrToleranceUnsupportedBasis
	default:
		return nil, domain.ErrToleranceIntegrity
	}
	return &p, nil
}
