// Package fxrates reads approved exchange rates from tenant-entity-registry-svc (REF-03), which
// owns them. It fails closed: a missing approved rate, a refusal and an outage are three
// different errors, and none of them is ever answered with a guessed rate.
package fxrates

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

var (
	ErrRateMissing = errors.New("no approved exchange rate for that pair, type and date")
	ErrForbidden   = errors.New("the rate registry refused this caller")
	ErrUnavailable = errors.New("the rate registry is unavailable")
)

// Query is one rate question.
type Query struct {
	Base, Quote string
	RateType    string
	MarketDate  string // YYYY-MM-DD
	SetName     string
	Via         string
}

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

// Explain asks for the rate base/quote with its derivation: direct, inverse or cross, with the
// approved observations behind it. It is read on behalf of the caller: the Authorization header
// (the caller's identity envelope, when there is one) is forwarded as received.
func (c *Client) Explain(ctx context.Context, tenantID, principalID, legalEntityID, authorization string, q Query) (*domain.FXRate, error) {
	v := url.Values{}
	v.Set("base", q.Base)
	v.Set("quote", q.Quote)
	v.Set("rate_type", q.RateType)
	v.Set("market_date", q.MarketDate)
	if q.SetName != "" {
		v.Set("set_name", q.SetName)
	}
	if q.Via != "" {
		v.Set("via", q.Via)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/fx/rates:explain?"+v.Encode(), nil)
	if err != nil {
		return nil, ErrUnavailable
	}
	id := uuid.NewString()
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	if legalEntityID != "" {
		req.Header.Set("X-Legal-Entity-Id", legalEntityID)
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	req.Header.Set("X-Request-Id", id)
	req.Header.Set("X-Correlation-ID", id)
	req.Header.Set("X-Source-Channel", "system")
	req.Header.Set("X-Purpose-Context", "payroll.run.reporting-translation")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		// Only the registry's own typed code means "no approved rate"; any other 404 is not an answer.
		var p struct {
			Code string `json:"code"`
		}
		if json.NewDecoder(resp.Body).Decode(&p) == nil && (p.Code == "FX_RATE_MISSING" || p.Code == "CONVERSION_MISSING") {
			return nil, ErrRateMissing
		}
		return nil, ErrUnavailable
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, ErrForbidden
	default:
		return nil, ErrUnavailable
	}
	var rate domain.FXRate
	if err := json.NewDecoder(resp.Body).Decode(&rate); err != nil {
		return nil, ErrUnavailable
	}
	// An answer for another pair, type or date (no fallback to an earlier one) is not an answer to this question.
	if rate.Rate == "" || rate.BaseCurrency != q.Base || rate.QuoteCurrency != q.Quote || rate.RateType != q.RateType || len(rate.Components) == 0 || !strings.HasPrefix(rate.MarketDate, q.MarketDate) {
		return nil, ErrUnavailable
	}
	return &rate, nil
}
