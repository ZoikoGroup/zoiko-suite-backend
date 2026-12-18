// Package clients holds payment-initiation-adapter-svc's narrow,
// fail-closed HTTP clients to peer services — same shape as
// banking-connector-svc's internal/clients/bankaccount.go and
// workflow-svc's internal/documentvault: an interface, a short-timeout
// http.Client, sentinel errors, no silent success on a transport/decode
// failure.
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

// ErrPayerAccountUnavailable is returned on any network error, non-200
// response, or a tenant mismatch — fail closed, PrepareAttempt must
// never treat this as "the account is fine."
var ErrPayerAccountUnavailable = errors.New("treasury-svc payer account lookup unavailable")

// ErrPayerAccountNotEligible is returned when the account resolves but
// isn't eligible to be a payment source: not ACTIVE, or ownership never
// verified.
var ErrPayerAccountNotEligible = errors.New("payer account is not ACTIVE and ownership-verified")

// ErrTransferFingerprintUnavailable (Wave 11b) is VerifyTransferFingerprint's
// analogue of ErrPayerAccountUnavailable above — any network error,
// non-200 response, or decode failure fetching the live fingerprint.
var ErrTransferFingerprintUnavailable = errors.New("treasury-svc transfer fingerprint lookup unavailable")

type payerAccountRef struct {
	BankAccountID       string `json:"bank_account_id"`
	TenantID            string `json:"tenant_id"`
	LegalEntityID       string `json:"legal_entity_id"`
	AccountStatus       string `json:"account_status"`
	IsOwnershipVerified bool   `json:"is_ownership_verified"`
}

// TreasuryClient is the narrow interface PrepareAttempt depends on to
// verify PayerAccountRef against treasury-svc's real BNK-01 record,
// rather than trusting the caller-supplied PayerAccountVerified flag —
// see domain.go's own doc comment on why that flag alone isn't a real
// check. VerifyTransferFingerprint (Wave 11b) is the BNK-09 analogue of
// clients/authorization.go's VerifyFingerprint, against the same
// treasury-svc dependency this client already has.
//
// VerifyPayerAccount also requires the account to belong to legalEntityID (tracker PY-01): an
// ACTIVE, verified account of another legal entity in the same tenant is not this payment's payer.
//
// AuthorizedTransferSubject (tracker PY-01) replaces the fingerprint-only check: it returns what the
// approved transfer pays (source account, target account, exact amount, currency) so PrepareAttempt
// can compare the attempt with it.
type TreasuryClient interface {
	VerifyPayerAccount(ctx context.Context, tenantID, legalEntityID, bankAccountID, principalID, correlationID string) error
	AuthorizedTransferSubject(ctx context.Context, tenantID, transferID, fingerprint string) (*domain.AuthorizedSubject, error)
}

type liveTreasuryTransferFingerprint struct {
	TransferID          string `json:"transfer_id"`
	Status              string `json:"status"`
	Fingerprint         string `json:"fingerprint"`
	SourceBankAccountID string `json:"source_bank_account_id"`
	TargetBankAccountID string `json:"target_bank_account_id"`
	Amount              string `json:"amount"`
	CurrencyCode        string `json:"currency_code"`
	// ValueDate (treasury TR-15) is the approved value date, YYYY-MM-DD,
	// or empty for a transfer created before treasury bound one.
	ValueDate string `json:"value_date"`

	// IsCrossEntity (XC-16) decides which status the transfer is sent
	// from: AUTHORIZED for a cross-entity transfer (its second control),
	// APPROVED for a same-entity one. nil (a treasury that does not say)
	// is an unreadable answer, never a guess.
	IsCrossEntity *bool `json:"is_cross_entity"`
}

// treasuryExecutableStatus is the one status treasury sends a transfer to
// BNK-06 from (treasury ExecuteTreasuryTransfer): a cross-entity transfer
// only once AUTHORIZED, a same-entity transfer from APPROVED.
func treasuryExecutableStatus(isCrossEntity bool) string {
	if isCrossEntity {
		return "AUTHORIZED"
	}
	return "APPROVED"
}

