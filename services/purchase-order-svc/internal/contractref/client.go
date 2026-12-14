// Package contractref verifies, against contract-lifecycle-svc, that a
// caller-supplied contract_id names a real contract in the caller's own tenant
// and legal entity that is in force, before it is recorded on a purchase order.
//
// Same posture as internal/purchaserequest: never trust a foreign id, and fail
// closed. Any network error, timeout or unexpected answer refuses the write.
package contractref

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/purchase-order-svc/internal/domain"
	"zoiko.io/purchase-order-svc/internal/middleware"
)

// Client is the narrow interface the handler depends on.
type Client interface {
	// GetInForce returns the contract if, and only if, it exists, belongs to
	// tenantID and legalEntityID, and is EXECUTED or EFFECTIVE. principalID is
	// the caller's own identity, which contract-lifecycle-svc requires on reads.
	GetInForce(ctx context.Context, tenantID, principalID, legalEntityID, contractID string) (*Summary, error)
}

// Summary is the subset of a contract this service needs.
type Summary struct {
	ContractID    string `json:"contract_id"`
	TenantID      string `json:"tenant_id"`
	LegalEntityID string `json:"legal_entity_id"`
	Status        string `json:"status"`
}

// HTTPClient implements Client against a real contract-lifecycle-svc.
type HTTPClient struct {
	baseURL string
	http    *http.Client
	log     *zap.Logger
}

// NewHTTPClient binds a client to baseURL, e.g. "http://contract-lifecycle-svc:8119".
func NewHTTPClient(baseURL string, log *zap.Logger) *HTTPClient {
	return &HTTPClient{baseURL: baseURL, log: log, http: &http.Client{Timeout: 2 * time.Second}}
}

func (c *HTTPClient) GetInForce(ctx context.Context, tenantID, principalID, legalEntityID, contractID string) (*Summary, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/contracts/"+url.PathEscape(contractID), nil)
	if err != nil {
		return nil, domain.ErrContractServiceUnavailable
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	req.Header.Set("X-Legal-Entity-Id", legalEntityID)
	req.Header.Set("X-Request-Id", uuid.NewString())
	if cid := middleware.CorrelationIDFromContext(ctx); cid != "" {
		req.Header.Set("X-Correlation-ID", cid)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("contract-lifecycle-svc unreachable — failing closed", zap.Error(err))
		return nil, domain.ErrContractServiceUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, domain.ErrContractNotFound
	}
	if resp.StatusCode != http.StatusOK {
		c.log.Error("unexpected response from contract-lifecycle-svc — failing closed", zap.Int("status", resp.StatusCode))
		return nil, domain.ErrContractServiceUnavailable
	}
	var s Summary
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		return nil, domain.ErrContractServiceUnavailable
	}
	if s.ContractID == "" {
		return nil, domain.ErrContractNotFound
	}
	if s.TenantID != tenantID || s.LegalEntityID != legalEntityID {
		return nil, domain.ErrContractMismatch
	}
	if s.Status != "EXECUTED" && s.Status != "EFFECTIVE" {
		return nil, domain.ErrContractNotInForce
	}
	return &s, nil
}
