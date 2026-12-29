// BNK-09's outbound HTTP clients: payment-initiation-adapter-svc (BNK-06),
// general-ledger-svc, and intercompany-accounting-svc. Kept in their own
// file/struct rather than folded into the existing wide Clients (AP/AR/
// obligations) — this capability's dependencies are read-write execution
// calls with idempotency semantics, a different shape from the read-only
// aggregation calls Clients already makes.
package clients

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
)

type TransferClients struct {
	paymentAdapterURL   string
	ledgerURL           string
	intercompanyURL     string
	accountingPeriodURL string
	http                *http.Client
	log                 *zap.Logger

	// workload is how a return's correction reaches general-ledger-svc and intercompany-accounting-svc as treasury's
	// own workload (TR-05d4c, WithWorkloadIdentity); nil forwards the person's principal (the interim).
	workload *workloadRoute
}

// NewTransferClients: accountingPeriodURL is accounting-period-svc (REF-05, TR-16b); empty refuses every
// cross-entity journal (the period cannot be resolved), never posts one to a guessed period.
func NewTransferClients(paymentAdapterURL, ledgerURL, intercompanyURL, accountingPeriodURL string, log *zap.Logger) *TransferClients {
	return &TransferClients{
		paymentAdapterURL:   paymentAdapterURL,
		ledgerURL:           ledgerURL,
		intercompanyURL:     intercompanyURL,
		accountingPeriodURL: accountingPeriodURL,
		http:                &http.Client{Timeout: 5 * time.Second},
		log:                 log,
	}
}

// payment-initiation-adapter-svc's domain.PrepareAttemptRequest/
// PaymentInitiationAttempt carry no json tags, so encoding/json falls
// back to the exported Go field name verbatim as the wire key —
// reproduced here field-for-field rather than guessing a snake_case shape
// that wouldn't decode on the other side.
type prepareAttemptRequest struct {
	LegalEntityID            string
	SourceReference          string
	AuthorizationFingerprint string
	// AuthorizationID/AuthorizationSource (Wave 11b): identify this as a
	// BNK-09-originated fingerprint so payment-initiation-adapter-svc's
	// PrepareAttempt re-fetches and compares it against treasury-svc's
	// own GetTreasuryTransferFingerprint, instead of the AuthorizationSourcePaymentAuthorization
	// path (which would look for it in payment-authorization-svc) or
	// leaving it unverified.
	AuthorizationID      string
	AuthorizationSource  string
	PayerAccountRef      string
	PayeeRef             string
	Amount               domain.Decimal
	Currency             string
	ExecutionDate        time.Time
	PaymentReference     string
	PayerAccountVerified bool
	IdempotencyKey       string
}

// authorizationSourceTreasury must match payment-initiation-adapter-svc's
// domain.AuthorizationSourceTreasury exactly — the two services aren't
// sharing a Go package, so this is reproduced as a literal rather than an
// import, same posture as this file's own comment on prepareAttemptRequest's
// field names having no json tags to keep in sync by hand.
const authorizationSourceTreasury = "TREASURY_SVC"

type paymentInitiationAttempt struct {
	AttemptID       string
	Status          string
	RejectionReason string
}

