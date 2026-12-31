// Package legregister reads authoritative LEG-10 facts (the permits and licences register, held by filing-tracker-svc).
package legregister

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	"go.uber.org/zap"
	idenv "zoiko.io/identity-envelope"

	"zoiko.io/obligations-svc/internal/circuitbreaker"
	"zoiko.io/obligations-svc/internal/domain"
	svcenvelope "zoiko.io/obligations-svc/internal/envelope"
)

// PermitFactsSource reads a permit's authoritative facts.
type PermitFactsSource interface {
	// GetPermitFacts returns domain.ErrPermitNotFound, domain.ErrPermitFactsNotConfigured,
	// domain.ErrJurisdictionServiceUnavailable-style outage (ErrRegisterUnavailable) or domain.ErrAuthorizationDenied.
	GetPermitFacts(ctx context.Context, permitID string) (*domain.PermitFacts, error)
}

// ErrRegisterUnavailable means the permits register could not answer: a protected action fails closed (503).
var ErrRegisterUnavailable = errors.New("permits register unavailable")

// Unconfigured is the connector when no URL is set: NOT_CONFIGURED.
type Unconfigured struct{}

// GetPermitFacts always answers domain.ErrPermitFactsNotConfigured.
func (Unconfigured) GetPermitFacts(context.Context, string) (*domain.PermitFacts, error) {
	return nil, domain.ErrPermitFactsNotConfigured
}

// HTTP reads GET /v1/permits/{id} of filing-tracker-svc.
type HTTP struct {
	baseURL string
	client  *http.Client
	log     *zap.Logger
	breaker *circuitbreaker.CircuitBreaker
}

// NewHTTP binds the reader to baseURL. An empty baseURL yields Unconfigured.
func NewHTTP(baseURL string, log *zap.Logger) PermitFactsSource {
	if baseURL == "" {
		return Unconfigured{}
	}
	return &HTTP{baseURL: baseURL, log: log, client: &http.Client{Timeout: 5 * time.Second},
		breaker: circuitbreaker.NewCircuitBreaker("filing-tracker-svc-permits", circuitbreaker.DefaultConfig())}
}

// GetPermitFacts implements PermitFactsSource.
func (c *HTTP) GetPermitFacts(ctx context.Context, permitID string) (*domain.PermitFacts, error) {
	var out *domain.PermitFacts
	err := c.breaker.Execute(ctx, func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/permits/"+url.PathEscape(permitID), nil)
		if err != nil {
			return ErrRegisterUnavailable
		}
		svcenvelope.ForwardTo(ctx, req)
		idenv.Forward(ctx, req)
		resp, err := c.client.Do(req)
		if err != nil {
			c.log.Error("filing-tracker-svc unreachable for permit facts; failing closed", zap.Error(err))
			return ErrRegisterUnavailable
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		switch resp.StatusCode {
		case http.StatusOK:
		case http.StatusNotFound:
			return domain.ErrPermitNotFound
		case http.StatusForbidden, http.StatusUnauthorized:
			return domain.ErrAuthorizationDenied
		default:
			return ErrRegisterUnavailable
		}
		var w struct {
			PermitID       string `json:"permit_id"`
			LegalEntityID  string `json:"legal_entity_id"`
			PermitType     string `json:"permit_type"`
			JurisdictionID string `json:"jurisdiction_id"`
			Status         string `json:"status"`
			ExpiresOn      string `json:"expires_on"`
			RowVersion     int    `json:"row_version"`
			ExpiryBasis    string `json:"expiry_basis"`
		}
		if err := json.Unmarshal(raw, &w); err != nil || w.PermitID == "" {
			return ErrRegisterUnavailable
		}
		out = &domain.PermitFacts{PermitID: w.PermitID, PermitVersion: w.RowVersion, LegalEntityID: w.LegalEntityID, Jurisdiction: w.JurisdictionID,
			PermitType: w.PermitType, Status: w.Status, ExpiryDate: w.ExpiresOn, ExpiryBasis: w.ExpiryBasis}
		return nil
	})
	if errors.Is(err, circuitbreaker.ErrCircuitOpen) {
		return nil, ErrRegisterUnavailable
	}
	return out, err
}
