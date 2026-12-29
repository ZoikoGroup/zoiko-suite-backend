// AP-10 / AP-09 verification for an AuthorizationSourcePaymentAuthorization attempt.
//
// Wave 11a re-fetched the live AP-10 authorization and compared its ProposalFingerprint with the
// caller's. That proved the caller held a live approval, not that the attempt was the payment it
// approved (SPEC_DEVIATIONS A2, tracker PY-01). The authorization approves an AP-09 proposal: a
// paying account, currency, payment date and a set of items, each paying one payee. So this client
// now also reads that frozen proposal from payment-proposal-svc (the same two endpoints
// payment-run-svc reads at CreateRun), confirms it is still exactly the approved one, and returns
// the subject the authorization covers for the attempt's payee: the paying account, the currency,
// the payment date and the exact sum of that payee's active items. payment-run-svc pays one
// instruction per payee per authorization, so that sum is what one attempt may carry.
package clients

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"

	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
)

// ErrProposalServiceUnavailable: payment-proposal-svc did not answer usably. Fail closed.
var ErrProposalServiceUnavailable = errors.New("payment-proposal-svc unavailable")

// AP-10 and AP-09 encode their domain structs without json tags: the wire keys are the Go names.
type liveAuthorization struct {
	AuthorizationID     string `json:"AuthorizationID"`
	LegalEntityID       string `json:"LegalEntityID"`
	ProposalID          string `json:"ProposalID"`
	Status              string `json:"Status"`
	ProposalFingerprint string `json:"ProposalFingerprint"`
	Currency            string `json:"Currency"`
}

type getAuthorizationResponse struct {
	Authorization liveAuthorization `json:"authorization"`
}

type liveProposal struct {
	ProposalID           string    `json:"ProposalID"`
	LegalEntityID        string    `json:"LegalEntityID"`
	PayingBankAccountRef string    `json:"PayingBankAccountRef"`
	Currency             string    `json:"Currency"`
	PaymentDate          time.Time `json:"PaymentDate"`
	Status               string    `json:"Status"`
}

// liveProposalItem keeps NetAmount as the JSON number's own digits (json.Number), so the payee's
// total is summed exactly, never through a float64.
type liveProposalItem struct {
	PayeeRef  string      `json:"PayeeRef"`
	NetAmount json.Number `json:"NetAmount"`
	Currency  string      `json:"Currency"`
	IsActive  bool        `json:"IsActive"`
}

type getProposalResponse struct {
	Proposal liveProposal       `json:"proposal"`
	Items    []liveProposalItem `json:"items"`
}

type proposalFingerprintResponse struct {
	Status      string `json:"status"`
	Fingerprint string `json:"fingerprint"`
}

// AuthorizationClient is the narrow interface PrepareAttempt depends on for an
// AuthorizationSourcePaymentAuthorization attempt.
type AuthorizationClient interface {
	// AuthorizedSubject verifies the authorization (live, fingerprint equal) and returns what it
	// authorized for payeeRef. domain.ErrAuthorizationFingerprintMismatch means the authorization is
	// dead, the fingerprint differs, or the proposal behind it is no longer the approved one;
	// domain.ErrAuthorizedSubjectMismatch means the payee is not one it pays. Any other error is
	// "could not verify": fail closed.
	AuthorizedSubject(ctx context.Context, tenantID, principalID, authorizationID, fingerprint, payeeRef string) (*domain.AuthorizedSubject, error)
}

type AuthorizationHTTPClient struct {
	baseURL     string
	proposalURL string
	http        *http.Client
}

// NewAuthorizationHTTPClient reads AP-10 at baseURL and AP-09 at proposalURL.
func NewAuthorizationHTTPClient(baseURL, proposalURL string) *AuthorizationHTTPClient {
	return &AuthorizationHTTPClient{
		baseURL: strings.TrimRight(baseURL, "/"), proposalURL: strings.TrimRight(proposalURL, "/"),
		http: &http.Client{Timeout: 3 * time.Second},
	}
}

