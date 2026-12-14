package domain

import "testing"

func TestContractRollup_Derive(t *testing.T) {
	cases := []struct {
		name                     string
		r                        ContractRollup
		wantReceipt, wantInvoice string
	}{
		{"no orders", ContractRollup{Pending: 2}, ContractFulfilNoOrders, ContractFulfilNoOrders},
		{"issued, no lines", ContractRollup{Issued: 1, IssuedWithoutLines: 1}, ContractFulfilNotTracked, ContractFulfilNotTracked},
		{"issued, nothing received", ContractRollup{Issued: 1, Lines: 3}, FulfilmentNotStarted, FulfilmentNotStarted},
		{"part received, none invoiced", ContractRollup{Issued: 1, Lines: 3, LinesFullyReceived: 1, LinesPartReceived: 2}, FulfilmentPartial, FulfilmentNotStarted},
		{"all received, part invoiced", ContractRollup{Issued: 1, Lines: 2, LinesFullyReceived: 2, LinesPartReceived: 2, LinesPartInvoiced: 1}, FulfilmentComplete, FulfilmentPartial},
		{"all complete", ContractRollup{Issued: 2, Lines: 4, LinesFullyReceived: 4, LinesPartReceived: 4, LinesFullyInvoiced: 4, LinesPartInvoiced: 4}, FulfilmentComplete, FulfilmentComplete},
	}
	for _, c := range cases {
		c.r.Derive()
		if c.r.ReceiptStatus != c.wantReceipt || c.r.InvoiceStatus != c.wantInvoice {
			t.Errorf("%s: receipt=%s invoice=%s, want %s / %s", c.name, c.r.ReceiptStatus, c.r.InvoiceStatus, c.wantReceipt, c.wantInvoice)
		}
	}
}
