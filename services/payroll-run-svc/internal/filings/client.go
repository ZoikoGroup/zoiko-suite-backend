// Package filings reads a payroll run's statutory filings from filing-tracker-svc,
// which owns each filing and the authority's answer. It fails closed: an
// unreachable or refusing service is an error, never "no filings".
package filings

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"zoiko.io/payroll-run-svc/internal/domain"
)

// ServicePrincipal is the identity this service reads filings as for the close
// gate. It needs FILING_REQUIREMENT_READ on the legal entity.
const ServicePrincipal = "payroll-run-svc"

var (
	ErrUnavailable = errors.New("filing-tracker-svc is unavailable")
	ErrForbidden   = errors.New("not authorized to read statutory filings for this legal entity")
)

type Client struct {
	baseURL string
	http    *http.Client
}

func NewClient(baseURL string, c *http.Client) *Client {
	if c == nil {
		c = &http.Client{Timeout: 5 * time.Second}
	}
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), http: c}
}

// ForRun lists the filings registered against a payroll run, read as
// principalID (the caller, or ServicePrincipal for the close gate). Filings in
// another legal entity are not returned by the service and are dropped here too.
func (c *Client) ForRun(ctx context.Context, tenantID, principalID, legalEntityID, payrollRunID string) ([]domain.RunFiling, error) {
	q := url.Values{}
	q.Set("legal_entity_id", legalEntityID)
	q.Set("source_type", domain.SourceTypePayrollRun)
	q.Set("source_ref", payrollRunID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/filing-tracker/requirements?"+q.Encode(), nil)
	if err != nil {
		return nil, ErrUnavailable
	}
	id := uuid.NewString()
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	req.Header.Set("X-Legal-Entity-Id", legalEntityID)
	req.Header.Set("X-Request-Id", id)
	req.Header.Set("X-Correlation-ID", id)
	req.Header.Set("X-Source-Channel", "system")
	req.Header.Set("X-Purpose-Context", "payroll.run.filings")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden:
		return nil, ErrForbidden
	default:
		return nil, ErrUnavailable
	}
	var body struct {
		Items *[]domain.RunFiling `json:"filing_requirements"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body.Items == nil {
		return nil, ErrUnavailable
	}
	out := make([]domain.RunFiling, 0, len(*body.Items))
	for _, f := range *body.Items {
		if f.LegalEntityID != legalEntityID || f.SourceRef == nil || *f.SourceRef != payrollRunID {
			continue
		}
		out = append(out, f)
	}
	return out, nil
}
