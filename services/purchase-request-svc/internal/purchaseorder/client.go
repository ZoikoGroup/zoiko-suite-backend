// Package purchaseorder asks purchase-order-svc (AP-03) to create the purchase
// order a requisition converts into.
//
// The PO is created as a DRAFT through POST /v1/purchase-orders/draft, keyed by
// a correlation_id derived from the requisition id, so a retried conversion
// (e.g. the PO was created but recording the link failed) resolves to the SAME
// order rather than a duplicate. Everything downstream of the draft — PO
// approval, supplier-eligibility check, issue — stays AP-03's own governance.
package purchaseorder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ErrUnavailable: purchase-order-svc could not be reached or answered 5xx.
var ErrUnavailable = errors.New("purchase-order-svc unavailable")

// RefusedError is a 4xx answer from purchase-order-svc (the PO was not created).
type RefusedError struct {
	Status int
	Code   string
	Detail string
}

func (e *RefusedError) Error() string {
	return fmt.Sprintf("purchase-order-svc refused (%d %s): %s", e.Status, e.Code, e.Detail)
}

// Line is one PO line derived from a requisition line.
type Line struct {
	ItemRef     string  `json:"item_ref"`
	Description string  `json:"description"`
	Quantity    float64 `json:"quantity"`
	UnitPrice   float64 `json:"unit_price"`
	UOM         string  `json:"uom"`
	LineAmount  float64 `json:"line_amount"`
}

// DraftInput describes the PO to create.
type DraftInput struct {
	TenantID          string
	PrincipalID       string
	LegalEntityID     string
	PurchaseRequestID string
	SupplierRef       string
	CurrencyCode      string
	CorrelationID     string
	Lines             []Line
}

// Created is the PO that now exists for the requisition.
type Created struct {
	PurchaseOrderID string `json:"purchase_order_id"`
	PONumber        string `json:"po_number"`
	Status          string `json:"po_status"`
}

// Client is the narrow interface the handler depends on.
type Client interface {
	CreateDraft(ctx context.Context, in DraftInput) (*Created, error)
	// StatesByRequest reads the purchase-order position of a page of requisitions.
	StatesByRequest(ctx context.Context, in StatesInput) (map[string]OrderState, error)
}

// HTTPClient implements Client.
type HTTPClient struct {
	baseURL string
	http    *http.Client
}

// NewHTTPClient builds a client for baseURL (e.g. http://purchase-order-svc:8129).
func NewHTTPClient(baseURL string) *HTTPClient {
	return &HTTPClient{baseURL: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: 10 * time.Second}}
}

func (c *HTTPClient) CreateDraft(ctx context.Context, in DraftInput) (*Created, error) {
	body, _ := json.Marshal(map[string]any{
		"legal_entity_id":     in.LegalEntityID,
		"purchase_request_id": in.PurchaseRequestID,
		"supplier_ref":        in.SupplierRef,
		"currency_code":       in.CurrencyCode,
		"correlation_id":      in.CorrelationID,
		"lines":               in.Lines,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/purchase-orders/draft", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", in.TenantID)
	req.Header.Set("X-Principal-Id", in.PrincipalID)
	req.Header.Set("X-Legal-Entity-Id", in.LegalEntityID)
	req.Header.Set("X-Correlation-ID", in.CorrelationID)
	req.Header.Set("X-Request-Id", uuid.NewString())
	req.Header.Set("X-Source-Channel", "system")
	req.Header.Set("Idempotency-Key", "convert:"+in.CorrelationID)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	switch {
	case resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK:
		var out Created
		if err := json.Unmarshal(raw, &out); err != nil || out.PurchaseOrderID == "" {
			return nil, fmt.Errorf("%w: malformed purchase order response", ErrUnavailable)
		}
		return &out, nil
	case resp.StatusCode >= 500:
		return nil, fmt.Errorf("%w: purchase-order-svc returned %d", ErrUnavailable, resp.StatusCode)
	default:
		var e struct {
			Error  string `json:"error"`
			Code   string `json:"code"`
			Detail string `json:"detail"`
		}
		_ = json.Unmarshal(raw, &e)
		return nil, &RefusedError{Status: resp.StatusCode, Code: e.Code, Detail: strings.TrimSpace(e.Error + " " + e.Detail)}
	}
}

// ErrForbidden: purchase-order-svc refused the caller's read (403).
var ErrForbidden = errors.New("purchase-order-svc: read not permitted")

// OrderState is the part of a purchase order a requisition register shows.
type OrderState struct {
	PurchaseOrderID string
	PONumber        string
	Status          string
}

// StatesInput identifies the requisitions to look up. PrincipalID is the
// caller's, so purchase-order-svc applies its own read authorization; empty
// means an internal system read.
type StatesInput struct {
	TenantID    string
	PrincipalID string
	RequestIDs  []string
}

// StatesByRequest returns, per requisition id, the live purchase order raised
// from it (the newest one that is not cancelled, else the newest). Requisitions
// with no order are absent from the map. One call covers the whole page.
func (c *HTTPClient) StatesByRequest(ctx context.Context, in StatesInput) (map[string]OrderState, error) {
	if len(in.RequestIDs) == 0 {
		return map[string]OrderState{}, nil
	}
	url := c.baseURL + "/v1/purchase-orders/?purchase_request_ids=" + strings.Join(in.RequestIDs, ",")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	req.Header.Set("X-Tenant-Id", in.TenantID)
	if in.PrincipalID != "" {
		req.Header.Set("X-Principal-Id", in.PrincipalID)
	} else {
		req.Header.Set("X-Source-Channel", "system")
	}
	req.Header.Set("X-Request-Id", uuid.NewString())

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized:
		return nil, ErrForbidden
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("%w: purchase-order-svc returned %d", ErrUnavailable, resp.StatusCode)
	}
	var orders []struct {
		PurchaseOrderID   string  `json:"purchase_order_id"`
		PurchaseRequestID *string `json:"purchase_request_id"`
		PONumber          string  `json:"po_number"`
		Status            string  `json:"po_status"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&orders); err != nil {
		return nil, fmt.Errorf("%w: malformed purchase order list: %v", ErrUnavailable, err)
	}
	// The list is newest first: keep the first non-cancelled order per
	// requisition, falling back to the newest one.
	out := map[string]OrderState{}
	for _, o := range orders {
		if o.PurchaseRequestID == nil {
			continue
		}
		cur, seen := out[*o.PurchaseRequestID]
		st := OrderState{PurchaseOrderID: o.PurchaseOrderID, PONumber: o.PONumber, Status: o.Status}
		if !seen || (cur.Status == "CANCELLED" && o.Status != "CANCELLED") {
			out[*o.PurchaseRequestID] = st
		}
	}
	return out, nil
}
