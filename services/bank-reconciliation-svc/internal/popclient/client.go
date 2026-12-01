// Package popclient reads a control population
// (docs/architecture/control-population-contract.md) and enforces every rule a
// caller of that contract must honour: a watermark is required and identical
// on every page; declared_totals are required, identical on every page, and
// tie to the records received (count and exact per-currency totals); the
// cursor advances; the record cap holds; every amount is an exact decimal.
// Anything else fails closed. Domain checks (which account, which date) stay
// with the caller (internal/bookpop for the BOOK side, internal/bankpop for
// the BANK side), which also supplies its own error kinds.
package popclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

const (
	pageSize       = 5000   // the largest page the platform's sources serve
	maxRecords     = 200000 // the contract's hard cap
	maxPages       = maxRecords/pageSize + 2
	maxResponseLen = 64 << 20
)

// Errors are the caller's error kinds for the three ways a read fails.
type Errors struct {
	Unavailable  error // unreachable, or a non-200/403 answer
	Inconsistent error // an answer that can't be trusted as the whole population
	Forbidden    error // the source refused the principal (403)
}

// Headers identify the caller to the source.
type Headers struct {
	TenantID, PrincipalID, LegalEntityID, CorrelationID string
}

// Record is one contract record, its amount already parsed exactly.
type Record struct {
	RecordID   string
	Reference  string
	Amount     exact.Decimal
	Currency   string
	Date       string
	Attributes map[string]string
}

// Result is a whole population: its records, its watermark and the exact
// query it was read with.
type Result struct {
	Records   []Record
	Watermark string
	Query     string
}

// Client reads populations from one source service.
type Client struct {
	service string
	baseURL string
	http    *http.Client
	errs    Errors
}

// New reads from the service named service (used in Result.Query) at baseURL.
func New(service, baseURL string, errs Errors) *Client {
	return &Client{service: service, baseURL: baseURL, http: &http.Client{Timeout: 15 * time.Second}, errs: errs}
}

type wireRecord struct {
	RecordID   string            `json:"record_id"`
	Reference  string            `json:"reference"`
	Amount     string            `json:"amount"`
	Currency   string            `json:"currency"`
	Date       string            `json:"date"`
	Attributes map[string]string `json:"attributes"`
}

type wireTotals struct {
	RowCount int               `json:"row_count"`
	Totals   map[string]string `json:"totals"`
}

type wirePage struct {
	Records        []wireRecord `json:"records"`
	NextCursor     string       `json:"next_cursor"`
	Watermark      string       `json:"watermark"`
	DeclaredTotals *wireTotals  `json:"declared_totals"`
}

// Fetch reads every page of population with params and proves it complete.
func (c *Client) Fetch(ctx context.Context, population string, params url.Values, h Headers) (*Result, error) {
	out := &Result{Query: c.service + "/v1/control-populations/" + population + "?" + params.Encode()}
	var declared *wireTotals
	cursor := ""
	for page := 0; ; page++ {
		if page > maxPages {
			return nil, fmt.Errorf("%w: more than %d pages", c.errs.Inconsistent, maxPages)
		}
		p, err := c.page(ctx, population, params, h, cursor)
		if err != nil {
			return nil, err
		}
		if p.Watermark == "" {
			return nil, fmt.Errorf("%w: no watermark, so the population can't be reproduced", c.errs.Inconsistent)
		}
		if p.DeclaredTotals == nil {
			return nil, fmt.Errorf("%w: no declared_totals, so a short transfer can't be detected", c.errs.Inconsistent)
		}
		if page == 0 {
			out.Watermark, declared = p.Watermark, p.DeclaredTotals
		} else {
			if p.Watermark != out.Watermark {
				return nil, fmt.Errorf("%w: watermark changed mid-read (%s -> %s)", c.errs.Inconsistent, out.Watermark, p.Watermark)
			}
			if !sameTotals(declared, p.DeclaredTotals) {
				return nil, fmt.Errorf("%w: declared_totals changed mid-read", c.errs.Inconsistent)
			}
		}
		for _, r := range p.Records {
			if r.RecordID == "" {
				return nil, fmt.Errorf("%w: a record has no record_id", c.errs.Inconsistent)
			}
			amount, err := exact.Parse(r.Amount)
			if err != nil || r.Amount == "" {
				return nil, fmt.Errorf("%w: record %q has an amount that isn't an exact decimal", c.errs.Inconsistent, r.RecordID)
			}
			if r.Currency == "" {
				return nil, fmt.Errorf("%w: record %q has no currency", c.errs.Inconsistent, r.RecordID)
			}
			attrs := r.Attributes
			if attrs == nil {
				attrs = map[string]string{}
			}
			out.Records = append(out.Records, Record{RecordID: r.RecordID, Reference: r.Reference, Amount: amount,
				Currency: r.Currency, Date: r.Date, Attributes: attrs})
		}
		if len(out.Records) > maxRecords {
			return nil, fmt.Errorf("%w: more than %d records", c.errs.Inconsistent, maxRecords)
		}
		if p.NextCursor == "" {
			break
		}
		if p.NextCursor == cursor {
			return nil, fmt.Errorf("%w: cursor did not advance", c.errs.Inconsistent)
		}
		cursor = p.NextCursor
	}
	if err := tieOut(out.Records, declared, c.errs.Inconsistent); err != nil {
		return nil, err
	}
	return out, nil
}

