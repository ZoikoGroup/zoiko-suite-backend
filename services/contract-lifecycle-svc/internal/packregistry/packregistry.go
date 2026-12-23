// Package packregistry verifies, against jurisdiction-rules-svc, the pack a pack constraint says it comes from
// (directive S10): the pack version must exist, be approved, apply to the constraint's jurisdiction, be in its effective
// period on the constraint's effective date, and carry the version that was typed. A typed pack id is never trusted.
//
// The default Verifier is NotConfigured and it REFUSES: without a configured lookup nothing is certified. A lookup that
// cannot answer is a refusal (unavailable), never an acceptance.
package packregistry

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Status is what the lookup concluded.
type Status string

const (
	Verified Status = "VERIFIED"
	// NotConfigured: no lookup base URL is set (PACK_LOOKUP_URL). Certification is refused.
	NotConfigured Status = "NOT_CONFIGURED"
	// Unavailable: the registry did not answer or answered something that is not its contract. Certification is refused.
	Unavailable Status = "UNAVAILABLE"
	NotFound    Status = "NOT_FOUND"
	// NotApproved: the pack version exists but is not CERTIFIED or RELEASED, or its certification does not verify.
	NotApproved Status = "NOT_APPROVED"
	// NotApplicable: the pack's manifest does not list the constraint's jurisdiction (or the constraint is for "*", which
	// a manifest cannot show: applicability is then NOT shown, not assumed).
	NotApplicable   Status = "NOT_APPLICABLE"
	NotEffective    Status = "NOT_EFFECTIVE"
	VersionMismatch Status = "VERSION_MISMATCH"
)

// Stable refusal codes of a certification that cannot proceed.
const (
	CodeNotConfigured = "pack_lookup_not_configured"
	CodeUnavailable   = "pack_lookup_unavailable"
	CodeNotVerified   = "pack_not_verified"
)

// Request is what a constraint claims about its pack.
type Request struct {
	TenantID      string
	PrincipalID   string
	CorrelationID string
	PackID        string
	PackVersion   string
	// Jurisdiction is the constraint's jurisdiction code, or "*".
	Jurisdiction  string
	EffectiveFrom string // YYYY-MM-DD
}