// SubmitTreasuryPayment is BNK-09's real call to BNK-06: prepare an
// attempt (idempotent on transferID as the idempotency key — a resumed
// ExecuteTreasuryTransfer reuses the same key and gets the same attempt
// back rather than a second one), then submit it. Returns the resulting
// AttemptID once the attempt is durably SUBMITTED, or a sentinel error —
// PENDING_UNKNOWN and REJECTED_BEFORE_SUBMISSION are both surfaced as
// errors, since neither is a safe state for the caller to treat as done.
//
// paymentKey is domain.TransferPaymentKey(transferID, generation) (TR-06):
// the transfer id for its first payment, "<transfer_id>:<n>" for the
// payment of its n-th submission. It is the idempotency key, the
// authorization id (BNK-06 checks the fingerprint at
// /transfers/{paymentKey}/fingerprint) and, prefixed, the source reference
// BNK-07 reports back, so a resubmission is a new payment while a retry of
// the same submission gets the same attempt back.
//
// TR-15: executionDate is the transfer's approved value date (or today for
// a transfer created before TR-15); BNK-06 binds the attempt to it.
func (c *TransferClients) SubmitTreasuryPayment(ctx context.Context, tenantID, principalID, correlationID, legalEntityID, paymentKey, payerAccountRef, payeeRef, fingerprint string, amount domain.Decimal, currency string, executionDate time.Time) (string, error) {
	body, err := json.Marshal(prepareAttemptRequest{
		LegalEntityID: legalEntityID, SourceReference: "treasury-transfer:" + paymentKey,
		AuthorizationFingerprint: fingerprint, AuthorizationID: paymentKey, AuthorizationSource: authorizationSourceTreasury,
		PayerAccountRef: payerAccountRef, PayeeRef: payeeRef, Amount: amount, Currency: currency,
		ExecutionDate: executionDate, PaymentReference: "Treasury transfer " + paymentKey,
		PayerAccountVerified: true, IdempotencyKey: paymentKey,
	})
	if err != nil {
		return "", err
	}
	var attempt paymentInitiationAttempt
	if err := c.doJSON(ctx, http.MethodPost, c.paymentAdapterURL+"/bnk06/attempts/", tenantID, principalID, correlationID, body, &attempt); err != nil {
		c.log.Error("payment-initiation-adapter-svc PrepareAttempt failed", zap.Error(err))
		// Only the prepare call: no attempt exists yet, so a 4xx is BNK-06's
		// answer about this payment. A 4xx from the submit call below can be
		// a concurrent retry's race; a retry of Execute gets that attempt back.
		if se, refused := refusedByAdapter(err); refused {
			return "", fmt.Errorf("%w: %d %s %s", domain.ErrPaymentRefused, se.status, se.code, se.message)
		}
		return "", domain.ErrPaymentAdapterUnavailable
	}

	if attempt.Status == "PREPARED" {
		var submitted paymentInitiationAttempt
		if err := c.doJSON(ctx, http.MethodPost, c.paymentAdapterURL+"/bnk06/attempts/"+attempt.AttemptID+"/submit", tenantID, principalID, correlationID, nil, &submitted); err != nil {
			c.log.Error("payment-initiation-adapter-svc SubmitAttempt failed", zap.Error(err))
			return "", domain.ErrPaymentAdapterUnavailable
		}
		attempt = submitted
	}

	switch attempt.Status {
	case "SUBMITTED":
		return attempt.AttemptID, nil
	case "REJECTED_BEFORE_SUBMISSION":
		return "", domain.ErrPaymentRejected
	default:
		// PENDING_UNKNOWN (or anything else unexpected): the network call
		// to the provider is in an unresolved state — not safe to treat as
		// submitted, but also not a hard failure to retry blindly. Surface
		// as unavailable so ExecuteTreasuryTransfer's caller can decide
		// whether to poll/retry rather than silently completing.
		return "", domain.ErrPaymentAdapterUnavailable
	}
}

// postingEventLine uses MappingKey rather than AccountCode: treasury-svc
// doesn't own a chart-of-accounts, so it declares the semantic mapping
// key and lets general-ledger-svc's own account-mappings table resolve
// the real account code — the same separation of concerns the doc
// requires ("never writes the GL directly"). This requires
// TREASURY_TRANSFER_SOURCE/TREASURY_TRANSFER_TARGET mapping keys to be
// configured in general-ledger-svc; documented here as the honest
// deployment prerequisite rather than a fabricated account code.
type postingEventLine struct {
	MappingKey   string         `json:"mapping_key"`
	DebitAmount  domain.Decimal `json:"debit_amount,omitempty"`
	CreditAmount domain.Decimal `json:"credit_amount,omitempty"`
}

