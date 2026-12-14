// Package leavesource reads one leave request's status from leave-absence-svc,
// the system of record for leave decisions (owner decision D05). The register's
// own action state is a different fact: HR can have an action OPEN for a request
// that was already decided, so escalating from the register alone would nag
// someone about a request nobody is waiting on.
package leavesource

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Status values the leave service records.
const (
	StatusSubmitted = "SUBMITTED"
	NotFound        = "NOT_FOUND"
)

type Client struct {
	base      string
	principal string
	http      *http.Client
}

func New(baseURL, principal string, c *http.Client) *Client {
	if c == nil {
		c = &http.Client{Timeout: 5 * time.Second}
	}
	return &Client{base: strings.TrimRight(baseURL, "/"), principal: principal, http: c}
}

// Status returns the request's status, NotFound when the service has none, or an
// error when it cannot be read. An error means UNKNOWN, never "decided".
func (c *Client) Status(ctx context.Context, tenantID, legalEntityID, requestID string) (string, error) {
	if c.base == "" {
		return "", fmt.Errorf("leavesource: leave service is not configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.base+"/v1/leave/requests/"+url.PathEscape(requestID), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", c.principal)
	req.Header.Set("X-Legal-Entity-Id", legalEntityID)
	req.Header.Set("X-Correlation-ID", uuid.NewString())
	req.Header.Set("X-Request-Id", uuid.NewString())
	req.Header.Set("X-Source-Channel", "system")
	req.Header.Set("X-Purpose-Context", "workforce.leave.escalation")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		var r struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(body, &r); err != nil || r.Status == "" {
			return "", fmt.Errorf("leavesource: unreadable answer")
		}
		return strings.ToUpper(r.Status), nil
	case http.StatusNotFound:
		return NotFound, nil
	default:
		return "", fmt.Errorf("leavesource: leave service answered %d", resp.StatusCode)
	}
}
