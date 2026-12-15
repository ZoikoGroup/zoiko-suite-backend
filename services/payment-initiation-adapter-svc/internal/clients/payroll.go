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

// ErrPayrollFingerprintUnavailable is VerifyInstructionFingerprint's analogue of
// ErrTransferFingerprintUnavailable: any network error, non-200 response or decode failure.
var ErrPayrollFingerprintUnavailable = errors.New("payroll-run-svc instruction fingerprint lookup unavailable")

// PayrollClient verifies a WFP-07 payroll payment instruction against payroll-run-svc's live
// record rather than trusting the caller-supplied fingerprint, and returns the approved subject
// (tracker PY-01) so PrepareAttempt can compare the attempt with it.
type PayrollClient interface {
	AuthorizedInstructionSubject(ctx context.Context, tenantID, instructionID, fingerprint string) (*domain.AuthorizedSubject, error)
}

type PayrollHTTPClient struct {
	baseURL string
	http    *http.Client
}

func NewPayrollHTTPClient(baseURL string) *PayrollHTTPClient {
	return &PayrollHTTPClient{baseURL: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: 3 * time.Second}}
}

// AuthorizedInstructionSubject requires the instruction to be APPROVED (payroll-run-svc moves it to
// SUBMITTED_TO_BANKING before it calls the adapter, and a retry of the same attempt arrives in that
// state too) and its approved fingerprint to equal the supplied one. Anything else is a mismatch
// regardless of whether the strings happen to match: the instruction moved on, or was never approved.
// payroll-run-svc returns the subject only while the instruction still hashes to its approved
// fingerprint, so the subject returned is the approved one. A response without it (a
// payroll-run-svc build from before PY-01) is unavailable, never a pass.
func (c *PayrollHTTPClient) AuthorizedInstructionSubject(ctx context.Context, tenantID, instructionID, fingerprint string) (*domain.AuthorizedSubject, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.baseURL+"/v1/payroll/wfp/payment-instructions/"+url.PathEscape(instructionID)+"/fingerprint", nil)
	if err != nil {
		return nil, ErrPayrollFingerprintUnavailable
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, ErrPayrollFingerprintUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, domain.ErrPayrollFingerprintMismatch
	}
	if resp.StatusCode != http.StatusOK {
		return nil, ErrPayrollFingerprintUnavailable
	}
	var live struct {
		State       string `json:"state"`
		Fingerprint string `json:"fingerprint"`
		Subject     *struct {
			LegalEntityID   string `json:"legal_entity_id"`
			PayerAccountRef string `json:"payer_account_ref"`
			PayeeRef        string `json:"payee_ref"`
			Amount          string `json:"amount"`
			Currency        string `json:"currency"`
			ValueDate       string `json:"value_date"`
		} `json:"subject"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&live); err != nil {
		return nil, ErrPayrollFingerprintUnavailable
	}
	if live.State != "SUBMITTED_TO_BANKING" && live.State != "APPROVED" {
		return nil, domain.ErrPayrollFingerprintMismatch
	}
	if live.Fingerprint == "" || live.Fingerprint != fingerprint {
		return nil, domain.ErrPayrollFingerprintMismatch
	}
	s := live.Subject
	if s == nil || s.LegalEntityID == "" || s.PayerAccountRef == "" || s.PayeeRef == "" || s.Amount == "" || s.Currency == "" || s.ValueDate == "" {
		return nil, ErrPayrollFingerprintUnavailable
	}
	return &domain.AuthorizedSubject{
		LegalEntityID: s.LegalEntityID, PayerAccountRef: s.PayerAccountRef, PayeeRef: s.PayeeRef,
		Amount: domain.Decimal(s.Amount), Currency: s.Currency, ExecutionDate: s.ValueDate,
	}, nil
}
