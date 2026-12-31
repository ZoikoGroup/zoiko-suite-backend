// Package approval asks contract-lifecycle-svc whether the contract an envelope
// signs is APPROVED. It only reads. With no CONTRACT_LIFECYCLE_URL the answer is
// NOT_CONFIGURED; an unreachable or confusing service gives NOT_CHECKED. Neither is
// ever reported as VERIFIED.
package approval

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"zoiko.io/esignature-integration-svc/internal/domain"
)

type Client struct {
	baseURL string
	http    *http.Client
}

// NewClient returns nil when baseURL is empty.
func NewClient(baseURL string) *Client {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil
	}
	return &Client{baseURL: baseURL, http: &http.Client{Timeout: 5 * time.Second}}
}

type contractView struct {
	ContractID    string `json:"contract_id"`
	LegalEntityID string `json:"legal_entity_id"`
	Status        string `json:"status"`
	Version       int    `json:"version"`
}

// CheckContract reports whether contractID is APPROVED for legalEntityID.
func (c *Client) CheckContract(ctx context.Context, tenantID, principalID, legalEntityID, contractID string) domain.ApprovalCheck {
	if c == nil {
		return domain.ApprovalCheck{Status: domain.ApprovalNotConfigured, Detail: "CONTRACT_LIFECYCLE_URL is not set; approval of the contract version was not checked"}
	}
	notChecked := func(why string) domain.ApprovalCheck {
		return domain.ApprovalCheck{Status: domain.ApprovalNotChecked, Detail: why}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/contracts/"+url.PathEscape(contractID), nil)
	if err != nil {
		return notChecked("approval check could not be built: " + err.Error())
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	req.Header.Set("X-Legal-Entity-Id", legalEntityID)
	resp, err := c.http.Do(req)
	if err != nil {
		return notChecked("contract service unreachable: " + err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return notChecked(fmt.Sprintf("contract service answered %d", resp.StatusCode))
	}
	var v contractView
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil || v.ContractID != contractID {
		return notChecked("contract service gave an answer that is not about this contract")
	}
	if v.LegalEntityID != "" && v.LegalEntityID != legalEntityID {
		return domain.ApprovalCheck{Status: domain.ApprovalRejected, Detail: "contract belongs to a different legal entity"}
	}
	ver := v.Version
	if v.Status != "APPROVED" {
		return domain.ApprovalCheck{Status: domain.ApprovalRejected, Detail: "contract status is " + v.Status + ", not APPROVED", Version: &ver}
	}
	return domain.ApprovalCheck{Status: domain.ApprovalVerified, Detail: "contract is APPROVED", Version: &ver}
}
