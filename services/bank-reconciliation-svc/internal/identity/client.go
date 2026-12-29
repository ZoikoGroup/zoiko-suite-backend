// Package identity reads settlement aliases from payment-status-svc (BNK-07) for BR-04e (D4.1/D4.2): given a bank
// reference, which SETTLED, conflict-free payments carry it in their settlement evidence. Strictly read-only: BNK-05
// never writes payment evidence and never decides that a payment settled.
//
// The principal is the human who froze the run, forwarded as X-Principal-Id; payment-status-svc authorizes
// PAYMENT_STATUS_READ for that principal on the legal entity. Anything but a clean answer fails closed.
package identity

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// Headers identify the caller.
type Headers struct {
	TenantID, PrincipalID, LegalEntityID, CorrelationID string
}

// Alias is one payment found for a reference.
type Alias struct {
	PaymentID       string `json:"payment_id"`
	LegalEntityID   string `json:"legal_entity_id"`
	SourceReference string `json:"source_reference"`
	ProviderRef     string `json:"provider_reference"`
	BankReference   string `json:"bank_reference"`
	EvidenceID      string `json:"evidence_id"`
	EvidenceHash    string `json:"evidence_hash"`
	MappingVersion  string `json:"mapping_version"`
}

// Source resolves a reference to its verified settlement aliases.
type Source interface {
	Lookup(ctx context.Context, h Headers, reference string) ([]Alias, error)
	// Describe names the source in the snapshot (a base URL and route, never a credential).
	Describe() string
}

// HTTPSource asks payment-status-svc.
type HTTPSource struct {
	baseURL string
	http    *http.Client
}

// NewHTTPSource reads from payment-status-svc at baseURL (no trailing slash).
func NewHTTPSource(baseURL string) *HTTPSource {
	return &HTTPSource{baseURL: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: 10 * time.Second}}
}

const route = "/bnk07/settlement-aliases/lookup"

// Describe names the source.
func (s *HTTPSource) Describe() string { return "payment-status-svc" + route }

type lookupBody struct {
	LegalEntityID string `json:"legal_entity_id"`
	Reference     string `json:"reference"`
}

type lookupAnswer struct {
	Data  []Alias `json:"data"`
	Count int     `json:"count"`
}

// Lookup returns every settled payment whose evidence carries reference, validated: each alias is for the asked legal
// entity, carries the reference as its bank or provider reference, and names its payment, instruction and evidence.
func (s *HTTPSource) Lookup(ctx context.Context, h Headers, reference string) ([]Alias, error) {
	if h.TenantID == "" || h.PrincipalID == "" || h.LegalEntityID == "" || strings.TrimSpace(reference) == "" {
		return nil, fmt.Errorf("%w: tenant, principal, legal entity and reference are required", domain.ErrIdentityUnavailable)
	}
	payload, _ := json.Marshal(lookupBody{LegalEntityID: h.LegalEntityID, Reference: reference})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+route, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrIdentityUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Tenant-Id", h.TenantID)
	req.Header.Set("X-Principal-Id", h.PrincipalID)
	if h.CorrelationID != "" {
		req.Header.Set("X-Correlation-ID", h.CorrelationID)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrIdentityUnavailable, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		return nil, domain.ErrIdentityForbidden
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("%w: HTTP %d: %s", domain.ErrIdentityUnavailable, resp.StatusCode, body)
	}
	var ans lookupAnswer
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&ans); err != nil {
		return nil, fmt.Errorf("%w: unreadable answer: %v", domain.ErrIdentityInconsistent, err)
	}
	if ans.Count != len(ans.Data) {
		return nil, fmt.Errorf("%w: declared %d aliases, received %d", domain.ErrIdentityInconsistent, ans.Count, len(ans.Data))
	}
	seen := map[string]bool{}
	for _, a := range ans.Data {
		switch {
		case a.PaymentID == "" || a.EvidenceID == "" || strings.TrimSpace(a.SourceReference) == "":
			return nil, fmt.Errorf("%w: an alias lacks its payment, evidence or instruction reference", domain.ErrIdentityInconsistent)
		case a.LegalEntityID != h.LegalEntityID:
			return nil, fmt.Errorf("%w: an alias is for legal entity %q, not the requested %q", domain.ErrIdentityInconsistent, a.LegalEntityID, h.LegalEntityID)
		case a.BankReference != reference && a.ProviderRef != reference:
			return nil, fmt.Errorf("%w: alias %s does not carry the reference asked for", domain.ErrIdentityInconsistent, a.EvidenceID)
		case seen[a.EvidenceID]:
			return nil, fmt.Errorf("%w: evidence %s is returned twice", domain.ErrIdentityInconsistent, a.EvidenceID)
		}
		seen[a.EvidenceID] = true
	}
	return ans.Data, nil
}
