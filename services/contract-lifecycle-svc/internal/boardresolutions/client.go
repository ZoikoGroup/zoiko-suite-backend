// Package boardresolutions reads a board resolution from board-resolutions-svc, its owning service, so that a signing
// authority profile that depends on a board resolution is not satisfied by a free-text reference (ZS-LEG-DEC-083 D11).
//
// It only reports. A service that is not configured is NOT_CONFIGURED and one that cannot answer is NOT_CONNECTED;
// neither is ever VERIFIED. A resolution is VERIFIED only when the owning service says it is EXECUTED, currently
// EFFECTIVE, not superseded, of this tenant and legal entity, and carries execution proof.
package boardresolutions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
)

// ErrUnavailable means the answer could not be had (unreachable, timeout, refused caller, not the service's contract).
var ErrUnavailable = errors.New("board-resolutions-svc unavailable")

// ErrNotFound means the owning service has no such resolution for this tenant.
var ErrNotFound = errors.New("board resolution not found")

type principalKey struct{}

// WithPrincipal carries the calling principal to the peer request.
func WithPrincipal(ctx context.Context, principalID string) context.Context {
	return context.WithValue(ctx, principalKey{}, principalID)
}

// Resolution is the part of board-resolutions-svc's BoardResolution the check uses.
type Resolution struct {
	ResolutionID  string  `json:"resolution_id"`
	TenantID      string  `json:"tenant_id"`
	LegalEntityID string  `json:"legal_entity_id"`
	Category      string  `json:"category"`
	Status        string  `json:"status"`
	SupersededBy  *string `json:"superseded_by,omitempty"`
	EffectiveFrom string  `json:"effective_from"`
	EffectiveTo   *string `json:"effective_to,omitempty"`
	RowVersion    int64   `json:"row_version"`
	Lifecycle     struct {
		ContentDigest    string  `json:"content_digest"`
		TextVersion      int     `json:"text_version"`
		EffectiveState   string  `json:"effective_state"`
		ExecutionVaultID *string `json:"execution_vault_id,omitempty"`
		ExecutionRef     *string `json:"execution_reference,omitempty"`
	} `json:"lifecycle"`
}

// Checker verifies a stated resolution reference. A nil Checker means NOT_CONFIGURED.
type Checker interface {
	Get(ctx context.Context, tenantID, resolutionID string) (*Resolution, error)
}

// Client calls board-resolutions-svc.
type Client struct {
	baseURL string
	http    *http.Client
}

// NewClient returns nil when baseURL is empty: an unset BOARD_RESOLUTIONS_URL is NOT_CONFIGURED, not a guess.
func NewClient(baseURL string) *Client {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil
	}
	return &Client{baseURL: baseURL, http: &http.Client{Timeout: 5 * time.Second}}
}

// Get reads GET /v1/resolutions/{id}.
func (c *Client) Get(ctx context.Context, tenantID, resolutionID string) (*Resolution, error) {
	if c == nil {
		return nil, fmt.Errorf("%w: not configured", ErrUnavailable)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/resolutions/"+url.PathEscape(resolutionID), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	if p, _ := ctx.Value(principalKey{}).(string); p != "" {
		req.Header.Set("X-Principal-Id", p)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, ErrNotFound
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("%w: status %d", ErrUnavailable, resp.StatusCode)
	}
	var out Resolution
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("%w: undecodable response", ErrUnavailable)
	}
	return &out, nil
}

// Verify resolves the stated reference through the owning service and decides the result. It never returns VERIFIED
// on an error. legalEntityID is the contract's entity; tenantID the contract's tenant.
func Verify(ctx context.Context, ch Checker, tenantID, legalEntityID, ref string, now time.Time) *domain.BoardResolutionVerification {
	v := &domain.BoardResolutionVerification{ResolutionRef: ref, ScopeCheck: "NOT_CHECKED", Reasons: []string{}, CheckedAt: now.UTC()}
	fail := func(result string, reasons ...string) *domain.BoardResolutionVerification {
		v.Result, v.Reasons = result, reasons
		return v
	}
	if ch == nil {
		return fail(domain.BoardResolutionNotConfigured, "board_resolutions_not_configured")
	}
	if c, ok := ch.(*Client); ok && c == nil {
		return fail(domain.BoardResolutionNotConfigured, "board_resolutions_not_configured")
	}
	res, err := ch.Get(ctx, tenantID, ref)
	switch {
	case errors.Is(err, ErrNotFound):
		return fail(domain.BoardResolutionUnverified, "resolution_not_found")
	case err != nil:
		return fail(domain.BoardResolutionNotConnected, "board_resolutions_unavailable")
	case res == nil:
		return fail(domain.BoardResolutionNotConnected, "board_resolutions_unavailable")
	}
	rev, tv, state := res.RowVersion, res.Lifecycle.TextVersion, res.Lifecycle.EffectiveState
	v.ResolutionID, v.RowVersion, v.TextVersion = res.ResolutionID, &rev, &tv
	v.ContentDigest, v.Status, v.EffectiveState, v.Category = res.Lifecycle.ContentDigest, res.Status, state, res.Category
	if res.SupersededBy != nil {
		v.SupersededBy = *res.SupersededBy
	}
	if res.Lifecycle.ExecutionVaultID != nil {
		v.ProofVaultID = *res.Lifecycle.ExecutionVaultID
	}
	if res.Lifecycle.ExecutionRef != nil {
		v.ProofReference = *res.Lifecycle.ExecutionRef
	}
	var reasons []string
	if res.ResolutionID != ref {
		reasons = append(reasons, "resolution_id_mismatch")
	}
	if res.TenantID != tenantID {
		reasons = append(reasons, "tenant_mismatch")
	}
	if res.LegalEntityID != legalEntityID {
		reasons = append(reasons, "legal_entity_mismatch")
	}
	if res.SupersededBy != nil && *res.SupersededBy != "" || res.Status == "SUPERSEDED" {
		reasons = append(reasons, "resolution_superseded")
	} else if res.Status == "ARCHIVED" {
		reasons = append(reasons, "resolution_archived")
	} else if res.Status != "EXECUTED" {
		reasons = append(reasons, "resolution_not_executed")
	} else if state != "EFFECTIVE" {
		reasons = append(reasons, "resolution_not_effective")
	}
	if v.ProofVaultID == "" && v.ProofReference == "" {
		reasons = append(reasons, "execution_proof_missing")
	}
	if len(reasons) > 0 {
		return fail(domain.BoardResolutionUnverified, reasons...)
	}
	v.Result = domain.BoardResolutionVerified
	return v
}