// postAccountingEventRequest is general-ledger-svc's PostAccountingEventRequest. TransactionCurrency, DocumentDate
// and PostingDate are required there (400 missing_field without them); until TR-16b they were not sent, so every
// cross-entity journal was refused and reported as general-ledger-svc unavailable.
type postAccountingEventRequest struct {
	LegalEntityID       string             `json:"legal_entity_id"`
	FiscalPeriod        string             `json:"fiscal_period"`
	Description         string             `json:"description"`
	SourceEventID       string             `json:"source_event_id"`
	CorrelationID       string             `json:"correlation_id"`
	Lines               []postingEventLine `json:"lines"`
	TransactionCurrency string             `json:"transaction_currency"`
	DocumentDate        string             `json:"document_date"`
	PostingDate         string             `json:"posting_date"`

	// Lineage is sent only by treasury's workload (TR-05b2): general-ledger-svc refuses it from a person.
	Lineage *domain.PostingLineage `json:"lineage,omitempty"`
}

type postingExecutionResponse struct {
	JournalID *string `json:"journal_id"`
	Status    string  `json:"status"`
}

// PostTreasuryTransferJournal is BNK-09's cross-entity call into
// general-ledger-svc, using the transfer_id as SourceEventID —
// general-ledger-svc's own (tenant_id, source_event_id) uniqueness makes
// a resumed ExecuteTreasuryTransfer's re-post return the prior execution
// rather than posting twice. period is REF-05's (TR-16b); the document and
// posting date are its date. general-ledger-svc's refusal of that period is
// ErrAccountingPeriodNotOpen, not "unavailable": retrying will not help.
//
// TR-05b2 (B50): for a tenant on treasury's workload it goes to general-ledger-svc's workload port with lineage (which
// is then required) and no person's principal; a refusal there is ErrTransferLedgerRefused, and an envelope that
// cannot be had is the workload identity's error, never a forwarded request. A forwarded request is unchanged (no
// lineage).
func (c *TransferClients) PostTreasuryTransferJournal(ctx context.Context, tenantID, principalID, correlationID, legalEntityID string, period domain.PostingPeriod, transferID string, amount domain.Decimal, currency string, lineage *domain.PostingLineage) (string, error) {
	workload := c.TransferPostingIdentity(tenantID) == domain.CorrectionIdentityWorkload
	switch {
	case !workload:
		lineage = nil
	case lineage == nil:
		return "", fmt.Errorf("%w: treasury's workload posts a transfer's journal only with its lineage", domain.ErrTransferLineageInvalid)
	}
	body, err := json.Marshal(postAccountingEventRequest{
		LegalEntityID: legalEntityID, FiscalPeriod: period.Key,
		Description:   "Treasury transfer " + transferID,
		SourceEventID: transferID, CorrelationID: correlationID,
		Lines: []postingEventLine{
			{MappingKey: "TREASURY_TRANSFER_SOURCE", CreditAmount: amount},
			{MappingKey: "TREASURY_TRANSFER_TARGET", DebitAmount: amount},
		},
		TransactionCurrency: currency, DocumentDate: period.Date, PostingDate: period.Date, Lineage: lineage,
	})
	if err != nil {
		return "", err
	}
	var resp postingExecutionResponse
	if err := c.serviceCall(ctx, "transfer journal", AudienceLedger, http.MethodPost, "/v1/postings/events", tenantID, principalID, correlationID, body, &resp); err != nil {
		if refused := glPeriodRefusal(err); refused != nil {
			return "", refused
		}
		if err := c.transferRefusal(workload, domain.ErrTransferLedgerRefused, "posting the transfer's journal", err); err != nil {
			return "", err
		}
		c.log.Error("general-ledger-svc PostAccountingEvent failed", zap.Error(err))
		return "", domain.ErrGLServiceUnavailable
	}
	if resp.JournalID == nil {
		c.log.Error("general-ledger-svc PostAccountingEvent returned no journal_id", zap.String("status", resp.Status))
		return "", domain.ErrGLServiceUnavailable
	}
	return *resp.JournalID, nil
}

type createIntercompanyEntryRequest struct {
	SourceLegalEntityID string         `json:"source_legal_entity_id"`
	TargetLegalEntityID string         `json:"target_legal_entity_id"`
	SourceJournalID     string         `json:"source_journal_id"`
	Amount              domain.Decimal `json:"amount"`
	CurrencyCode        string         `json:"currency_code"`
}