// tieOut checks the source's own control totals against what was received, so
// a truncated or altered transfer can't pass as the whole population.
func tieOut(recs []Record, d *wireTotals, inconsistent error) error {
	if d.RowCount != len(recs) {
		return fmt.Errorf("%w: declared %d rows, received %d", inconsistent, d.RowCount, len(recs))
	}
	got := map[string]*big.Rat{}
	for _, r := range recs {
		if got[r.Currency] == nil {
			got[r.Currency] = new(big.Rat)
		}
		got[r.Currency].Add(got[r.Currency], r.Amount.Rat())
	}
	for cur, sum := range got {
		want, ok := ratOf(d.Totals[cur])
		if !ok || want.Cmp(sum) != 0 {
			return fmt.Errorf("%w: %s total received is %s, declared %q", inconsistent, cur, sum.FloatString(12), d.Totals[cur])
		}
	}
	for cur, v := range d.Totals {
		if got[cur] != nil {
			continue
		}
		if r, ok := ratOf(v); !ok || r.Sign() != 0 {
			return fmt.Errorf("%w: declared a %s total of %q with no records", inconsistent, cur, v)
		}
	}
	return nil
}

func sameTotals(a, b *wireTotals) bool {
	if a.RowCount != b.RowCount || len(a.Totals) != len(b.Totals) {
		return false
	}
	for c, v := range a.Totals {
		x, ok1 := ratOf(v)
		y, ok2 := ratOf(b.Totals[c])
		if !ok1 || !ok2 || x.Cmp(y) != 0 {
			return false
		}
	}
	return true
}

func ratOf(s string) (*big.Rat, bool) {
	d, err := exact.Parse(s)
	if err != nil || s == "" {
		return nil, false
	}
	return d.Rat(), true
}

func (c *Client) page(ctx context.Context, population string, params url.Values, h Headers, cursor string) (*wirePage, error) {
	v := url.Values{}
	for k, vs := range params {
		v[k] = vs
	}
	v.Set("limit", strconv.Itoa(pageSize))
	if cursor != "" {
		v.Set("cursor", cursor)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/control-populations/"+population+"?"+v.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", c.errs.Unavailable, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Tenant-Id", h.TenantID)
	req.Header.Set("X-Principal-Id", h.PrincipalID)
	req.Header.Set("X-Legal-Entity-Id", h.LegalEntityID)
	if h.CorrelationID != "" {
		req.Header.Set("X-Correlation-ID", h.CorrelationID)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", c.errs.Unavailable, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("%w", c.errs.Forbidden)
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("%w: HTTP %d: %s", c.errs.Unavailable, resp.StatusCode, body)
	}
	var p wirePage
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseLen)).Decode(&p); err != nil {
		return nil, fmt.Errorf("%w: unreadable page: %v", c.errs.Inconsistent, err)
	}
	return &p, nil
}
