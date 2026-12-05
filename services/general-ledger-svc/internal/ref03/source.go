package ref03

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"zoiko.io/general-ledger-svc/internal/kernel"
)

// FX cutover step 3d: FX_RATE_SOURCE_MODE=registry. Every kernel conversion takes its rate from REF-03
// (tenant-entity-registry-svc) and nothing else: GL's own rate store is no longer read. A rate REF-03 cannot give is
// a refused conversion, never a fallback to GL's table (REF-03: "missing approved rate blocks authoritative
// calculation ... no silent fallback").

// ErrMissing is REF-03's 404 FX_RATE_MISSING: no approved rate in the window.
var ErrMissing = errors.New("no approved REF-03 rate")

// Latest is one approved REF-03 rate.
type Latest struct {
	Rate          *big.Rat
	MarketDate    string
	ObservationID string
	SetID         string
	SetVersion    int
}

// Registry is the read GL needs from REF-03.
type Registry interface {
	// Latest is GET /v1/fx/rates:latest: the approved direct rate of the pair and type whose market date is the latest
	// on or before onOrBefore and at most maxAgeDays earlier. ErrMissing when there is none; any other error means
	// REF-03 could not be asked.
	Latest(ctx context.Context, tenant, base, quote, rateType, onOrBefore string, maxAgeDays int) (*Latest, error)
}

// Client calls tenant-entity-registry-svc. It never retries; a consecutive-failure breaker makes a dead registry
// refuse fast instead of costing every conversion the full timeout.
type Client struct {
	base string
	http *http.Client

	mu        sync.Mutex
	fails     int
	openUntil time.Time
	now       func() time.Time
}

const (
	breakerThreshold = 5
	breakerCooldown  = 10 * time.Second
	maxBody          = 64 << 10
)

// ErrCircuitOpen is returned without a request while the breaker is open.
var ErrCircuitOpen = errors.New("REF-03 circuit open after repeated failures")

// NewClient builds a client. httpClient carries GL's mTLS identity where one is provisioned; its Timeout bounds a call.
func NewClient(baseURL string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 2 * time.Second}
	}
	return &Client{base: strings.TrimRight(baseURL, "/"), http: httpClient, now: time.Now}
}

func (c *Client) Latest(ctx context.Context, tenant, base, quote, rateType, onOrBefore string, maxAgeDays int) (*Latest, error) {
	if c.breakerOpen() {
		return nil, ErrCircuitOpen
	}
	out, err := c.latest(ctx, tenant, base, quote, rateType, onOrBefore, maxAgeDays)
	c.record(err == nil || errors.Is(err, ErrMissing)) // a missing rate is a healthy answer
	return out, err
}

