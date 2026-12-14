// Package retention asks retention-registry-svc, which owns legal-hold semantics, to create a draft hold for a
// matter and reads a hold's live status. This service never stores a hold or its status.
package retention

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrUnavailable means the answer could not be had: unreachable, refused, or unexpected.
var ErrUnavailable = errors.New("retention registry unavailable")

// Caller is the identity a request is made on behalf of; it is forwarded so retention-registry-svc authorizes and
// audits the real actor, not this service.
type Caller struct {
	TenantID      string
	PrincipalID   string
	LegalEntityID string
	CorrelationID string
	// RequestKey makes the create idempotent: the same key yields the same hold.
	RequestKey string
}

// DraftHoldRequest is what a matter asks the registry for.
type DraftHoldRequest struct {
	MatterID         string
	Title            string
	ScopeDescription string
	Authority        string
}

type Client struct {
	baseURL string
	http    *http.Client
}

func NewClient(baseURL string) *Client {
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: 8 * time.Second}}
}

func (c *Client) headers(req *http.Request, who Caller, write bool) {
	req.Header.Set("X-Tenant-Id", who.TenantID)
	req.Header.Set("X-Principal-Id", who.PrincipalID)
	if who.LegalEntityID != "" {
		req.Header.Set("X-Legal-Entity-Id", who.LegalEntityID)
	}
	if who.CorrelationID != "" {
		req.Header.Set("X-Correlation-ID", who.CorrelationID)
	}
	if write {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Request-Id", who.RequestKey)
		req.Header.Set("X-Operation", "legal_hold.create")
		req.Header.Set("X-Source-Channel", "SERVICE")
		req.Header.Set("Idempotency-Key", who.RequestKey)
	}
}

// CreateDraftHold creates a DRAFT hold bound to the matter and returns its id. A draft protects nothing until it is
// submitted and approved in the registry by someone else.
func (c *Client) CreateDraftHold(ctx context.Context, who Caller, r DraftHoldRequest) (string, error) {
	body, _ := json.Marshal(map[string]interface{}{
		"as_draft": true, "matter_ref": r.MatterID, "entity_ref": who.LegalEntityID, "tenant_id": who.TenantID,
		"title": r.Title, "authority": r.Authority, "scope_description": r.ScopeDescription, "correlation_id": who.CorrelationID,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/legal-holds", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	c.headers(req, who, true)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: status %d", ErrUnavailable, resp.StatusCode)
	}
	var out struct {
		LegalHoldID string `json:"legal_hold_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.LegalHoldID == "" {
		return "", fmt.Errorf("%w: undecodable response", ErrUnavailable)
	}
	return out.LegalHoldID, nil
}

// HoldStatus reads a hold's live status (DRAFT, ACTIVE, RELEASED, VOIDED, ...).
func (c *Client) HoldStatus(ctx context.Context, who Caller, holdID string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/legal-holds/"+url.PathEscape(holdID), nil)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	c.headers(req, who, false)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: status %d", ErrUnavailable, resp.StatusCode)
	}
	var out struct {
		HoldStatus string `json:"hold_status"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.HoldStatus == "" {
		return "", fmt.Errorf("%w: undecodable response", ErrUnavailable)
	}
	return out.HoldStatus, nil
}
