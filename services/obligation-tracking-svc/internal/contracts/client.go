// Package contracts asks contract-lifecycle-svc whether a source contract has been executed. It only reads. A service
// that is not configured or cannot be reached yields NOT_CHECKED, which never blocks a write; only that service's own
// answer that the contract exists and has no execution date refuses the activation.
package contracts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	NotChecked  = "NOT_CHECKED"
	Executed    = "EXECUTED"
	NotExecuted = "NOT_EXECUTED"
	NotFound    = "NOT_FOUND"
)

type Checker interface {
	Check(ctx context.Context, tenantID, principalID, contractID string) string
}

// Check never fails; a nil checker is NOT_CHECKED.
func Check(ctx context.Context, c Checker, tenantID, principalID, contractID string) string {
	if c == nil || strings.TrimSpace(contractID) == "" {
		return NotChecked
	}
	return c.Check(ctx, tenantID, principalID, contractID)
}

type Client struct {
	baseURL string
	http    *http.Client
}

// NewClient returns nil when baseURL is empty, so an unset URL means NOT_CHECKED.
func NewClient(baseURL string) *Client {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil
	}
	return &Client{baseURL: baseURL, http: &http.Client{Timeout: 5 * time.Second}}
}

func (c *Client) Check(ctx context.Context, tenantID, principalID, contractID string) string {
	if c == nil {
		return NotChecked
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/contracts/"+url.PathEscape(contractID), nil)
	if err != nil {
		return NotChecked
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	resp, err := c.http.Do(req)
	if err != nil {
		return NotChecked
	}
	defer resp.Body.Close()
	var body struct {
		ContractID string  `json:"contract_id"`
		ExecutedAt *string `json:"executed_at"`
		Error      string  `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	switch resp.StatusCode {
	case http.StatusOK:
		if body.ContractID == "" {
			return NotChecked
		}
		if body.ExecutedAt != nil && *body.ExecutedAt != "" {
			return Executed
		}
		return NotExecuted
	case http.StatusNotFound:
		return NotFound
	}
	return NotChecked
}
