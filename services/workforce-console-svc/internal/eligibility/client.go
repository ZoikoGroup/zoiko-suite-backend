// Package eligibility reads workforce-compliance-svc to answer one question for
// the register: does this worker have an open work-eligibility alert? It backs
// the mandatory "identity and eligibility" onboarding prerequisite (spec AT-10,
// owner decision D04). It reads only, and returns a count: no alert, category,
// message or name leaves this package.
package eligibility

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

// workEligibility is the category rule the console also uses to decide which
// alerts concern the right to work. It is repeated here because the guard must
// not depend on the browser: the server is the authority.
var workEligibility = regexp.MustCompile(`(?i)WORK_AUTH|VISA|RIGHT_TO_WORK|I9|ELIGIB`)

type Client struct {
	base      string
	principal string
	http      *http.Client
}

// New builds a client. principal is the service identity the read is made as.
func New(baseURL, principal string, c *http.Client) *Client {
	if c == nil {
		c = &http.Client{Timeout: 5 * time.Second}
	}
	return &Client{base: strings.TrimRight(baseURL, "/"), principal: principal, http: c}
}

// Caller identifies whose action the check is for.
type Caller struct {
	TenantID, LegalEntityID, CorrelationID string
}

type alert struct {
	EmployeeID string `json:"employee_id"`
	Category   string `json:"category"`
	IsResolved bool   `json:"is_resolved"`
}

// OpenEligibilityAlerts counts the worker's unresolved work-eligibility alerts.
// An error means the answer is UNKNOWN: it must never be read as "none".
func (c *Client) OpenEligibilityAlerts(ctx context.Context, caller Caller, employeeID string) (int, error) {
	if c.base == "" {
		return 0, fmt.Errorf("eligibility: compliance service is not configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.base+"/v1/compliance/alerts?legal_entity_id="+caller.LegalEntityID, nil)
	if err != nil {
		return 0, err
	}
	cid := caller.CorrelationID
	if cid == "" {
		cid = uuid.NewString()
	}
	req.Header.Set("X-Tenant-Id", caller.TenantID)
	req.Header.Set("X-Principal-Id", c.principal)
	req.Header.Set("X-Legal-Entity-Id", caller.LegalEntityID)
	req.Header.Set("X-Correlation-ID", cid)
	req.Header.Set("X-Request-Id", uuid.NewString())
	req.Header.Set("X-Source-Channel", "system")
	req.Header.Set("X-Purpose-Context", "workforce.onboarding.prerequisite")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("eligibility: compliance service answered %d", resp.StatusCode)
	}
	var alerts []alert
	if err := json.Unmarshal(body, &alerts); err != nil {
		return 0, fmt.Errorf("eligibility: unreadable answer: %w", err)
	}
	n := 0
	for _, a := range alerts {
		if a.EmployeeID == employeeID && !a.IsResolved && workEligibility.MatchString(a.Category) {
			n++
		}
	}
	return n, nil
}
