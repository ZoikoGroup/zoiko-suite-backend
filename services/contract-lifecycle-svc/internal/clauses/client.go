// Package clauses asks clause-template-svc about a clause when a contract is linked to it. It only reads, and it
// never decides anything on the answer's behalf: the answer is stored next to the link, and a service that cannot be
// reached leaves the link NOT_CHECKED instead of treating the clause as usable or unusable.
package clauses

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
)

const (
	NotChecked = "NOT_CHECKED"
	Active     = "ACTIVE"
	NotActive  = "NOT_ACTIVE"
	NotFound   = "NOT_FOUND"
)

// Checker answers a clause check. A nil Checker means "not configured".
type Checker interface {
	Check(ctx context.Context, tenantID, principalID, clauseID string) domain.ClauseSnapshot
}

// Check asks c about clauseID. It never fails: any problem is NOT_CHECKED, and a nil c is NOT_CHECKED too.
func Check(ctx context.Context, c Checker, tenantID, principalID, clauseID string) domain.ClauseSnapshot {
	if c == nil || strings.TrimSpace(clauseID) == "" {
		return domain.ClauseSnapshot{Check: NotChecked}
	}
	return c.Check(ctx, tenantID, principalID, clauseID)
}

// Client calls clause-template-svc.
type Client struct {
	baseURL string
	http    *http.Client
}

// NewClient returns nil when baseURL is empty, so an unset URL means NOT_CHECKED rather than a guess.
func NewClient(baseURL string) *Client {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil
	}
	return &Client{baseURL: baseURL, http: &http.Client{Timeout: 5 * time.Second}}
}

// Check reads one clause (GET /v1/clauses/{id}). Only that service's own "clause not found" counts as NOT_FOUND.
func (c *Client) Check(ctx context.Context, tenantID, principalID, clauseID string) domain.ClauseSnapshot {
	unknown := domain.ClauseSnapshot{Check: NotChecked}
	if c == nil {
		return unknown
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/clauses/"+url.PathEscape(clauseID), nil)
	if err != nil {
		return unknown
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	resp, err := c.http.Do(req)
	if err != nil {
		return unknown
	}
	defer resp.Body.Close()
	var body struct {
		Status  string `json:"status"`
		Version int    `json:"version"`
		Body    string `json:"body"`
		Error   string `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	switch resp.StatusCode {
	case http.StatusOK:
		if body.Status == "" {
			return unknown
		}
		sum := sha256.Sum256([]byte(body.Body))
		h, v, st := hex.EncodeToString(sum[:]), body.Version, body.Status
		out := domain.ClauseSnapshot{Check: NotActive, Version: &v, Status: &st, TextHash: &h}
		if body.Status == "ACTIVE" {
			out.Check = Active
		}
		out.Risk, out.RiskReason = c.risk(ctx, tenantID, principalID, clauseID)
		return out
	case http.StatusNotFound:
		if body.Error == "clause not found" {
			return domain.ClauseSnapshot{Check: NotFound}
		}
	}
	return unknown
}

// risk reads the clause's risk_classification (GET /v1/clauses/{id}/evidence, clause.risk_classification). It is
// copied read-only and only when the service states a valid level; otherwise the reason it is not known is returned.
func (c *Client) risk(ctx context.Context, tenantID, principalID, clauseID string) (*string, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/clauses/"+url.PathEscape(clauseID)+"/evidence", nil)
	if err != nil {
		return nil, "risk classification could not be requested from clause-template-svc"
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "clause-template-svc did not answer the risk classification request"
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "clause-template-svc did not give the risk classification (status " + http.StatusText(resp.StatusCode) + ")"
	}
	var body struct {
		Clause struct {
			Risk *string `json:"risk_classification"`
		} `json:"clause"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, "clause-template-svc gave an unreadable risk classification"
	}
	if body.Clause.Risk == nil {
		return nil, "the clause has no risk classification"
	}
	switch *body.Clause.Risk {
	case "LOW", "MEDIUM", "HIGH", "CRITICAL":
		v := *body.Clause.Risk
		return &v, ""
	}
	return nil, "the clause's risk classification is not a recognised level"
}
