// Package registerclient reads the entity's current directors (LEG-02) and voting holders (LEG-03) from
// corporate-actions-svc so a resolution's voter roster can be sourced from the registers instead of being asserted by
// the caller.
//
// It fails closed and never fabricates: any transport error, non-200, oversized body, undecodable body or a response
// missing the field that carries the population is an error, and the caller records the roster as NOT_CHECKED. An
// empty list is only accepted when the field is present and explicitly empty.
//
// The caller's own identity (X-Principal-Id, tenant, legal entity, correlation) is forwarded, so corporate-actions-svc
// makes its own per-entity authorization decision (OFFICER_REGISTER_READ / SHARE_REGISTER_READ) for the person
// syncing; this service does not read the registers on its own authority.
package registerclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5/middleware"

	"zoiko.io/board-resolutions-svc/internal/domain"
	svcenvelope "zoiko.io/board-resolutions-svc/internal/envelope"
)

// ErrRegisterUnavailable means the register could not be read or its answer could not be trusted. The roster is then
// NOT_CHECKED, never guessed.
var ErrRegisterUnavailable = errors.New("corporate-actions-svc register unavailable")

const maxResponseBytes = 4 << 20 // 4 MiB per register read

// Result is one successful read of the registers.
type Result struct {
	Entries []domain.RosterEntry
	// SourceHash is the sha256 of the raw responses, in include order.
	SourceHash string
	// SourceVersion is the register's ETag(s) when it sends them, else empty.
	SourceVersion string
}

type Client struct {
	httpClient *http.Client
	baseURL    string
}

func NewClient(baseURL string) *Client {
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), httpClient: &http.Client{Timeout: 5 * time.Second}}
}

// NewClientWithHTTPClient is NewClient with a caller-supplied client (mTLS, tests).
func NewClientWithHTTPClient(baseURL string, httpClient *http.Client) *Client {
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), httpClient: httpClient}
}

type boardResponse struct {
	Directors *[]struct {
		AppointmentID string `json:"appointment_id"`
		PersonID      string `json:"person_id"`
	} `json:"directors"`
}

type capTableResponse struct {
	Classes *[]struct {
		ShareClassID string `json:"share_class_id"`
		VotingRights bool   `json:"voting_rights"`
		Holders      []struct {
			HolderID string `json:"holder_id"`
			Quantity int64  `json:"quantity"`
		} `json:"holders"`
	} `json:"classes"`
}

// FetchRoster reads the registers named by include (already normalised) as of asOf (YYYY-MM-DD).
func (c *Client) FetchRoster(ctx context.Context, tenantID, principalID, legalEntityID, correlationID, asOf string, include []string) (*Result, error) {
	h := sha256.New()
	var entries []domain.RosterEntry
	var versions []string
	for _, src := range include {
		var path string
		switch src {
		case domain.RosterIncludeDirectors:
			path = "/v1/board"
		case domain.RosterIncludeVotingHolders:
			path = "/v1/cap-table"
		default:
			return nil, fmt.Errorf("%w: unknown register %q", ErrRegisterUnavailable, src)
		}
		body, etag, err := c.get(ctx, tenantID, principalID, legalEntityID, correlationID, path, asOf)
		if err != nil {
			return nil, err
		}
		h.Write([]byte(src + "\n"))
		h.Write(body)
		h.Write([]byte("\n"))
		if etag != "" {
			versions = append(versions, src+"="+etag)
		}
		switch src {
		case domain.RosterIncludeDirectors:
			var b boardResponse
			if err := json.Unmarshal(body, &b); err != nil || b.Directors == nil {
				return nil, fmt.Errorf("%w: board response not understood", ErrRegisterUnavailable)
			}
			for _, d := range *b.Directors {
				if d.PersonID == "" {
					return nil, fmt.Errorf("%w: director without person_id", ErrRegisterUnavailable)
				}
				entries = append(entries, domain.RosterEntry{VoterID: d.PersonID, Capacity: domain.CapacityDirector, SourceRef: d.AppointmentID})
			}
		case domain.RosterIncludeVotingHolders:
			var t capTableResponse
			if err := json.Unmarshal(body, &t); err != nil || t.Classes == nil {
				return nil, fmt.Errorf("%w: cap table response not understood", ErrRegisterUnavailable)
			}
			for _, cl := range *t.Classes {
				if !cl.VotingRights {
					continue
				}
				for _, hd := range cl.Holders {
					if hd.HolderID == "" {
						return nil, fmt.Errorf("%w: holder without holder_id", ErrRegisterUnavailable)
					}
					if hd.Quantity <= 0 {
						continue
					}
					q := hd.Quantity
					entries = append(entries, domain.RosterEntry{VoterID: hd.HolderID, Capacity: domain.CapacityShareholder, SourceRef: cl.ShareClassID, Quantity: &q})
				}
			}
		}
	}
	return &Result{Entries: entries, SourceHash: hex.EncodeToString(h.Sum(nil)), SourceVersion: strings.Join(versions, ";")}, nil
}

func (c *Client) get(ctx context.Context, tenantID, principalID, legalEntityID, correlationID, path, asOf string) ([]byte, string, error) {
	q := url.Values{"legal_entity_id": {legalEntityID}, "as_of": {asOf}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path+"?"+q.Encode(), nil)
	if err != nil {
		return nil, "", fmt.Errorf("%w: request failed", ErrRegisterUnavailable)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	req.Header.Set("X-Legal-Entity-Id", legalEntityID)
	req.Header.Set("X-Correlation-ID", correlationID)

	// Same envelope forwarding as evidencereq/authz: the callee validates the canonical input contract.
	requestID := middleware.GetReqID(ctx)
	sourceChannel := "system"
	if env, ok := svcenvelope.FromContext(ctx); ok {
		if env.RequestID != "" {
			requestID = env.RequestID
		}
		if env.SourceChannel != "" {
			sourceChannel = string(env.SourceChannel)
		}
		if env.CausationID != "" {
			req.Header.Set("X-Causation-Id", env.CausationID)
		}
	}
	if requestID == "" {
		requestID = correlationID
	}
	req.Header.Set("X-Request-Id", requestID)
	req.Header.Set("X-Source-Channel", sourceChannel)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("%w: request failed", ErrRegisterUnavailable)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("%w: %s answered %d", ErrRegisterUnavailable, path, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("%w: request failed", ErrRegisterUnavailable)
	}
	if len(body) > maxResponseBytes {
		return nil, "", fmt.Errorf("%w: %s response too large", ErrRegisterUnavailable, path)
	}
	return body, resp.Header.Get("ETag"), nil
}
