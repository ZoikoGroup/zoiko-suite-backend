package domain

// ContractRollup is the supplier-side position of one contract: what has been
// ordered under it and how far receipt and invoicing have got. It counts what is
// recorded; it does not sum quantities or amounts, which would mix units of
// measure and currencies.
//
// Only orders that have been issued count towards fulfilment (ISSUED, ON_HOLD,
// CLOSED): receipts and invoices are only accepted against an issued order.
// Cancelled orders are ignored; drafts and orders awaiting approval are counted
// as Pending so a register can say "ordered but not yet issued".
type ContractRollup struct {
	ContractID string `json:"contract_id"`
	// Pending is orders still DRAFT, PENDING_APPROVAL or APPROVED.
	Pending int `json:"pending_orders"`
	// Issued is orders ISSUED, ON_HOLD or CLOSED.
	Issued int `json:"issued_orders"`
	// OnHold is the part of Issued that is ON_HOLD.
	OnHold int `json:"on_hold_orders"`
	// IssuedWithoutLines are issued orders with no lines, whose receipt and
	// invoice progress is therefore not recorded line by line.
	IssuedWithoutLines int `json:"issued_orders_without_lines"`

	Lines              int `json:"lines"`
	LinesFullyReceived int `json:"lines_fully_received"`
	LinesPartReceived  int `json:"lines_with_receipt"`
	LinesFullyInvoiced int `json:"lines_fully_invoiced"`
	LinesPartInvoiced  int `json:"lines_with_invoice"`

	ReceiptStatus string `json:"receipt_status"`
	InvoiceStatus string `json:"invoice_status"`
}

// Supplier-side fulfilment states of a contract.
const (
	// ContractFulfilNoOrders: nothing has been issued under the contract.
	ContractFulfilNoOrders = "NO_ORDERS"
	// ContractFulfilNotTracked: orders are issued but carry no lines, so there is
	// nothing to measure receipt or invoicing against.
	ContractFulfilNotTracked = "NOT_TRACKED"
)

// Derive fills ReceiptStatus and InvoiceStatus from the counts.
func (r *ContractRollup) Derive() {
	r.ReceiptStatus = deriveContractFulfilment(r.Issued, r.Lines, r.LinesFullyReceived, r.LinesPartReceived)
	r.InvoiceStatus = deriveContractFulfilment(r.Issued, r.Lines, r.LinesFullyInvoiced, r.LinesPartInvoiced)
}

func deriveContractFulfilment(issued, lines, fully, any int) string {
	switch {
	case issued == 0:
		return ContractFulfilNoOrders
	case lines == 0:
		return ContractFulfilNotTracked
	case fully >= lines:
		return FulfilmentComplete
	case any > 0:
		return FulfilmentPartial
	default:
		return FulfilmentNotStarted
	}
}
