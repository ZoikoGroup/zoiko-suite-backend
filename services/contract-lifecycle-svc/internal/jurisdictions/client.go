// Package jurisdictions asks jurisdiction-rules-svc whether a jurisdiction code is one it knows. It only reads, and it
// never decides anything on the answer's behalf: the answer is recorded next to the code, and a service that cannot
// be reached leaves the code NOT_CHECKED instead of being taken as valid or as invalid.
package jurisdictions

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// What a code check can say. These are the only values stored next to a jurisdiction code.
const (
	// NotChecked: the service was not asked, was not configured, or did not give a usable answer.
	NotChecked = "NOT_CHECKED"
	// NotApplicable: the value is the entity-wide wildcard "*", which is not a jurisdiction code.
	NotApplicable = "NOT_APPLICABLE"
	// Verified: jurisdiction-rules-svc resolved the code to a current jurisdiction.
	Verified = "VERIFIED"
	// Unknown: the service answered and nothing is known by that code. It is recorded, not rejected: the registry
	// may simply not hold the jurisdiction yet, and the user may know better.
	Unknown = "UNKNOWN_TO_RULES_SERVICE"
	// Retired: the code resolves to a jurisdiction that has since been retired.
	Retired = "RETIRED"
	// Ambiguous: more than one jurisdiction answers to the code, so the service would not pick one.
	Ambiguous = "AMBIGUOUS"
)

// Wildcard is the entity-wide profile value; it is never sent to the service.
const Wildcard = "*"

// Checker answers a code check. A nil Checker means "not configured".
type Checker interface {
	Check(ctx context.Context, tenantID, principalID, code string) string
}

// Check asks c about code. It never fails: any problem is NOT_CHECKED, and a nil c is NOT_CHECKED too.
func Check(ctx context.Context, c Checker, tenantID, principalID, code string) string {
	code = strings.TrimSpace(code)
	if code == Wildcard {
		return NotApplicable
	}
	if c == nil || code == "" {
		return NotChecked
	}
	return c.Check(ctx, tenantID, principalID, code)
}

// Client calls jurisdiction-rules-svc.
type Client struct {
	baseURL string
	http    *http.Client
}

// NewClient returns nil when baseURL is empty, so an unset URL means NOT_CHECKED everywhere rather than a guess.
func NewClient(baseURL string) *Client {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil
	}
	return &Client{baseURL: baseURL, http: &http.Client{Timeout: 5 * time.Second}}
}

// Check resolves code as a jurisdiction's own code (GET /v1/jurisdiction-resolutions?code=).
func (c *Client) Check(ctx context.Context, tenantID, principalID, code string) string {
	if c == nil {
		return NotChecked
	}
	u := c.baseURL + "/v1/jurisdiction-resolutions?code=" + url.QueryEscape(code)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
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
		Code string `json:"code"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	switch resp.StatusCode {
	case http.StatusOK:
		return Verified
	case http.StatusNotFound:
		// Only the service's own "nothing is known by that code" answers count; any other 404 (a wrong route, a
		// gateway) says nothing about the code.
		if body.Code == "unknown_jurisdiction_code" || body.Code == "code_not_mapped_at" {
			return Unknown
		}
	case http.StatusGone:
		if body.Code == "jurisdiction_retired" {
			return Retired
		}
	case http.StatusConflict:
		if body.Code == "ambiguous_jurisdiction_code" {
			return Ambiguous
		}
	}
	return NotChecked
}

// Prober tells whether the rules dependency can answer at all, which a Checker's NOT_CHECKED cannot (it folds
// "unreachable" and "no usable answer" together).
type Prober interface {
	// Reachable is false only when jurisdiction-rules-svc did not respond or answered 5xx.
	Reachable(ctx context.Context, tenantID, principalID, code string) bool
}

// Reachable resolves code and reports whether the service answered (any non-5xx response is "reachable", whatever it
// said about the code). A nil Client is not configured, which is not a failing dependency: it reports true.
func (c *Client) Reachable(ctx context.Context, tenantID, principalID, code string) bool {
	if c == nil {
		return true
	}
	u := c.baseURL + "/v1/jurisdiction-resolutions?code=" + url.QueryEscape(code)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	resp, err := c.http.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode < 500
}
