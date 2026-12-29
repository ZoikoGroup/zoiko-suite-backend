package clients

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
)

// ErrRefundSubjectUnavailable: accounts-receivable-svc did not answer usably. Fail closed.
var ErrRefundSubjectUnavailable = errors.New("accounts-receivable-svc refund subject lookup unavailable")

// ReceivablesClient verifies an AR-10 customer refund (AuthorizationSourceReceivables, tracker
// PY-01). Before, accounts-receivable-svc sent no authorization source at all and the adapter
// checked nothing. A refund's approval binds a hash of its receipt, amount, currency, verified
// destination and payer account (AR-10's RefundBinding); the attempt's fingerprint is that approved
// hash, and the subject returned is the refund's own, served only while it still hashes to it.
type ReceivablesClient interface {
	AuthorizedRefundSubject(ctx context.Context, tenantID, principalID, refundID, fingerprint string) (*domain.AuthorizedSubject, error)
}

type ReceivablesHTTPClient struct {
	baseURL string
	http    *http.Client
}

func NewReceivablesHTTPClient(baseURL string) *ReceivablesHTTPClient {
	return &ReceivablesHTTPClient{baseURL: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: 3 * time.Second}}
}

// AuthorizedRefundSubject requires the refund to be SUBMITTED (accounts-receivable-svc moves it there
// under its row lock before it prepares the attempt) or UNKNOWN (its reconciliation re-prepares the
// same attempt, idempotently, to recover a lost attempt id), and its approved hash to equal the
// supplied fingerprint. Any other state is a mismatch: the refund was never released for payment,
// or it already finished.
func (c *ReceivablesHTTPClient) AuthorizedRefundSubject(ctx context.Context, tenantID, principalID, refundID, fingerprint string) (*domain.AuthorizedSubject, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.baseURL+"/internal/v1/ar10/getRefundPaymentSubject?refund_id="+url.QueryEscape(refundID), nil)
	if err != nil {
		return nil, ErrRefundSubjectUnavailable
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, ErrRefundSubjectUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusBadRequest {
		return nil, domain.ErrRefundFingerprintMismatch
	}
	if resp.StatusCode != http.StatusOK {
		return nil, ErrRefundSubjectUnavailable
	}
	var live struct {
		RefundID     string `json:"refund_id"`
		State        string `json:"state"`
		ApprovedHash string `json:"approved_hash"`
		Subject      *struct {
			LegalEntityID   string `json:"legal_entity_id"`
			PayerAccountRef string `json:"payer_account_ref"`
			PayeeRef        string `json:"payee_ref"`
			Amount          string `json:"amount"`
			Currency        string `json:"currency"`
		} `json:"subject"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&live); err != nil {
		return nil, ErrRefundSubjectUnavailable
	}
	if live.RefundID != refundID || (live.State != "SUBMITTED" && live.State != "UNKNOWN") {
		return nil, domain.ErrRefundFingerprintMismatch
	}
	if live.ApprovedHash == "" || live.ApprovedHash != fingerprint || live.Subject == nil {
		return nil, domain.ErrRefundFingerprintMismatch
	}
	s := live.Subject
	if s.LegalEntityID == "" || s.PayerAccountRef == "" || s.PayeeRef == "" || s.Amount == "" || s.Currency == "" {
		return nil, ErrRefundSubjectUnavailable
	}
	return &domain.AuthorizedSubject{
		LegalEntityID: s.LegalEntityID, PayerAccountRef: s.PayerAccountRef, PayeeRef: s.PayeeRef,
		Amount: domain.Decimal(s.Amount), Currency: s.Currency,
	}, nil
}