// getJSON GETs url with the tenant (and principal) headers. A 404 is reported as notFound so the
// caller decides what it means; any other non-200, transport or decode failure is unavailable.
func (c *AuthorizationHTTPClient) getJSON(ctx context.Context, u, tenantID, principalID string, out any, unavailable, notFound error) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return unavailable
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	if principalID != "" {
		req.Header.Set("X-Principal-Id", principalID)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return unavailable
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return notFound
	}
	if resp.StatusCode != http.StatusOK {
		return unavailable
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return unavailable
	}
	return nil
}

// AuthorizedSubject: see AuthorizationClient.
//
// Status check: payment-run-svc's real sequence is CreateRun (captures the fingerprint) ->
// LockPaymentRun (consumes the authorization, APPROVED->CONSUMED) -> SubmitPaymentRun (calls
// PrepareAttempt), so by the time this runs the authorization is legitimately CONSUMED. Only
// REJECTED/REVOKED/EXPIRED/INVALIDATED are a mismatch: each means the authorization is dead.
func (c *AuthorizationHTTPClient) AuthorizedSubject(ctx context.Context, tenantID, principalID, authorizationID, fingerprint, payeeRef string) (*domain.AuthorizedSubject, error) {
	var parsed getAuthorizationResponse
	if err := c.getJSON(ctx, c.baseURL+"/ap10/authorizations/"+url.PathEscape(authorizationID), tenantID, principalID, &parsed,
		domain.ErrAuthorizationServiceUnavailable, domain.ErrAuthorizationFingerprintMismatch); err != nil {
		return nil, err
	}
	live := parsed.Authorization
	switch live.Status {
	case "APPROVED", "CONSUMED":
	default:
		return nil, domain.ErrAuthorizationFingerprintMismatch
	}
	if live.ProposalFingerprint == "" || live.ProposalFingerprint != fingerprint || live.ProposalID == "" {
		return nil, domain.ErrAuthorizationFingerprintMismatch
	}

	base := c.proposalURL + "/ap09/proposals/" + url.PathEscape(live.ProposalID)
	var proposal getProposalResponse
	if err := c.getJSON(ctx, base, tenantID, principalID, &proposal, ErrProposalServiceUnavailable, domain.ErrAuthorizationFingerprintMismatch); err != nil {
		return nil, err
	}
	var fp proposalFingerprintResponse
	if err := c.getJSON(ctx, base+"/fingerprint", tenantID, principalID, &fp, ErrProposalServiceUnavailable, domain.ErrAuthorizationFingerprintMismatch); err != nil {
		return nil, err
	}
	p := proposal.Proposal
	// The proposal must still be exactly the subject AP-10 approved: frozen, its live fingerprint the
	// approved one, in the authorization's own legal entity.
	if p.Status != "FROZEN" || fp.Fingerprint != live.ProposalFingerprint || p.ProposalID != live.ProposalID ||
		p.LegalEntityID == "" || p.LegalEntityID != live.LegalEntityID {
		return nil, domain.ErrAuthorizationFingerprintMismatch
	}

	total := new(big.Rat)
	found := false
	for _, it := range proposal.Items {
		if !it.IsActive || it.PayeeRef != payeeRef {
			continue
		}
		n, ok := new(big.Rat).SetString(it.NetAmount.String())
		if !ok || n.Sign() <= 0 || !strings.EqualFold(it.Currency, p.Currency) {
			// An item this service cannot read exactly, or in another currency, is not a subject it
			// can vouch for.
			return nil, domain.ErrAuthorizedSubjectMismatch
		}
		total.Add(total, n)
		found = true
	}
	if !found {
		return nil, domain.ErrAuthorizedSubjectMismatch
	}
	return &domain.AuthorizedSubject{
		LegalEntityID: p.LegalEntityID, PayerAccountRef: p.PayingBankAccountRef, PayeeRef: payeeRef,
		Amount: domain.Decimal(domain.CanonicalAmount(total)), Currency: p.Currency,
		ExecutionDate: p.PaymentDate.UTC().Format(time.DateOnly),
	}, nil
}
