package domain

import "testing"

func TestAddIPFeeValidation(t *testing.T) {
	ok := AddIPFeeRequest{FeeType: "RENEWAL", Description: "Year 10 renewal", Amount: "450", Currency: "gbp", DueDate: "2027-01-31"}
	if err := ok.Validate(); err != nil || ok.Amount != "450.00" || ok.Currency != "GBP" {
		t.Fatalf("valid fee: %v %+v", err, ok)
	}
	for name, mut := range map[string]func(*AddIPFeeRequest){
		"unknown type":    func(r *AddIPFeeRequest) { r.FeeType = "BRIBE" },
		"no description":  func(r *AddIPFeeRequest) { r.Description = " " },
		"zero amount":     func(r *AddIPFeeRequest) { r.Amount = "0" },
		"negative amount": func(r *AddIPFeeRequest) { r.Amount = "-5" },
		"three decimals":  func(r *AddIPFeeRequest) { r.Amount = "10.005" },
		"not a number":    func(r *AddIPFeeRequest) { r.Amount = "ten" },
		"bad currency":    func(r *AddIPFeeRequest) { r.Currency = "POUNDS" },
		"bad date":        func(r *AddIPFeeRequest) { r.DueDate = "31/01/2027" },
	} {
		r := AddIPFeeRequest{FeeType: "RENEWAL", Description: "d", Amount: "10", Currency: "GBP", DueDate: "2027-01-31"}
		mut(&r)
		if r.Validate() == nil {
			t.Errorf("%s must be refused", name)
		}
	}
}

func TestPayIPFeeNeedsAReferenceAndNotTheFuture(t *testing.T) {
	if (&PayIPFeeRequest{}).Validate("2026-12-15") == nil {
		t.Error("a payment without a reference must be refused")
	}
	if (&PayIPFeeRequest{PaymentRef: "r", PaidOn: "2027-01-01"}).Validate("2026-12-15") == nil {
		t.Error("a payment in the future must be refused")
	}
	r := PayIPFeeRequest{PaymentRef: "rcpt-1"}
	if err := r.Validate("2026-12-15"); err != nil || r.PaidOn != "2026-12-15" {
		t.Errorf("paid_on defaults to today: %v %+v", err, r)
	}
}

func TestFeeDerivationAndOutstanding(t *testing.T) {
	due := IPFee{Status: "DUE", DueDate: "2026-12-01", Amount: "100.10", Currency: "GBP"}
	due.Derive("2026-12-15")
	if due.EffectiveStatus != "OVERDUE" || due.PaymentVerified {
		t.Errorf("a past-due fee is OVERDUE and never payment-verified: %+v", due)
	}
	paid := IPFee{Status: "PAID", DueDate: "2026-12-01", Amount: "50.00", Currency: "GBP"}
	paid.Derive("2026-12-15")
	if paid.EffectiveStatus != "PAID" {
		t.Errorf("paid stays paid: %+v", paid)
	}
	got := OutstandingByCurrency([]IPFee{due, paid, {Status: "DUE", Amount: "0.20", Currency: "GBP"}, {Status: "DUE", Amount: "5.00", Currency: "EUR"}})
	if got["GBP"] != "100.30" || got["EUR"] != "5.00" || len(got) != 2 {
		t.Errorf("outstanding by currency: %v", got)
	}
}
