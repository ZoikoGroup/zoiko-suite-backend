// Package policyctl confirms that a control exists in policy-svc before an
// obligation is linked to it (migration 000018).
//
// The control is policy-svc's object (Doc 03 s18: one owner per object); this
// service stores only the link and the title policy-svc gave the control at
// link time. The lookup is a policy read, which Doc 03 s17 allows to be
// synchronous. It fails closed: an unknown control_ref is refused, and an
// unreachable or erroring policy-svc refuses the link rather than recording
// one against a control nobody confirmed.
package policyctl

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	idenv "zoiko.io/identity-envelope"

	"zoiko.io/obligations-svc/internal/domain"
	svcenvelope "zoiko.io/obligations-svc/internal/envelope"
)

// Control is what the link records about the control.
type Control struct {
	ControlRef string
	Title      string
}

// Checker resolves a control_ref.
type Checker interface {
	Resolve(ctx context.Context, controlRef, correlationID string) (*Control, error)
}

// HTTPChecker calls policy-svc's GET /v1/control-test-definitions?filter[control_ref]=.
type HTTPChecker struct {
	baseURL string
	http    *http.Client
}

// NewHTTPChecker returns a checker for policy-svc at baseURL.
func NewHTTPChecker(baseURL string) *HTTPChecker {
	return &HTTPChecker{baseURL: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: 5 * time.Second}}
}

type definitionPage struct {
	Items []struct {
		ControlRef string `json:"control_ref"`
		Title      string `json:"title"`
	} `json:"items"`
}

// Resolve returns the control, domain.ErrControlNotFound when policy-svc has
// none with that ref, domain.ErrAuthorizationDenied when policy-svc refuses
// the caller, and domain.ErrPolicyServiceUnavailable otherwise.
func (c *HTTPChecker) Resolve(ctx context.Context, controlRef, correlationID string) (*Control, error) {
	q := url.Values{}
	q.Set("filter[control_ref]", controlRef)
	q.Set("limit", "5")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/control-test-definitions?"+q.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrPolicyServiceUnavailable, err)
	}
	if correlationID == "" {
		correlationID = uuid.NewString()
	}
	req.Header.Set("X-Correlation-ID", correlationID)
	// The caller's identity travels with the read: policy-svc authorizes the
	// person linking the control, not this service.
	svcenvelope.ForwardTo(ctx, req)
	idenv.Forward(ctx, req)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrPolicyServiceUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, domain.ErrAuthorizationDenied
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("%w: control lookup answered %d", domain.ErrPolicyServiceUnavailable, resp.StatusCode)
	}
	var page definitionPage
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		return nil, fmt.Errorf("%w: undecodable control page: %v", domain.ErrPolicyServiceUnavailable, err)
	}
	for _, it := range page.Items {
		if it.ControlRef == controlRef {
			return &Control{ControlRef: it.ControlRef, Title: it.Title}, nil
		}
	}
	return nil, domain.ErrControlNotFound
}

// Unconfigured refuses every link: with no policy-svc configured no control
// can be confirmed (fail closed).
type Unconfigured struct{}

// Resolve always answers domain.ErrPolicyServiceUnavailable.
func (Unconfigured) Resolve(context.Context, string, string) (*Control, error) {
	return nil, fmt.Errorf("%w: POLICY_SERVICE_URL is not configured", domain.ErrPolicyServiceUnavailable)
}
