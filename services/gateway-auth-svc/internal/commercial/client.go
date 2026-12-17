package commercial

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	idenv "zoiko.io/identity-envelope"

	"zoiko.io/gateway-auth-svc/internal/breaker"
)

var (
	ErrNotFound    = errors.New("commercial account not found")
	ErrUnavailable = errors.New("commercial account service unavailable")
)

type Client struct {
	baseURL  string
	http     *http.Client
	exchanger *idenv.Exchanger
	// brk skips commercial-account-svc while it is not answering: the lookup
	// is best-effort, so an outage must cost no request the 2 s timeout
	// (03 §17.7). The headers are omitted then, as on any failed lookup.
	brk *breaker.Breaker
}

type CommercialAccount struct {
	CommercialAccountID string `json:"commercial_account_id"`
	OrganizationID      string `json:"organization_id"`
	Status              string `json:"status"`
}

type Subscription struct {
	SubscriptionID      string `json:"subscription_id"`
	OrganizationID      string `json:"organization_id"`
	CommercialAccountID string `json:"commercial_account_id"`
	ProductID           string `json:"product_id"`
	LifecycleStatus     string `json:"lifecycle_status"`
}

func New(baseURL string) *Client {
	if baseURL == "" {
		return nil
	}
	return &Client{
		baseURL: baseURL,
		http:    &http.Client{Timeout: 2 * time.Second},
		brk:     breaker.New(3, 30*time.Second),
	}
}

// WithBreaker sets the breaker's threshold and cooldown
// (GATEWAY_DEPENDENCY_BREAKER_*).
func (c *Client) WithBreaker(failures int, cooldown time.Duration) *Client {
	if c != nil {
		c.brk = breaker.New(failures, cooldown)
	}
	return c
}

// Breaker is the client's circuit breaker (nil when the lookup is off).
func (c *Client) Breaker() *breaker.Breaker {
	if c == nil {
		return nil
	}
	return c.brk
}

// observe feeds one call's outcome to the breaker: a transport error or 5xx
// is the service failing; any other answer (200, 404, other 4xx) means it is up.
func (c *Client) observe(resp *http.Response, err error) {
	if err != nil || resp.StatusCode >= 500 {
		c.brk.Failure()
		return
	}
	c.brk.Success()
}

func NewWithExchanger(baseURL string, ex *idenv.Exchanger) *Client {
	c := New(baseURL)
	if c != nil {
		c.exchanger = ex
	}
	return c
}

func (c *Client) Enabled() bool { return c != nil }

func (c *Client) GetCommercialPlan(ctx context.Context, tenantID string) (plan, orgUnit string, err error) {
	if c == nil {
		return "", "", ErrUnavailable
	}
	// Open breaker: the service has just failed repeatedly; omit the headers
	// at once instead of waiting out the timeout on this request too.
	if !c.brk.Allow() {
		return "", "", ErrUnavailable
	}

	// Try to get commercial account by organization ID (tenant ID)
	acct, err := c.getCommercialAccountByOrganization(ctx, tenantID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return "", "", ErrNotFound
		}
		return "", "", err
	}

	// Get active subscription for this commercial account
	sub, err := c.getActiveSubscription(ctx, acct.CommercialAccountID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return "", acct.OrganizationID, nil // Have org unit but no plan
		}
		return "", "", err
	}

	return sub.ProductID, acct.OrganizationID, nil
}

func (c *Client) getCommercialAccountByOrganization(ctx context.Context, organizationID string) (*CommercialAccount, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/commercial-accounts/by-organization/"+organizationID, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if c.exchanger != nil {
		_ = idenv.ForwardTo(ctx, req, c.exchanger, "commercial-account-svc")
	} else {
		idenv.Forward(ctx, req)
	}

	resp, err := c.http.Do(req)
	c.observe(resp, err)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		var acct CommercialAccount
		if err := json.NewDecoder(resp.Body).Decode(&acct); err != nil {
			return nil, err
		}
		return &acct, nil
	case http.StatusNotFound:
		return nil, ErrNotFound
	default:
		return nil, ErrUnavailable
	}
}

func (c *Client) getActiveSubscription(ctx context.Context, commercialAccountID string) (*Subscription, error) {
	// Try to get subscription by commercial account ID
	// Note: This endpoint may not exist yet; if it fails, we return ErrNotFound
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/commercial-accounts/"+commercialAccountID+"/subscription", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if c.exchanger != nil {
		_ = idenv.ForwardTo(ctx, req, c.exchanger, "commercial-account-svc")
	} else {
		idenv.Forward(ctx, req)
	}

	resp, err := c.http.Do(req)
	c.observe(resp, err)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		var sub Subscription
		if err := json.NewDecoder(resp.Body).Decode(&sub); err != nil {
			return nil, err
		}
		return &sub, nil
	case http.StatusNotFound:
		return nil, ErrNotFound
	default:
		return nil, ErrUnavailable
	}
}