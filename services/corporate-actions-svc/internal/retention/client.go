// Package retention asks retention-registry-svc whether an active legal hold covers a class of record for a legal
// entity. An answer that cannot be had is "cannot answer", never "no hold".
package retention

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var (
	// ErrNotConfigured: no retention registry base URL is set.
	ErrNotConfigured = errors.New("retention-registry-svc is not configured")
	// ErrUnavailable: the registry did not answer, or answered with something that is not its contract.
	ErrUnavailable = errors.New("retention-registry-svc unavailable")
	// ErrRefused: the registry answered 4xx. It resolves holds by tenant uuid and needs a principal; this is not
	// "no hold" and not "unreachable".
	ErrRefused = errors.New("retention-registry-svc refused the question")
)

// Caller is the request the lookup is made for; the registry resolves the verified tenant and audits the caller.
type Caller struct {
	TenantID      string
	PrincipalID   string
	CorrelationID string
}

// Hold is the part of a matched hold worth carrying on a record's history.
type Hold struct {
	ID        string `json:"legal_hold_id"`
	Authority string `json:"authority"`
	Status    string `json:"hold_status"`
	Title     string `json:"title,omitempty"`
}

// Resolution is the registry's finding: whether a hold blocks, and which.
type Resolution struct {
	Blocked bool  `json:"blocked"`
	Hold    *Hold `json:"matched_hold,omitempty"`
}

// Client calls retention-registry-svc. A zero base URL means it is not configured.
type Client struct {
	baseURL string
	client  *http.Client
}

// NewClient returns a client for baseURL; an empty baseURL yields a client whose every call is ErrNotConfigured.
func NewClient(baseURL string) *Client {
	return &Client{baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"), client: &http.Client{Timeout: 5 * time.Second}}
}

// Configured reports whether a base URL is set.
func (c *Client) Configured() bool { return c != nil && c.baseURL != "" }

// Resolve calls GET /v1/retention/resolve?record_class=&entity_ref=. A hold with no record class or entity scope
// matches every query, so a tenant-wide hold blocks too; a hold scoped to another class or entity does not.
func (c *Client) Resolve(ctx context.Context, caller Caller, recordClass, entityRef string) (*Resolution, error) {
	if !c.Configured() {
		return nil, ErrNotConfigured
	}
	q := url.Values{"record_class": {recordClass}}
	if entityRef != "" {
		q.Set("entity_ref", entityRef)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/retention/resolve?"+q.Encode(), nil)
	if err != nil {
		return nil, ErrUnavailable
	}
	req.Header.Set("X-Tenant-Id", caller.TenantID)
	req.Header.Set("X-Principal-Id", caller.PrincipalID)
	if caller.CorrelationID != "" {
		req.Header.Set("X-Correlation-ID", caller.CorrelationID)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return nil, ErrRefused
	default:
		return nil, ErrUnavailable
	}
	var out Resolution
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, ErrUnavailable
	}
	if out.Blocked && out.Hold == nil {
		return nil, ErrUnavailable // a block that names no hold is not an answer to trust or to ignore
	}
	return &out, nil
}
