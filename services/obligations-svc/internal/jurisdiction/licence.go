package jurisdiction

// Licence evaluation (LEG-12). obligations-svc never derives a licence's validity window itself: it asks
// jurisdiction-rules-svc (POST /v1/licences:evaluate, action LICENCE_EVALUATE), which derives it from a released,
// signed LICENCE_TYPE rule and records the decision. The answer is returned verbatim for the caller to record.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"go.uber.org/zap"
	idenv "zoiko.io/identity-envelope"

	"zoiko.io/obligations-svc/internal/circuitbreaker"
	"zoiko.io/obligations-svc/internal/domain"
	svcenvelope "zoiko.io/obligations-svc/internal/envelope"
)

// LicenceRequest is the body of POST /v1/licences:evaluate.
type LicenceRequest struct {
	Jurisdiction string  `json:"jurisdiction"`
	LicenceCode  string  `json:"licence_code"`
	IssueDate    string  `json:"issue_date"`
	ExpiryDate   *string `json:"expiry_date,omitempty"`
	AsOf         string  `json:"as_of"`
	PackRef      string  `json:"pack_ref,omitempty"`
	PackVersion  string  `json:"pack_version,omitempty"`
}

// LicenceEvaluator asks jurisdiction-rules-svc for a licence's validity window.
type LicenceEvaluator interface {
	// EvaluateLicence returns the answer for any answered outcome (LICENCE_EVALUATED, NO_RULE or a refusal such as
	// LICENCE_TERM_EXCEEDED). It returns domain.ErrJurisdictionServiceUnavailable when the service cannot answer,
	// domain.ErrRulePackNotCertified (wrapped with it) when the pack cannot be verified, domain.ErrAuthorizationDenied
	// when the caller may not evaluate, and domain.ErrLicenceEvaluatorNotConfigured when no connection is configured.
	EvaluateLicence(ctx context.Context, req LicenceRequest, idempotencyKey string) (*domain.LicenceAnswer, error)
}

// UnconfiguredLicenceEvaluator is the connector when no jurisdiction-rules-svc URL is set: NOT_CONFIGURED.
type UnconfiguredLicenceEvaluator struct{}

// EvaluateLicence always answers domain.ErrLicenceEvaluatorNotConfigured.
func (UnconfiguredLicenceEvaluator) EvaluateLicence(context.Context, LicenceRequest, string) (*domain.LicenceAnswer, error) {
	return nil, domain.ErrLicenceEvaluatorNotConfigured
}

// HTTPLicenceEvaluator calls jurisdiction-rules-svc.
type HTTPLicenceEvaluator struct {
	baseURL string
	client  *http.Client
	log     *zap.Logger
	breaker *circuitbreaker.CircuitBreaker
}

// NewHTTPLicenceEvaluator binds an evaluator to baseURL (no trailing slash). An empty baseURL yields the
// NOT_CONFIGURED evaluator.
func NewHTTPLicenceEvaluator(baseURL string, log *zap.Logger) LicenceEvaluator {
	if baseURL == "" {
		return UnconfiguredLicenceEvaluator{}
	}
	return &HTTPLicenceEvaluator{baseURL: baseURL, log: log, client: &http.Client{Timeout: 5 * time.Second},
		breaker: circuitbreaker.NewCircuitBreaker("jurisdiction-rules-svc-licence", circuitbreaker.DefaultConfig())}
}

type licenceWire struct {
	DecisionID string `json:"decision_id"`
	Licence    struct {
		Outcome    string `json:"outcome"`
		Resolution *struct {
			Outcome     string   `json:"outcome"`
			Explanation []string `json:"explanation"`
			Pack        *struct {
				PackRef       string `json:"pack_ref"`
				Version       string `json:"version"`
				PackVersionID string `json:"pack_version_id"`
			} `json:"pack"`
			Rule *struct {
				RuleID        string `json:"rule_id"`
				ContentDigest string `json:"content_digest"`
			} `json:"rule"`
		} `json:"resolution"`
		Licence *struct {
			Outcome            string   `json:"outcome"`
			Status             string   `json:"status"`
			ValidUntil         string   `json:"valid_until"`
			RenewalWindowOpens string   `json:"renewal_window_opens"`
			GraceEndsOn        string   `json:"grace_ends_on"`
			DaysToExpiry       *int     `json:"days_to_expiry"`
			EvidenceRequired   []string `json:"evidence_required"`
			Explanation        []string `json:"explanation"`
		} `json:"licence"`
	} `json:"licence"`
}

