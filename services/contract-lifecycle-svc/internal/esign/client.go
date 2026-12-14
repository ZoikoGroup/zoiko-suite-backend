// Package esign reads, from esignature-integration-svc, whether a signing
// envelope bound to a contract has actually completed. It only reads: sending
// for signature and recording signer progress stay in that service, behind its
// provider adapter.
package esign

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

// ErrUnavailable means the answer could not be had: the service was unreachable,
// refused this caller, or returned something unexpected. Callers fail closed.
var ErrUnavailable = errors.New("esignature service unavailable")

// Envelope is one signing envelope bound to the contract.
type Envelope struct {
	EnvelopeID string `json:"envelope_id"`
	Provider   string `json:"provider"`
	Status     string `json:"status"`
	// DocumentHash is the hash of the document as sent for signature.
	DocumentHash   string `json:"document_hash,omitempty"`
	EvidenceSealed bool   `json:"evidence_sealed"`
	// CompletedArtifactHash is the hash of the signed artifact, from the sealed
	// completion evidence.
	CompletedArtifactHash string `json:"completed_artifact_hash,omitempty"`
}

// Status is the contract's signing state. Completed means an envelope is SIGNED
// and its completion evidence is sealed.
type Status struct {
	ContractID string     `json:"contract_id"`
	Completed  bool       `json:"completed"`
	Envelopes  []Envelope `json:"envelopes"`
}

// CompletedEnvelope returns the envelope that completed the contract, if any.
func (s *Status) CompletedEnvelope() *Envelope {
	for i := range s.Envelopes {
		if s.Envelopes[i].Status == "SIGNED" && s.Envelopes[i].EvidenceSealed {
			return &s.Envelopes[i]
		}
	}
	return nil
}

// Client calls esignature-integration-svc.
type Client struct {
	baseURL string
	http    *http.Client
}

func NewClient(baseURL string) *Client {
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: 5 * time.Second}}
}

// ContractSignatureStatus asks for the signing state of contractID under
// legalEntityID, as principalID. The tenant comes from tenantID, never from a
// body.
func (c *Client) ContractSignatureStatus(ctx context.Context, tenantID, principalID, legalEntityID, contractID string) (*Status, error) {
	u := fmt.Sprintf("%s/v1/esignature/contracts/%s/signature-status?legal_entity_id=%s",
		c.baseURL, url.PathEscape(contractID), url.QueryEscape(legalEntityID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	req.Header.Set("X-Legal-Entity-Id", legalEntityID)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: status %d", ErrUnavailable, resp.StatusCode)
	}
	var out Status
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("%w: undecodable response", ErrUnavailable)
	}
	// A reply that names a different contract is not an answer about this one.
	if out.ContractID != contractID {
		return nil, fmt.Errorf("%w: reply was for another contract", ErrUnavailable)
	}
	return &out, nil
}
