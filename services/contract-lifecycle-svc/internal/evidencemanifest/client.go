// Package evidencemanifest asks evidence-manifest-svc whether a legal subject (a contract, a legal matter archive)
// has a sealed legal evidence manifest that covers what a gate needs (LEG-CTRL-034 / 039, scenarios T49 and T50).
//
// It only reports. The caller decides what to block, and a service that cannot answer is "cannot answer", never
// "ready": every error is ErrUnavailable and a gate that requires the manifest fails closed on it.
package evidencemanifest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Subject types and purposes this service asks about.
const (
	SubjectContractVersion = "CONTRACT_VERSION"
	SubjectLegalMatter     = "LEGAL_MATTER"
	PurposeAction          = "ACTION"
	PurposeExport          = "EXPORT"
)

// ErrUnavailable means the answer could not be had: the service was unreachable, timed out, refused this caller or
// returned something that is not its contract.
var ErrUnavailable = errors.New("evidence-manifest-svc unavailable")

// Query is one readiness question. The identity fields are forwarded as the caller's own headers.
type Query struct {
	TenantID      string
	PrincipalID   string
	CorrelationID string

	LegalEntityID string
	SubjectType   string
	SubjectID     string
	Purpose       string
	// SignedArtifactDigest is optional; when given a signature item of the manifest must carry exactly it.
	SignedArtifactDigest string
	// RequireVerified asks that the covering signature be VERIFIED (the service's default).
	RequireVerified bool
}

// Readiness is the part of the service's readiness answer the gates use.
type Readiness struct {
	Ready                      bool       `json:"ready"`
	SubjectType                string     `json:"subject_type"`
	SubjectID                  string     `json:"subject_id"`
	Purpose                    string     `json:"purpose"`
	ManifestID                 string     `json:"manifest_id,omitempty"`
	ChecksumSHA256             string     `json:"checksum_sha256,omitempty"`
	SealValid                  bool       `json:"seal_valid"`
	CoversSignedArtifactDigest bool       `json:"covers_signed_artifact_digest"`
	SignatureVerified          bool       `json:"signature_verified"`
	SourceDigestCount          int        `json:"source_digest_count"`
	AccessExpiresAt            *time.Time `json:"access_expires_at,omitempty"`
	Reasons                    []string   `json:"reasons"`
}

// Checker answers a readiness question. A nil Checker means "not configured".
type Checker interface {
	Readiness(ctx context.Context, q Query) (*Readiness, error)
}

// Client calls evidence-manifest-svc.
type Client struct {
	baseURL string
	http    *http.Client
}

// NewClient returns nil when baseURL is empty, so an unset EVIDENCE_MANIFEST_URL means NOT_CONFIGURED rather than a
// guess. The call has a 5 second timeout, like the sibling clients; an exceeded timeout is ErrUnavailable.
func NewClient(baseURL string) *Client {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil
	}
	return &Client{baseURL: baseURL, http: &http.Client{Timeout: 5 * time.Second}}
}

// Readiness reads GET /v1/legal-evidence-manifests/readiness.
func (c *Client) Readiness(ctx context.Context, q Query) (*Readiness, error) {
	if c == nil {
		return nil, fmt.Errorf("%w: not configured", ErrUnavailable)
	}
	v := url.Values{}
	v.Set("legal_entity_id", q.LegalEntityID)
	v.Set("subject_type", q.SubjectType)
	v.Set("subject_id", q.SubjectID)
	if q.Purpose != "" {
		v.Set("purpose", q.Purpose)
	}
	if q.SignedArtifactDigest != "" {
		v.Set("signed_artifact_digest", strings.ToLower(q.SignedArtifactDigest))
	}
	if q.RequireVerified {
		v.Set("require_verified", "true")
	} else {
		v.Set("require_verified", "false")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/legal-evidence-manifests/readiness?"+v.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	req.Header.Set("X-Tenant-Id", q.TenantID)
	req.Header.Set("X-Principal-Id", q.PrincipalID)
	req.Header.Set("X-Legal-Entity-Id", q.LegalEntityID)
	if q.CorrelationID != "" {
		req.Header.Set("X-Correlation-ID", q.CorrelationID)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: status %d", ErrUnavailable, resp.StatusCode)
	}
	var out Readiness
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("%w: undecodable response", ErrUnavailable)
	}
	// An answer about a different subject is not an answer about this one.
	if out.SubjectType != q.SubjectType || out.SubjectID != q.SubjectID {
		return nil, fmt.Errorf("%w: reply was for another subject", ErrUnavailable)
	}
	return &out, nil
}