func (c *Client) latest(ctx context.Context, tenant, base, quote, rateType, onOrBefore string, maxAgeDays int) (*Latest, error) {
	q := url.Values{}
	q.Set("base", base)
	q.Set("quote", quote)
	q.Set("rate_type", rateType)
	q.Set("market_date", onOrBefore)
	q.Set("max_age_days", fmt.Sprint(maxAgeDays))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/v1/fx/rates:latest?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	// Rates are tenant data in REF-03; the caller is this workload, not a person.
	req.Header.Set("X-Tenant-Id", tenant)
	req.Header.Set("X-Workload-Id", "general-ledger-svc")
	req.Header.Set("X-Request-Id", uuid.NewString())
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("REF-03 unreachable: %w", err)
	}
	defer resp.Body.Close()
	var body struct {
		Rate       string `json:"rate"`
		MarketDate string `json:"market_date"`
		Code       string `json:"code"`
		Components []struct {
			ObservationID string `json:"observation_id"`
			SetID         string `json:"set_id"`
			SetVersion    int    `json:"set_version"`
		} `json:"components"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&body)
	switch {
	case resp.StatusCode == http.StatusOK:
		r, ok := new(big.Rat).SetString(body.Rate)
		if decodeErr != nil || !ok || r.Sign() <= 0 || body.MarketDate == "" || len(body.Components) != 1 || body.Components[0].ObservationID == "" {
			return nil, fmt.Errorf("REF-03 answered an unusable rate")
		}
		cp := body.Components[0]
		return &Latest{Rate: r, MarketDate: body.MarketDate, ObservationID: cp.ObservationID, SetID: cp.SetID, SetVersion: cp.SetVersion}, nil
	case resp.StatusCode == http.StatusNotFound && decodeErr == nil && body.Code == "FX_RATE_MISSING":
		return nil, ErrMissing
	default:
		code := body.Code
		if code == "" {
			code = http.StatusText(resp.StatusCode)
		}
		return nil, fmt.Errorf("REF-03 answered %d %s", resp.StatusCode, code)
	}
}

func (c *Client) breakerOpen() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fails >= breakerThreshold && c.now().Before(c.openUntil)
}

func (c *Client) record(ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ok {
		c.fails = 0
		return
	}
	c.fails++
	if c.fails >= breakerThreshold {
		c.openUntil = c.now().Add(breakerCooldown)
	}
}

// Source implements kernel.FXSource over REF-03 for one tenant. It answers the same question the kernel's own
// resolver does, the same way: the policy names the rate type and the age limit; the direct pair is preferred, the
// opposite pair inverted only when there is no direct rate; the result is rounded to 12 decimals.
type Source struct {
	Registry Registry
	Tenant   string
}

// RateRef is how a posting records the REF-03 rate it used (journal_lines.rate_ref): the observation and the
// version of the rate set it was approved in, so the conversion can be reproduced after any later correction.
func RateRef(l *Latest, inverse bool) string {
	ref := fmt.Sprintf("ref03:%s@%s.v%d", l.ObservationID, l.SetID, l.SetVersion)
	if inverse {
		ref += ":inverse"
	}
	return ref
}

func (s Source) Basis(ctx context.Context, policyID, from, to string, asOf time.Time) (*kernel.FXBasis, error) {
	pol, ok := kernel.FXPolicyByID(policyID)
	if !ok {
		return nil, kernel.NewException(kernel.FamFX, "POLICY_UNKNOWN", "exchange-rate policy %q does not exist", policyID)
	}
	m, ok := RateType(pol.RateType)
	if !ok {
		return nil, kernel.NewException(kernel.FamFX, "POLICY_UNKNOWN", "exchange-rate policy %q uses rate type %s, which has no REF-03 mapping", pol.ID, pol.RateType)
	}
	day := asOf.UTC().Format("2006-01-02")
	l, err := s.Registry.Latest(ctx, s.Tenant, from, to, m.RegistryType, day, pol.MaxAgeDays)
	inverse := false
	if errors.Is(err, ErrMissing) {
		l, err = s.Registry.Latest(ctx, s.Tenant, to, from, m.RegistryType, day, pol.MaxAgeDays)
		inverse = true
	}
	if errors.Is(err, ErrMissing) {
		return nil, kernel.NewException(kernel.FamFX, "RATE_MISSING",
			"REF-03 has no approved %s rate for %s/%s dated %s or up to %d day(s) before (policy %s)", m.RegistryType, from, to, day, pol.MaxAgeDays, pol.ID)
	}
	if err != nil {
		return nil, kernel.NewException(kernel.FamExt, "RATE_SOURCE_UNAVAILABLE", "REF-03 exchange rates could not be read: %v", err)
	}
	val := l.Rate
	if inverse {
		val = new(big.Rat).Inv(val)
	}
	s12 := val.FloatString(12)
	s12 = strings.TrimSuffix(strings.TrimRight(s12, "0"), ".")
	return &kernel.FXBasis{Rate: s12, RateType: pol.RateType, Source: "REF-03", AsOf: l.MarketDate, RateID: RateRef(l, inverse)}, nil
}
