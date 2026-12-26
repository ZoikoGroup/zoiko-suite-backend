// Package retention asks retention-registry-svc, the legal-hold authority (DRC-03), whether an active hold covers a
// class of record for a legal entity. HELD and NOT_HELD let a dispute withdrawal proceed (a hold preserves evidence; it is
// not a bar, directive ZS-LEG-DEC-083 B9). A lookup that cannot be answered (UNAVAILABLE) or unset configuration
// (NOT_CONFIGURED) means the withdrawal is queued for review by a different authorised person instead of completing.
// This service never stores or interprets hold state itself; an unanswered lookup is never NOT_HELD.
package retention

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Results of a hold check.
const (
	Held          = "HELD"
	NotHeld       = "NOT_HELD"
	Unavailable   = "UNAVAILABLE"
	NotConfigured = "NOT_CONFIGURED"
)

// Checker answers a hold check. It never fails: every error is UNAVAILABLE.
type Checker interface {
	Check(ctx context.Context, tenantID, principalID, correlationID, legalEntityID string) string
}

// Check treats a nil checker as NOT_CONFIGURED.
func Check(ctx context.Context, c Checker, tenantID, principalID, correlationID, legalEntityID string) string {
	if c == nil {
		return NotConfigured
	}
	return c.Check(ctx, tenantID, principalID, correlationID, legalEntityID)
}

// Client calls retention-registry-svc GET /v1/retention/resolve.
type Client struct {
	baseURL     string
	recordClass string
	http        *http.Client
}

// NewClient returns nil (NOT_CONFIGURED) unless both the registry URL and the record class to ask about are set. The
// record class of a dispute is not defined by the specification, so it is configuration and has no default.
func NewClient(baseURL, recordClass string) *Client {
	baseURL, recordClass = strings.TrimRight(strings.TrimSpace(baseURL), "/"), strings.TrimSpace(recordClass)
	if baseURL == "" || recordClass == "" {
		return nil
	}
	return &Client{baseURL: baseURL, recordClass: recordClass, http: &http.Client{Timeout: 5 * time.Second}}
}

// Check asks whether an ACTIVE hold covers the record class for the legal entity (a hold with no class or entity scope
// covers every query). Any transport failure, non-200, undecodable body or a "blocked" answer that names no hold is
// UNAVAILABLE.
func (c *Client) Check(ctx context.Context, tenantID, principalID, correlationID, legalEntityID string) string {
	if c == nil {
		return NotConfigured
	}
	q := url.Values{"record_class": {c.recordClass}}
	if legalEntityID != "" {
		q.Set("entity_ref", legalEntityID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/retention/resolve?"+q.Encode(), nil)
	if err != nil {
		return Unavailable
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	if legalEntityID != "" {
		req.Header.Set("X-Legal-Entity-Id", legalEntityID)
	}
	if correlationID != "" {
		req.Header.Set("X-Correlation-ID", correlationID)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return Unavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Unavailable
	}
	var out struct {
		Blocked     *bool `json:"blocked"`
		MatchedHold *struct {
			ID string `json:"legal_hold_id"`
		} `json:"matched_hold"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Blocked == nil {
		return Unavailable
	}
	if *out.Blocked {
		if out.MatchedHold == nil || out.MatchedHold.ID == "" {
			return Unavailable
		}
		return Held
	}
	return NotHeld
}
