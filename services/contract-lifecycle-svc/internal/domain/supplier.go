package domain

// SupplierPosition is the supplier-side axis of a commercial row: what has been
// ordered under the contract and how far receipt and invoicing have got, read
// from purchase-order-svc, which owns it. Available=false means it could not be
// read; that is not the same as having no orders (which is ReceiptStatus
// NO_ORDERS).
//
// The counts are of what is recorded. Quantities and amounts are not summed:
// they would mix units of measure and currencies.
type SupplierPosition struct {
	Available bool   `json:"available"`
	Detail    string `json:"detail,omitempty"`

	PendingOrders      int `json:"pending_orders"`
	IssuedOrders       int `json:"issued_orders"`
	OnHoldOrders       int `json:"on_hold_orders"`
	IssuedWithoutLines int `json:"issued_orders_without_lines"`

	Lines              int `json:"lines"`
	LinesFullyReceived int `json:"lines_fully_received"`
	LinesWithReceipt   int `json:"lines_with_receipt"`
	LinesFullyInvoiced int `json:"lines_fully_invoiced"`
	LinesWithInvoice   int `json:"lines_with_invoice"`

	// ReceiptStatus and InvoiceStatus are NO_ORDERS, NOT_TRACKED, NOT_STARTED,
	// PARTIAL or COMPLETE, as purchase-order-svc derives them.
	ReceiptStatus string `json:"receipt_status,omitempty"`
	InvoiceStatus string `json:"invoice_status,omitempty"`
}

// SupplierUnavailable is the position when purchase-order-svc could not be read.
func SupplierUnavailable(detail string) SupplierPosition {
	return SupplierPosition{Available: false, Detail: detail}
}