type intercompanyEntry struct {
	IntercompanyEntryID string `json:"intercompany_entry_id"`
}

// PairTreasuryTransferIntercompany calls intercompany-accounting-svc with
// the journal_id PostTreasuryTransferJournal just produced —
// intercompany-accounting-svc dedupes on source_journal_id, so a resumed
// call is safe to repeat. TR-05b2 (B50): for a tenant on treasury's workload it goes to intercompany-accounting-svc's
// workload port (which checks the journal and both entities itself); a refusal there is ErrTransferIntercompanyRefused.
func (c *TransferClients) PairTreasuryTransferIntercompany(ctx context.Context, tenantID, principalID, correlationID, sourceLegalEntityID, targetLegalEntityID, sourceJournalID string, amount domain.Decimal, currencyCode string) (string, error) {
	body, err := json.Marshal(createIntercompanyEntryRequest{
		SourceLegalEntityID: sourceLegalEntityID, TargetLegalEntityID: targetLegalEntityID,
		SourceJournalID: sourceJournalID, Amount: amount, CurrencyCode: currencyCode,
	})
	if err != nil {
		return "", err
	}
	var entry intercompanyEntry
	if err := c.serviceCall(ctx, "transfer intercompany pair", AudienceIntercompany, http.MethodPost, "/v1/intercompany/entries", tenantID, principalID, correlationID, body, &entry); err != nil {
		workload := c.TransferPostingIdentity(tenantID) == domain.CorrectionIdentityWorkload
		if err := c.transferRefusal(workload, domain.ErrTransferIntercompanyRefused, "pairing the transfer's journal", err); err != nil {
			return "", err
		}
		c.log.Error("intercompany-accounting-svc CreateEntry failed", zap.Error(err))
		return "", domain.ErrIntercompanyServiceUnavailable
	}
	if entry.IntercompanyEntryID == "" {
		return "", domain.ErrIntercompanyServiceUnavailable
	}
	return entry.IntercompanyEntryID, nil
}

// transferRefusal is err as a transfer call's definitive answer, nil when it is an outage: the workload identity's own
// error as it is, and for the workload a receiving service's refusal (a 4xx other than a timeout or rate limit) as
// refused, naming its status and code. A forwarded call keeps its interim reading (TR-16b): only a period refusal is
// told apart.
func (c *TransferClients) transferRefusal(workload bool, refused error, step string, err error) error {
	if identityErr(err) {
		return err
	}
	if se, ok := refusedByAdapter(err); ok && workload {
		c.log.Error("a transfer call sent as treasury's workload was refused", zap.String("step", step),
			zap.Int("status", se.status), zap.String("code", se.code))
		return fmt.Errorf("%w: %s: %d %s %s", refused, step, se.status, se.code, se.message)
	}
	return nil
}

// doJSON is the shared request/response plumbing for all three BNK-09
// outbound calls: POST with the standard identity headers, any non-2xx
// status treated as failure, response decoded into out.
func (c *TransferClients) doJSON(ctx context.Context, method, url, tenantID, principalID, correlationID string, body []byte, out interface{}) error {
	var bodyReader *bytes.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	} else {
		bodyReader = bytes.NewReader([]byte{})
	}
	req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	req.Header.Set("X-Correlation-ID", correlationID)
	return readAnswer(c.http, req, out)
}

// statusError is a non-2xx answer from a downstream service.
type statusError struct {
	status        int
	code, message string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("unexpected status %d %s %s", e.status, e.code, e.message)
}

// refusedByAdapter reports whether err is BNK-06's definitive refusal of
// the request (a 4xx other than a timeout or rate limit), as opposed to a
// failure a retry can get past. TR-07: a refusal was reported as the
// adapter being unavailable, so the caller retried an amount or attempt
// BNK-06 would never take.
func refusedByAdapter(err error) (*statusError, bool) {
	var se *statusError
	if !errors.As(err, &se) || se.status < 400 || se.status >= 500 || se.status == http.StatusRequestTimeout || se.status == http.StatusTooManyRequests {
		return nil, false
	}
	return se, true
}
