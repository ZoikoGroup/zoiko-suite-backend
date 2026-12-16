// Package vault asks document-vault-svc what it holds for a document version a corporate record cites. It answers
// only what the vault says: a vault that cannot be reached is "cannot answer", never "verified".
package vault

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

var (
	// ErrNotConfigured: no vault base URL is set.
	ErrNotConfigured = errors.New("document-vault-svc is not configured")
	// ErrUnavailable: the vault did not answer, or answered with something that is not its contract.
	ErrUnavailable = errors.New("document-vault-svc unavailable")
	// ErrNotFound: the vault holds no such document version for this tenant.
	ErrNotFound = errors.New("document version not found in the vault")
	// ErrAccessDenied: the vault refused the caller (DOCUMENT_READ on the document's legal entity).
	ErrAccessDenied = errors.New("the vault refused the caller")
)

// Caller is the request the lookup is made for; the vault checks the principal's DOCUMENT_READ on the document.
type Caller struct {
	TenantID      string
	PrincipalID   string
	CorrelationID string
}

// Version is the part of the vault's immutable version contract this check needs.
type Version struct {
	VersionID    string `json:"version_id"`
	DocumentID   string `json:"document_id"`
	ContentHash  string `json:"content_hash"`
	CommitStatus string `json:"commit_status"`
}

// Client calls document-vault-svc. A zero base URL means it is not configured.
type Client struct {
	baseURL string
	client  *http.Client
}

// NewClient returns a client for baseURL; an empty baseURL yields a client whose every call is ErrNotConfigured.
func NewClient(baseURL string) *Client {
	return &Client{baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"), client: &http.Client{Timeout: 5 * time.Second}}
}

// Configured reports whether a base URL is set.
func (c *Client) Configured() bool { return c != nil && c.baseURL != "" }

// VersionIDFromRef returns the vault document version a document_ref names. A reference is a bare version id, or
// vault://<...>/<version id> (the last path segment); anything else is not a reference into the vault.
func VersionIDFromRef(ref string) (string, bool) {
	ref = strings.TrimSpace(ref)
	if rest, ok := strings.CutPrefix(ref, "vault://"); ok {
		ref = rest[strings.LastIndex(rest, "/")+1:]
	}
	id, err := uuid.Parse(ref)
	if err != nil {
		return "", false
	}
	return id.String(), true
}

// GetVersion reads one exact version from GET /v1/document-versions/{version_id}.
func (c *Client) GetVersion(ctx context.Context, caller Caller, versionID string) (*Version, error) {
	if !c.Configured() {
		return nil, ErrNotConfigured
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/document-versions/"+url.PathEscape(versionID), nil)
	if err != nil {
		return nil, ErrUnavailable
	}
	req.Header.Set("X-Tenant-Id", caller.TenantID)
	req.Header.Set("X-Principal-Id", caller.PrincipalID)
	if caller.CorrelationID != "" {
		req.Header.Set("X-Correlation-ID", caller.CorrelationID)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, ErrNotFound
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, ErrAccessDenied
	default:
		return nil, ErrUnavailable
	}
	var v Version
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil || v.ContentHash == "" {
		return nil, ErrUnavailable
	}
	return &v, nil
}
