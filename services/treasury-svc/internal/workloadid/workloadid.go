// Package workloadid obtains treasury-svc's own identity envelopes from identity-context-svc (tracker TR-05d4c; CTO
// directive ZS-FIN-CTO-003 Q12): client credentials over mutual TLS, one envelope per tenant and audience, bound by
// identity-context to the certificate that asked (cnf x5t#S256, TR-05d4a) and valid for a few minutes.
//
// An envelope is reused until a fifth of its lifetime is left, so a correction does not wait on identity-context for
// every call and a revocation still takes effect within minutes (the receiving service also checks the session on
// every request). One request per tenant and audience is in flight at a time; a caller waiting for it gives up when
// its own context ends.
//
// Errors: ErrRefused when identity-context definitively refuses (a 4xx: the tenant has not enrolled the workload, the
// enrolment is disabled, the audience is not the client's, the call came without the client's certificate);
// ErrUnavailable for anything a retry can get past (no answer, a 5xx, 408/429, the certificate not issued yet, an
// answer without a usable envelope). Neither error carries an envelope.
package workloadid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

var (
	// ErrRefused: identity-context refused this workload an envelope for the tenant and audience.
	ErrRefused = errors.New("identity-context refused the workload envelope")
	// ErrUnavailable: no envelope could be obtained now; retrying may succeed.
	ErrUnavailable = errors.New("the workload envelope could not be obtained")
)

// maxEntries bounds the cache: past it, expired entries are dropped before a new one is added.
const maxEntries = 4096

// Source issues and caches envelopes. Safe for concurrent use.
type Source struct {
	tokenURL string
	clientID string
	client   *http.Client
	now      func() time.Time

	mu      sync.Mutex
	entries map[string]*entry
}

type entry struct {
	// sem admits one request to identity-context for this tenant and audience at a time.
	sem chan struct{}

	mu    sync.Mutex
	token string
	until time.Time
}

// New builds a Source. client must present the workload's certificate (its mTLS identity): identity-context
// authenticates a tenant-scoped workload by that certificate only.
func New(tokenURL, clientID string, client *http.Client) *Source {
	return &Source{tokenURL: tokenURL, clientID: clientID, client: client, now: time.Now, entries: map[string]*entry{}}
}

// Token returns an envelope for tenantID and audience: a cached one while it has more than a fifth of its lifetime
// left, otherwise a new one.
func (s *Source) Token(ctx context.Context, tenantID, audience string) (string, error) {
	tenantID, audience = strings.TrimSpace(tenantID), strings.TrimSpace(audience)
	if tenantID == "" || audience == "" {
		return "", fmt.Errorf("%w: a tenant and an audience are required", ErrRefused)
	}
	e := s.entry(tenantID + "\x00" + audience)
	if tok, ok := e.cached(s.now()); ok {
		return tok, nil
	}
	select {
	case e.sem <- struct{}{}:
	case <-ctx.Done():
		return "", fmt.Errorf("%w: %v", ErrUnavailable, ctx.Err())
	}
	defer func() { <-e.sem }()
	// Another caller may have obtained one while this one waited.
	if tok, ok := e.cached(s.now()); ok {
		return tok, nil
	}
	tok, ttl, err := s.fetch(ctx, tenantID, audience)
	if err != nil {
		return "", err
	}
	if keep := ttl - ttl/5; keep > 0 {
		e.mu.Lock()
		e.token, e.until = tok, s.now().Add(keep)
		e.mu.Unlock()
	}
	return tok, nil
}

// Invalidate drops token from the cache when it is still the one cached for tenantID and audience (a receiving
// service refused it: its certificate binding no longer matches after a renewal, or it expired early). A newer token
// another caller already obtained is kept.
func (s *Source) Invalidate(tenantID, audience, token string) {
	s.mu.Lock()
	e := s.entries[strings.TrimSpace(tenantID)+"\x00"+strings.TrimSpace(audience)]
	s.mu.Unlock()
	if e == nil {
		return
	}
	e.mu.Lock()
	if e.token == token {
		e.token, e.until = "", time.Time{}
	}
	e.mu.Unlock()
}

func (s *Source) entry(key string) *entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.entries[key]; ok {
		return e
	}
	if len(s.entries) >= maxEntries {
		now := s.now()
		for k, old := range s.entries {
			old.mu.Lock()
			expired := !now.Before(old.until)
			old.mu.Unlock()
			if expired {
				delete(s.entries, k)
			}
		}
	}
	e := &entry{sem: make(chan struct{}, 1)}
	s.entries[key] = e
	return e
}

func (e *entry) cached(now time.Time) (string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.token != "" && now.Before(e.until) {
		return e.token, true
	}
	return "", false
}

type tokenAnswer struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
	Error       string `json:"error"`
	Description string `json:"error_description"`
}

// fetch asks identity-context for a client-credentials envelope (RFC 6749 §4.4, with RFC 8705 certificate client
// authentication and the tenant_id parameter of TR-05d4a).
func (s *Source) fetch(ctx context.Context, tenantID, audience string) (string, time.Duration, error) {
	form := url.Values{
		"grant_type": {"client_credentials"},
		"client_id":  {s.clientID},
		"tenant_id":  {tenantID},
		"audience":   {audience},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	var out tokenAnswer
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out)
	switch {
	case resp.StatusCode == http.StatusOK && out.AccessToken != "" && out.ExpiresIn > 0:
		return out.AccessToken, time.Duration(out.ExpiresIn) * time.Second, nil
	case resp.StatusCode == http.StatusOK:
		return "", 0, fmt.Errorf("%w: identity-context answered without an envelope and its lifetime", ErrUnavailable)
	case resp.StatusCode >= 500, resp.StatusCode == http.StatusRequestTimeout, resp.StatusCode == http.StatusTooManyRequests:
		return "", 0, fmt.Errorf("%w: identity-context %d %s %s", ErrUnavailable, resp.StatusCode, out.Error, out.Description)
	default:
		return "", 0, fmt.Errorf("%w: identity-context %d %s %s", ErrRefused, resp.StatusCode, out.Error, out.Description)
	}
}
