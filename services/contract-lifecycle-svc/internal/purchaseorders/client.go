// Package purchaseorders reads, from purchase-order-svc, the supplier-side
// position of a set of contracts: orders placed under them and how far receipt
// and invoicing have got. It only reads; orders are created and progressed in
// that service.
package purchaseorders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
)

// ErrUnavailable means the answer could not be had: the service was
// unreachable, refused this caller, or returned something unexpected.
var ErrUnavailable = errors.New("purchase order service unavailable")

// MaxContractIDs is the most ids one call may ask about (the service's own bound).
const MaxContractIDs = 200

type Client struct {
	baseURL string
	http    *http.Client
}

func NewClient(baseURL string) *Client {
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: 5 * time.Second}}
}

type wireRollup struct {
	ContractID         string `json:"contract_id"`
	Pending            int    `json:"pending_orders"`
	Issued             int    `json:"issued_orders"`
	OnHold             int    `json:"on_hold_orders"`
	IssuedWithoutLines int    `json:"issued_orders_without_lines"`
	Lines              int    `json:"lines"`
	LinesFullyReceived int    `json:"lines_fully_received"`
	LinesPartReceived  int    `json:"lines_with_receipt"`
	LinesFullyInvoiced int    `json:"lines_fully_invoiced"`
	LinesPartInvoiced  int    `json:"lines_with_invoice"`
	ReceiptStatus      string `json:"receipt_status"`
	InvoiceStatus      string `json:"invoice_status"`
}

// Rollup returns the supplier position of each contract asked about. Every id
// asked about is present in the result: a contract with no order comes back as
// NO_ORDERS, so the caller never has to read absence as an answer.
func (c *Client) Rollup(ctx context.Context, tenantID, principalID string, contractIDs []string) (map[string]domain.SupplierPosition, error) {
	out := map[string]domain.SupplierPosition{}
	if len(contractIDs) == 0 {
		return out, nil
	}
	if len(contractIDs) > MaxContractIDs {
		return nil, fmt.Errorf("%w: too many contracts in one read", ErrUnavailable)
	}
	u := fmt.Sprintf("%s/v1/purchase-orders/contract-rollup?contract_ids=%s",
		c.baseURL, url.QueryEscape(strings.Join(contractIDs, ",")))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: status %d", ErrUnavailable, resp.StatusCode)
	}
	var body struct {
		Contracts map[string]wireRollup `json:"contracts"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("%w: undecodable response", ErrUnavailable)
	}
	for _, id := range contractIDs {
		w, ok := body.Contracts[id]
		if !ok {
			// The service answers for every id asked about; a missing one means
			// the answer is incomplete, which is not "no orders".
			return nil, fmt.Errorf("%w: incomplete response", ErrUnavailable)
		}
		out[id] = domain.SupplierPosition{
			Available:     true,
			PendingOrders: w.Pending, IssuedOrders: w.Issued, OnHoldOrders: w.OnHold,
			IssuedWithoutLines: w.IssuedWithoutLines, Lines: w.Lines,
			LinesFullyReceived: w.LinesFullyReceived, LinesWithReceipt: w.LinesPartReceived,
			LinesFullyInvoiced: w.LinesFullyInvoiced, LinesWithInvoice: w.LinesPartInvoiced,
			ReceiptStatus: w.ReceiptStatus, InvoiceStatus: w.InvoiceStatus,
		}
	}
	return out, nil
}