// Result is the outcome, recorded with the certification.
type Result struct {
	Status    Status    `json:"status"`
	Reason    string    `json:"reason,omitempty"`
	PackID    string    `json:"pack_id,omitempty"`
	Version   string    `json:"version,omitempty"`
	PackState string    `json:"pack_status,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

// OK is true only for Verified.
func (r Result) OK() bool { return r.Status == Verified }

// Code is the stable error code for a refused result.
func (r Result) Code() string {
	switch r.Status {
	case NotConfigured:
		return CodeNotConfigured
	case Unavailable:
		return CodeUnavailable
	}
	return CodeNotVerified
}

// Verifier looks a pack up.
type Verifier interface {
	Verify(ctx context.Context, req Request) Result
}

// NotConfiguredVerifier is the default: it refuses everything.
type NotConfiguredVerifier struct{}

func (NotConfiguredVerifier) Verify(_ context.Context, req Request) Result {
	return Result{Status: NotConfigured, Reason: "no jurisdiction pack lookup is configured (PACK_LOOKUP_URL); a typed pack id is not trusted, so the constraint cannot be certified", CheckedAt: time.Now().UTC()}
}

// Client is the jurisdiction-rules-svc lookup (GET /v1/packs/{pack_ref}/versions/{version} and
// GET /v1/packs/{pack_ref}/versions/{version}/certification).
type Client struct {
	baseURL string
	http    *http.Client
}

// New returns the NotConfigured verifier when baseURL is empty.
func New(baseURL string) Verifier {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return NotConfiguredVerifier{}
	}
	return &Client{baseURL: baseURL, http: &http.Client{Timeout: 5 * time.Second}}
}

type packVersion struct {
	PackRef       string          `json:"pack_ref"`
	Version       string          `json:"version"`
	Status        string          `json:"status"`
	EffectiveFrom string          `json:"effective_from"`
	EffectiveTo   *string         `json:"effective_to"`
	Manifest      json.RawMessage `json:"manifest"`
}

var errUnavailable = errors.New("unavailable")

func (c *Client) get(ctx context.Context, req Request, path string, out interface{}) (int, error) {
	hr, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return 0, errUnavailable
	}
	hr.Header.Set("X-Tenant-Id", req.TenantID)
	hr.Header.Set("X-Principal-Id", req.PrincipalID)
	if req.CorrelationID != "" {
		hr.Header.Set("X-Correlation-ID", req.CorrelationID)
	}
	resp, err := c.http.Do(hr)
	if err != nil {
		return 0, errUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return resp.StatusCode, errUnavailable
	}
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return resp.StatusCode, errUnavailable
		}
	}
	return resp.StatusCode, nil
}

// Verify implements Verifier. Every unmet condition is a refusal; an unexpected answer is Unavailable.
func (c *Client) Verify(ctx context.Context, req Request) Result {
	res := func(s Status, reason string) Result {
		return Result{Status: s, Reason: reason, PackID: req.PackID, Version: req.PackVersion, CheckedAt: time.Now().UTC()}
	}
	if strings.TrimSpace(req.PackID) == "" || strings.TrimSpace(req.PackVersion) == "" {
		return res(NotFound, "pack_id and pack_version are required")
	}
	base := "/v1/packs/" + url.PathEscape(req.PackID) + "/versions/" + url.PathEscape(req.PackVersion)
	var pv packVersion
	switch code, err := c.get(ctx, req, base, &pv); {
	case err != nil:
		return res(Unavailable, "jurisdiction-rules-svc did not give a usable answer")
	case code == http.StatusNotFound:
		return res(NotFound, "jurisdiction-rules-svc holds no such pack version")
	case code != http.StatusOK:
		return res(Unavailable, "jurisdiction-rules-svc refused or could not answer the pack lookup")
	}
	out := res(Verified, "")
	out.PackState = pv.Status
	if !strings.EqualFold(pv.PackRef, req.PackID) || pv.Version != req.PackVersion {
		return withStatus(out, VersionMismatch, "the registry's pack id or version differs from the one typed")
	}
	if pv.Status != "CERTIFIED" && pv.Status != "RELEASED" {
		return withStatus(out, NotApproved, "the pack version is "+pv.Status+", not CERTIFIED or RELEASED")
	}
	// Approval: the certification record must verify its signature (live verdict from the registry).
	var cert struct {
		Verification struct {
			Verified bool `json:"verified"`
		} `json:"verification"`
	}
	switch code, err := c.get(ctx, req, base+"/certification", &cert); {
	case err != nil:
		return withStatus(out, Unavailable, "the pack certification could not be read")
	case code == http.StatusNotFound:
		return withStatus(out, NotApproved, "the pack version has no certification record")
	case code != http.StatusOK:
		return withStatus(out, Unavailable, "the pack certification could not be read")
	case !cert.Verification.Verified:
		return withStatus(out, NotApproved, "the pack certification does not verify")
	}
	// Effective period on the constraint's effective date.
	if req.EffectiveFrom == "" || req.EffectiveFrom < pv.EffectiveFrom || (pv.EffectiveTo != nil && req.EffectiveFrom >= *pv.EffectiveTo) {
		return withStatus(out, NotEffective, "the constraint's effective_from is outside the pack version's effective period")
	}
	// Applicability: the manifest must name the constraint's jurisdiction. A wildcard cannot be shown by a manifest.
	var m struct {
		JurisdictionIDs []string `json:"jurisdiction_ids"`
	}
	_ = json.Unmarshal(pv.Manifest, &m)
	j := strings.TrimSpace(req.Jurisdiction)
	if j == "" || j == "*" {
		return withStatus(out, NotApplicable, "applicability to a wildcard jurisdiction cannot be shown from a pack manifest; state the jurisdiction the pack covers")
	}
	for _, id := range m.JurisdictionIDs {
		if strings.EqualFold(strings.TrimSpace(id), j) {
			return out
		}
	}
	return withStatus(out, NotApplicable, "the pack manifest does not name jurisdiction "+j)
}

func withStatus(r Result, s Status, reason string) Result {
	r.Status, r.Reason = s, reason
	return r
}
