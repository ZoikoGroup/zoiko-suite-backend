// Package accountregistry asks BNK-01 (treasury-svc), the owner of bank-account
// identity and ownership (Banking spec authority table), which legal entity a
// bank account belongs to (BR-11a). bank-reconciliation-svc never decides that
// itself: it verifies an account's entity here before first use and records
// the answer in bank_account_scopes (migration 000021).
//
// The read is made as the human caller (X-Principal-Id forwarded), so they
// need TREASURY_POSITIONS_VIEW on the account's entity. Every failure is
// explicit and the caller fails closed: an unknown account, a refusal and an
// outage are three different errors, never "no answer means allowed".
package accountregistry

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// Account is what BNK-01 says about one bank account.
type Account struct {
	BankAccountID string `json:"bank_account_id"`
	TenantID      string `json:"tenant_id"`
	LegalEntityID string `json:"legal_entity_id"`
	AccountStatus string `json:"account_status"`
}

// Registry resolves a bank account's owner.
type Registry interface {
	GetBankAccount(ctx context.Context, tenantID, principalID, bankAccountID, correlationID string) (*Account, error)
}

// HTTPRegistry reads treasury-svc's GET /v1/treasury/accounts/{id}.
type HTTPRegistry struct {
	baseURL string
	http    *http.Client
}

// NewHTTPRegistry reads from treasury-svc at baseURL (no trailing slash).
func NewHTTPRegistry(baseURL string) *HTTPRegistry {
	return &HTTPRegistry{baseURL: baseURL, http: &http.Client{Timeout: 5 * time.Second}}
}

// GetBankAccount returns the account, or ErrBankAccountUnknown (404),
// ErrAccountRegistryForbidden (403) or ErrAccountRegistryUnavailable
// (anything else, including an answer about a different account or tenant).
func (r *HTTPRegistry) GetBankAccount(ctx context.Context, tenantID, principalID, bankAccountID, correlationID string) (*Account, error) {
	if tenantID == "" || principalID == "" || bankAccountID == "" {
		return nil, fmt.Errorf("%w: tenant, principal and bank account are required", domain.ErrAccountRegistryUnavailable)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.baseURL+"/v1/treasury/accounts/"+url.PathEscape(bankAccountID), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrAccountRegistryUnavailable, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	if correlationID != "" {
		req.Header.Set("X-Correlation-ID", correlationID)
	}
	resp, err := r.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrAccountRegistryUnavailable, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, domain.ErrBankAccountUnknown
	case http.StatusForbidden:
		return nil, domain.ErrAccountRegistryForbidden
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("%w: HTTP %d: %s", domain.ErrAccountRegistryUnavailable, resp.StatusCode, body)
	}
	var a Account
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&a); err != nil {
		return nil, fmt.Errorf("%w: unreadable answer: %v", domain.ErrAccountRegistryUnavailable, err)
	}
	// Trust the answer only if it is about what we asked: an answer for a
	// different account or tenant, or with no entity, binds nothing.
	if !strings.EqualFold(a.BankAccountID, bankAccountID) || a.LegalEntityID == "" ||
		(a.TenantID != "" && !strings.EqualFold(a.TenantID, tenantID)) {
		return nil, fmt.Errorf("%w: answer does not describe account %s in this tenant", domain.ErrAccountRegistryUnavailable, bankAccountID)
	}
	return &a, nil
}
