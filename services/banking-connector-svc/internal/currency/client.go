// Package currency reads a currency's ISO 4217 minor units from
// currency-registry-svc (REF-02) for BNK-03 statement validation (BR-01b).
//
// It mirrors general-ledger-svc's client (same route, same as_of semantics,
// same short cache) with one difference that statement validation needs: it
// tells "the registry says this currency has no minor unit on that date" (the
// data is wrong: quarantine the statement) apart from "the registry could not
// be asked" (retry: never quarantine a good statement because of an outage).
package currency

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sync"
	"time"

	"zoiko.io/banking-connector-svc/internal/domain"
)

var iso4217 = regexp.MustCompile(`^[A-Z]{3}$`)

// Resolver gives the CurrencyRule for a currency on a date.
type Resolver interface {
	Rule(ctx context.Context, code string, asOf time.Time) (domain.CurrencyRule, error)
}

// Client asks currency-registry-svc and caches answers briefly (successful
// ones only).
type Client struct {
	base string
	http *http.Client
	ttl  time.Duration
	mu   sync.Mutex
	c    map[string]cached
}

type cached struct {
	rule  domain.CurrencyRule
	until time.Time
}

var _ Resolver = (*Client)(nil)

// New reads from the registry at base (no trailing slash).
func New(base string) *Client {
	return &Client{base: base, http: &http.Client{Timeout: 2 * time.Second}, ttl: 5 * time.Minute, c: map[string]cached{}}
}

// Rule returns the currency's minor units in force at asOf. Known is false
// (and err nil) when the code is not an ISO 4217 code, the registry doesn't
// know it (404), or it has no minor unit in force at asOf. Any other failure
// is domain.ErrCurrencyRegistryUnavailable.
func (c *Client) Rule(ctx context.Context, code string, asOf time.Time) (domain.CurrencyRule, error) {
	unknown := domain.CurrencyRule{Code: code}
	if !iso4217.MatchString(code) {
		return unknown, nil
	}
	key := code + "|" + asOf.UTC().Format("2006-01-02")
	c.mu.Lock()
	if e, ok := c.c[key]; ok && time.Now().Before(e.until) {
		c.mu.Unlock()
		return e.rule, nil
	}
	c.mu.Unlock()

	unavailable := func(format string, a ...any) (domain.CurrencyRule, error) {
		return domain.CurrencyRule{}, fmt.Errorf("%w: "+format, append([]any{domain.ErrCurrencyRegistryUnavailable}, a...)...)
	}
	u := fmt.Sprintf("%s/v1/currencies/%s?as_of=%s", c.base, url.PathEscape(code), url.QueryEscape(asOf.UTC().Format(time.RFC3339)))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return unavailable("%v", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return unavailable("%v", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return c.remember(key, unknown), nil
	default:
		return unavailable("registry answered %d for %s", resp.StatusCode, code)
	}
	var body struct {
		MinorUnit *struct {
			MinorUnit *int `json:"minor_unit"`
		} `json:"minor_unit"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return unavailable("unreadable answer for %s: %v", code, err)
	}
	if body.MinorUnit == nil || body.MinorUnit.MinorUnit == nil {
		// The currency exists but nothing is in force at asOf (before its
		// first minor-unit version): the statement can't be in it.
		return c.remember(key, unknown), nil
	}
	units := *body.MinorUnit.MinorUnit
	if units < 0 || units > 6 {
		// The registry's own shape is 0..6; anything else is a registry fault.
		return unavailable("minor unit %d for %s is out of range", units, code)
	}
	return c.remember(key, domain.CurrencyRule{Code: code, MinorUnits: units, Known: true}), nil
}

func (c *Client) remember(key string, r domain.CurrencyRule) domain.CurrencyRule {
	c.mu.Lock()
	c.c[key] = cached{rule: r, until: time.Now().Add(c.ttl)}
	c.mu.Unlock()
	return r
}