type TreasuryHTTPClient struct {
	baseURL string
	http    *http.Client
}

func NewTreasuryHTTPClient(baseURL string) *TreasuryHTTPClient {
	return &TreasuryHTTPClient{baseURL: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: 3 * time.Second}}
}

func (c *TreasuryHTTPClient) VerifyPayerAccount(ctx context.Context, tenantID, legalEntityID, bankAccountID, principalID, correlationID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/treasury/accounts/"+url.PathEscape(bankAccountID), nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	req.Header.Set("X-Correlation-ID", correlationID)

	resp, err := c.http.Do(req)
	if err != nil {
		return ErrPayerAccountUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return ErrPayerAccountUnavailable
	}
	var ref payerAccountRef
	if err := json.NewDecoder(resp.Body).Decode(&ref); err != nil {
		return ErrPayerAccountUnavailable
	}
	if ref.TenantID != tenantID || ref.LegalEntityID == "" || ref.LegalEntityID != legalEntityID {
		return ErrPayerAccountNotEligible
	}
	if ref.AccountStatus != "ACTIVE" || !ref.IsOwnershipVerified {
		return ErrPayerAccountNotEligible
	}
	return nil
}

// AuthorizedTransferSubject fetches the live fingerprint for a BNK-09 treasury transfer, compares it
// against the caller-supplied one (Wave 11b), and returns the transfer's protected subject from the
// same response (tracker PY-01). treasury-svc computes that fingerprint from these very fields, so
// they are the approved ones. A response without them (a treasury-svc build from before PY-01) is
// unavailable, never a pass.
//
// Status check: SubmitTreasuryPayment computes the fingerprint from the
// transfer while it is still APPROVED (MarkTransferSubmitted runs only
// after this call returns — see treasury-svc's ExecuteTreasuryTransfer),
// so APPROVED is the only live status a legitimate comparison happens
// against; anything else means the transfer moved on (or never was
// approved) and this attempt must not proceed regardless of whether the
// fingerprint string still happens to match.
func (c *TreasuryHTTPClient) AuthorizedTransferSubject(ctx context.Context, tenantID, transferID, fingerprint string) (*domain.AuthorizedSubject, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/treasury/transfers/"+url.PathEscape(transferID)+"/fingerprint", nil)
	if err != nil {
		return nil, ErrTransferFingerprintUnavailable
	}
	req.Header.Set("X-Tenant-Id", tenantID)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, ErrTransferFingerprintUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, ErrTransferFingerprintUnavailable
	}
	var live liveTreasuryTransferFingerprint
	if err := json.NewDecoder(resp.Body).Decode(&live); err != nil {
		return nil, ErrTransferFingerprintUnavailable
	}
	if live.IsCrossEntity == nil {
		return nil, ErrTransferFingerprintUnavailable
	}
	// XC-16: before, only APPROVED was accepted, so every cross-entity
	// transfer (sent from AUTHORIZED) was refused, while a cross-entity
	// transfer that was only APPROVED would have been accepted by a direct
	// call, skipping its authorization.
	if live.Status != treasuryExecutableStatus(*live.IsCrossEntity) {
		return nil, domain.ErrTreasuryFingerprintMismatch
	}
	if live.Fingerprint == "" || live.Fingerprint != fingerprint {
		return nil, domain.ErrTreasuryFingerprintMismatch
	}
	if live.SourceBankAccountID == "" || live.TargetBankAccountID == "" || live.Amount == "" || live.CurrencyCode == "" {
		return nil, ErrTransferFingerprintUnavailable
	}
	// Treasury TR-15: the approved value date binds the execution date. A
	// value that is not a date is an unreadable answer, never "no date".
	if live.ValueDate != "" {
		if _, err := time.Parse(time.DateOnly, live.ValueDate); err != nil {
			return nil, ErrTransferFingerprintUnavailable
		}
	}
	return &domain.AuthorizedSubject{
		PayerAccountRef: live.SourceBankAccountID, PayeeRef: live.TargetBankAccountID,
		Amount: domain.Decimal(live.Amount), Currency: live.CurrencyCode,
		ExecutionDate: live.ValueDate,
	}, nil
}
