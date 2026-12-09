// Package obligations reads, from obligation-tracking-svc, each contract's
// obligation position. It only reads: obligations are created, completed and
// escalated in that service.
package obligations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
)

// ErrUnavailable means the answer could not be had: the service was unreachable,
// refused this caller, or returned something unexpected.
var ErrUnavailable = errors.New("obligation service unavailable")

// MaxContractIDs is the most ids one call may ask about (the service's own bound).
const MaxContractIDs = 200

// Client calls obligation-tracking-svc.
type Client struct {
	baseURL string
	http    *http.Client
}

func NewClient(baseURL string) *Client {
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: 5 * time.Second}}
}

// Rollup returns the obligation position of each contract in contractIDs that
// has at least one obligation. A contract with none is absent from the map:
// absence means none recorded, not an error.
func (c *Client) Rollup(ctx context.Context, tenantID, principalID string, contractIDs []string) (map[string]domain.ObligationRollup, error) {
	out := map[string]domain.ObligationRollup{}
	if len(contractIDs) == 0 {
		return out, nil
	}
	if len(contractIDs) > MaxContractIDs {
		return nil, fmt.Errorf("%w: too many contracts in one read", ErrUnavailable)
	}
	u := fmt.Sprintf("%s/v1/obligations/rollup?source_type=CONTRACT&source_ids=%s",
		c.baseURL, url.QueryEscape(strings.Join(contractIDs, ",")))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: status %d", ErrUnavailable, resp.StatusCode)
	}
	var body struct {
		Rollup []struct {
			SourceType      string  `json:"source_type"`
			SourceID        string  `json:"source_id"`
			Total           int     `json:"total"`
			Open            int     `json:"open"`
			Overdue         int     `json:"overdue"`
			NextDueDate     *string `json:"next_due_date"`
			HighestOpenRisk *string `json:"highest_open_risk"`
		} `json:"rollup"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("%w: undecodable response", ErrUnavailable)
	}
	for _, r := range body.Rollup {
		if r.SourceType != "CONTRACT" {
			continue
		}
		risk := ""
		if r.HighestOpenRisk != nil {
			risk = *r.HighestOpenRisk
		}
		out[r.SourceID] = domain.ObligationRollup{
			Total: r.Total, Open: r.Open, Overdue: r.Overdue, NextDueDate: r.NextDueDate, HighestOpenRisk: risk,
		}
	}
	return out, nil
}