func toLicenceAnswer(w licenceWire, raw []byte) *domain.LicenceAnswer {
	a := &domain.LicenceAnswer{DecisionID: w.DecisionID, Outcome: w.Licence.Outcome, Raw: append(json.RawMessage(nil), raw...),
		EvidenceRequired: []string{}, Explanation: []string{}}
	if r := w.Licence.Resolution; r != nil {
		a.Explanation = append(a.Explanation, r.Explanation...)
		if r.Pack != nil {
			a.PackRef, a.PackVersion, a.PackVersionID = r.Pack.PackRef, r.Pack.Version, r.Pack.PackVersionID
		}
		if r.Rule != nil {
			a.RuleID, a.RuleContentDigest = r.Rule.RuleID, r.Rule.ContentDigest
		}
	}
	if l := w.Licence.Licence; l != nil {
		a.Outcome, a.Status, a.ValidUntil, a.RenewalWindowOpens, a.GraceEndsOn, a.DaysToExpiry = l.Outcome, l.Status, l.ValidUntil, l.RenewalWindowOpens, l.GraceEndsOn, l.DaysToExpiry
		if l.EvidenceRequired != nil {
			a.EvidenceRequired = l.EvidenceRequired
		}
		a.Explanation = append(a.Explanation, l.Explanation...)
	}
	return a
}

// EvaluateLicence implements LicenceEvaluator.
func (c *HTTPLicenceEvaluator) EvaluateLicence(ctx context.Context, in LicenceRequest, idempotencyKey string) (*domain.LicenceAnswer, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	var out *domain.LicenceAnswer
	err = c.breaker.Execute(ctx, func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/licences:evaluate", bytes.NewReader(body))
		if err != nil {
			return domain.ErrJurisdictionServiceUnavailable
		}
		req.Header.Set("Content-Type", "application/json")
		if idempotencyKey != "" {
			req.Header.Set("Idempotency-Key", idempotencyKey)
		}
		svcenvelope.ForwardTo(ctx, req)
		idenv.Forward(ctx, req)
		resp, err := c.client.Do(req)
		if err != nil {
			c.log.Error("jurisdiction-rules-svc unreachable for a licence evaluation; failing closed", zap.Error(err))
			return domain.ErrJurisdictionServiceUnavailable
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		switch resp.StatusCode {
		case http.StatusOK, http.StatusUnprocessableEntity, http.StatusConflict:
		case http.StatusForbidden, http.StatusUnauthorized:
			return domain.ErrAuthorizationDenied
		case http.StatusBadRequest:
			return fmt.Errorf("%w: jurisdiction-rules-svc refused the licence facts: %s", domain.ErrInvalidField, truncate(raw))
		default:
			if resp.StatusCode == http.StatusServiceUnavailable && bytes.Contains(raw, []byte("pack_unverified")) {
				return fmt.Errorf("%w: %w", domain.ErrJurisdictionServiceUnavailable, domain.ErrRulePackNotCertified)
			}
			c.log.Error("unexpected answer from jurisdiction-rules-svc licence evaluation; failing closed", zap.Int("status", resp.StatusCode))
			return domain.ErrJurisdictionServiceUnavailable
		}
		var w licenceWire
		if err := json.Unmarshal(raw, &w); err != nil {
			return domain.ErrJurisdictionServiceUnavailable
		}
		if w.Licence.Outcome == "" && w.Licence.Licence == nil {
			if resp.StatusCode == http.StatusConflict {
				// a 409 with no licence body is an idempotency conflict
				return fmt.Errorf("%w: jurisdiction-rules-svc: %s", domain.ErrConflict, truncate(raw))
			}
			return domain.ErrJurisdictionServiceUnavailable
		}
		out = toLicenceAnswer(w, raw)
		return nil
	})
	if errors.Is(err, circuitbreaker.ErrCircuitOpen) {
		return nil, domain.ErrJurisdictionServiceUnavailable
	}
	return out, err
}
