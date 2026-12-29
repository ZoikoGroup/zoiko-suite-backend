// Package ledger provides a read-only client against general-ledger-svc,
// used to verify that a journal a caller claims reconciles a bank statement
// line is real, FINALIZED, belongs to the right legal entity, and matches
// the statement line's amount.
//
// The tenant scope is passed via the X-Tenant-Id header (the same
// gateway-auth-svc convention every service in this platform trusts) and
// the journal ID is passed as a path segment, path-escaped defensively —
// never interpolated into a query string. That sidesteps the query-string
// injection smell entirely rather than relying on the caller's IDs always
// happening to be valid UUIDs.
package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"time"

	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

var (
	// ErrJournalNotFound means general-ledger-svc was reached and answered
	// that no journal exists with the given ID (under the given tenant).
	ErrJournalNotFound = errors.New("journal not found")
	// ErrUnavailable means general-ledger-svc could not be reached or
	// returned an unexpected status — callers must fail closed, never treat
	// this as "no matching journal."
	ErrUnavailable = errors.New("general-ledger-svc unavailable")
)

// JournalLine mirrors the subset of general-ledger-svc's JournalLine fields
// needed to compute a journal's movement on a given account.
//
// AccountCode is what makes direction knowable and was previously not read at
// all — without it every line looks alike and only magnitudes can be
// compared.
type JournalLine struct {
	AccountCode string `json:"account_code"`
	// Exact (BR-01). general-ledger-svc writes its amounts as JSON numbers with
	// every decimal place (up to 12); decoding them into float64 lost digits.
	DebitAmount  exact.Decimal `json:"debit_amount"`
	CreditAmount exact.Decimal `json:"credit_amount"`
}

// Journal mirrors the subset of general-ledger-svc's JournalWithLines fields
// needed for reconciliation verification.
type Journal struct {
	JournalID     string        `json:"journal_id"`
	TenantID      string        `json:"tenant_id"`
	LegalEntityID string        `json:"legal_entity_id"`
	Status        string        `json:"status"`
	Lines         []JournalLine `json:"lines"`
}

// CashMovement returns the journal's SIGNED net movement on accountCode,
// exactly: positive for money into the account (a net debit to it), negative
// for money out (a net credit). The second return is false when the journal
// does not touch that account at all, which is not the same as a movement of
// zero — one means "this journal has nothing to do with this bank account",
// the other means "it nets to nothing", and a caller must be able to tell
// them apart.
//
// Exact, not cents (BR-01). The previous CashMovementCents rounded each side
// to hundredths through float64, which dropped the third decimal of a
// BHD/KWD/OMR amount and could not tell one cent apart near 1e14, so amounts
// that differ were declared equal. This comparison decides whether money is
// declared reconciled.
//
// This replaces NetAmount (before CashMovementCents), which summed one side
// of the journal and so was always positive — carrying no direction
// whatsoever. Comparing its magnitude to a statement line's magnitude meant a
// 500.00 payment OUT reconciled cleanly against a journal that moved 500.00 IN.
func (j Journal) CashMovement(accountCode string) (*big.Rat, bool) {
	moved := new(big.Rat)
	var touched bool
	for _, l := range j.Lines {
		if l.AccountCode != accountCode {
			continue
		}
		touched = true
		moved.Add(moved, l.DebitAmount.Rat())
		moved.Sub(moved, l.CreditAmount.Rat())
	}
	return moved, touched
}

// Client is the narrow interface the handler depends on.
type Client interface {
	GetJournal(ctx context.Context, tenantID, journalID string) (*Journal, error)
}

// HTTPClient implements Client against a real general-ledger-svc instance.
type HTTPClient struct {
	baseURL string
	http    *http.Client
}

// NewHTTPClient constructs an HTTPClient bound to baseURL, e.g.
// "http://general-ledger-svc:8098" (no trailing slash).
func NewHTTPClient(baseURL string) *HTTPClient {
	return &HTTPClient{
		baseURL: baseURL,
		http:    &http.Client{Timeout: 3 * time.Second, Transport: newRetryTransport()},
	}
}

// GetJournal fetches a single journal by ID, scoped to tenantID via the
// X-Tenant-Id header. Returns ErrJournalNotFound for a 404, ErrUnavailable
// for anything else that isn't a clean 200.
func (c *HTTPClient) GetJournal(ctx context.Context, tenantID, journalID string) (*Journal, error) {
	reqURL := fmt.Sprintf("%s/v1/journals/%s", c.baseURL, url.PathEscape(journalID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: build request: %v", ErrUnavailable, err)
	}
	req.Header.Set("X-Tenant-Id", tenantID)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrJournalNotFound
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("%w: status %d: %s", ErrUnavailable, resp.StatusCode, body)
	}

	var j Journal
	if err := json.NewDecoder(resp.Body).Decode(&j); err != nil {
		return nil, fmt.Errorf("%w: decode: %v", ErrUnavailable, err)
	}
	return &j, nil
}
