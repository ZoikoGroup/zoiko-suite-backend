// banking-connector-svc's execution-date eligibility check (tracker TR-15b4b; CTO directive ZS-FIN-CTO-003 Q4; banking
// SPEC_DEVIATIONS B19, treasury B54). treasury-svc asks it as itself, an internal system call, at approval and release:
// the person approving or releasing a transfer is not the one reading Banking's calendar, so they need no Banking grant.
package clients

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"zoiko.io/treasury-svc/internal/domain"
)

// RailCalendarHTTPClient reads GET /v1/banking/rail-calendars/eligibility. Every failure is
// domain.ErrRailCalendarUnavailable: no answer is never an eligible date.
type RailCalendarHTTPClient struct {
	baseURL string
	http    *http.Client
}

// NewRailCalendarHTTPClient reads banking-connector-svc at baseURL (BANKING_CONNECTOR_SERVICE_URL). GETs are retried on a
// network error or 5xx and share a circuit breaker; the whole read is bounded by 3 s.
func NewRailCalendarHTTPClient(baseURL string) *RailCalendarHTTPClient {
	return &RailCalendarHTTPClient{baseURL: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: 3 * time.Second, Transport: newRetryTransport()}}
}

// RailEligibility asks whether a payment of bankIdentifier in currencyCode may execute on executionDate (YYYY-MM-DD),
// now, by banking-connector-svc's clock.
func (c *RailCalendarHTTPClient) RailEligibility(ctx context.Context, tenantID, correlationID, bankIdentifier, currencyCode, executionDate string) (*domain.RailEligibility, error) {
	u, err := url.Parse(c.baseURL + "/v1/banking/rail-calendars/eligibility")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrRailCalendarUnavailable, err)
	}
	q := u.Query()
	q.Set("bank_identifier", bankIdentifier)
	q.Set("currency_code", currencyCode)
	q.Set("execution_date", executionDate)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrRailCalendarUnavailable, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Source-Channel", "system")
	if correlationID != "" {
		req.Header.Set("X-Correlation-ID", correlationID)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrRailCalendarUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: banking-connector-svc answered %d", domain.ErrRailCalendarUnavailable, resp.StatusCode)
	}
	var d domain.RailEligibility
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&d); err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrRailCalendarUnavailable, err)
	}
	return &d, nil
}
