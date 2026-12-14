// Package fxshadow is the REF-03 SHADOW exchange-rate read for general-ledger-svc (FX cutover step 3a).
//
// CONTRACT: every rate the kernel resolves is returned EXACTLY as the kernel's own rate store resolved it. After
// that, and without the caller waiting, the same question is asked of tenant-entity-registry-svc (REF-03) and the
// two answers are compared, counted and logged. The registry's answer never changes a posting. See
// SPEC_DEVIATIONS_REF03.md.
package fxshadow

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/google/uuid"
)

// RegistryOutcome classifies one registry lookup.
type RegistryOutcome string

const (
	RegFound   RegistryOutcome = "found"   // 200 with a usable rate
	RegMissing RegistryOutcome = "missing" // 404 FX_RATE_MISSING: no approved rate for that pair, type and date
	RegError   RegistryOutcome = "error"   // anything else: timeout, transport, 401/403, 5xx, bad body, breaker
)

// Lookup is one registry answer. Rate is set only for RegFound.
type Lookup struct {
	Outcome RegistryOutcome
	Rate    *big.Rat
	Code    string // registry error code or a local one (TIMEOUT, TRANSPORT, BAD_JSON, CIRCUIT_OPEN, ...)
	Skipped bool   // the breaker suppressed the call; no request was sent
}

// Registry reads REF-03 rates.
type Registry interface {
	Rate(ctx context.Context, tenantID, base, quote, rateType, marketDate string) Lookup
}

// Client calls GET /v1/fx/rates on tenant-entity-registry-svc. It never retries; a consecutive-failure breaker makes
// a dead registry cost nothing.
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
	workloadID       = "general-ledger-svc"
)

// NewClient builds a registry client. httpClient may carry GL's mTLS identity; nil uses a plain client.
func NewClient(baseURL string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	return &Client{base: baseURL, http: httpClient, now: time.Now}
}

type rateBody struct {
	Rate string `json:"rate"`
	Code string `json:"code"`
}

// Rate never panics and never returns an error: every failure is RegError. ctx carries the deadline.
func (c *Client) Rate(ctx context.Context, tenantID, base, quote, rateType, marketDate string) (out Lookup) {
	defer func() {
		if r := recover(); r != nil {
			out = Lookup{Outcome: RegError, Code: "PANIC"}
		}
	}()
	if c.breakerOpen() {
		return Lookup{Outcome: RegError, Code: "CIRCUIT_OPEN", Skipped: true}
	}
	out = c.do(ctx, tenantID, base, quote, rateType, marketDate)
	c.record(out.Outcome != RegError) // a missing rate is a healthy answer
	return out
}

func (c *Client) do(ctx context.Context, tenantID, base, quote, rateType, marketDate string) Lookup {
	u, err := url.Parse(c.base + "/v1/fx/rates")
	if err != nil {
		return Lookup{Outcome: RegError, Code: "BAD_URL"}
	}
	q := u.Query()
	q.Set("base", base)
	q.Set("quote", quote)
	q.Set("rate_type", rateType)
	q.Set("market_date", marketDate)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Lookup{Outcome: RegError, Code: "BAD_REQUEST"}
	}
	// Rates are tenant data in the registry (row-level security), so the tenant is required. The caller is this
	// workload, not a person; no principal is sent.
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Workload-Id", workloadID)
	req.Header.Set("X-Request-Id", uuid.NewString())
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		var ne interface{ Timeout() bool }
		if errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil || (errors.As(err, &ne) && ne.Timeout()) {
			return Lookup{Outcome: RegError, Code: "TIMEOUT"}
		}
		return Lookup{Outcome: RegError, Code: "TRANSPORT"}
	}
	defer resp.Body.Close()
	var body rateBody
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&body)

	switch {
	case resp.StatusCode == http.StatusOK:
		r, ok := new(big.Rat).SetString(body.Rate)
		if decodeErr != nil || !ok || r.Sign() <= 0 {
			return Lookup{Outcome: RegError, Code: "BAD_JSON"}
		}
		return Lookup{Outcome: RegFound, Rate: r}
	case resp.StatusCode == http.StatusNotFound && decodeErr == nil && body.Code == "FX_RATE_MISSING":
		return Lookup{Outcome: RegMissing, Code: body.Code}
	default:
		// Any other 404 is a misrouted call, not a missing rate.
		code := body.Code
		if decodeErr != nil || code == "" {
			code = "HTTP_" + http.StatusText(resp.StatusCode)
		}
		if len(code) > 64 {
			code = code[:64]
		}
		return Lookup{Outcome: RegError, Code: code}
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
