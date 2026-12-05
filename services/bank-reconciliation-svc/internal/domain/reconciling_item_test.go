package domain_test

import (
	"errors"
	"testing"
	"time"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

func at(s string) time.Time {
	t, err := time.Parse("2006-01-02 15:04", s)
	if err != nil {
		panic(err)
	}
	return t
}

// Aging is derived on read and never stored (ZS-CONTROL-001 §7, §14).
func TestReconcilingItem_Derive(t *testing.T) {
	base := domain.ReconcilingItem{TransactionDate: "2026-11-30", ExpectedClearingDate: "2026-12-03"}
	cases := []struct {
		name    string
		status  domain.ReconcilingItemStatus
		now     string
		days    int
		overdue bool
	}{
		{"approved, before its clearing date", domain.ReconcilingItemApproved, "2026-12-02 09:00", 2, false},
		{"approved, on its clearing date", domain.ReconcilingItemApproved, "2026-12-03 23:59", 3, false},
		{"approved, past its clearing date", domain.ReconcilingItemApproved, "2026-12-04 00:01", 4, true},
		{"pending ages but isn't overdue", domain.ReconcilingItemPendingApproval, "2026-12-10 12:00", 10, false},
		{"cleared stops aging", domain.ReconcilingItemCleared, "2026-12-10 12:00", 0, false},
		{"rejected stops aging", domain.ReconcilingItemRejected, "2026-12-10 12:00", 0, false},
		{"same day", domain.ReconcilingItemApproved, "2026-11-30 18:00", 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			it := base
			it.Status = c.status
			it.Derive(at(c.now))
			if it.DaysOutstanding != c.days || it.Overdue != c.overdue {
				t.Fatalf("got days=%d overdue=%v, want %d %v", it.DaysOutstanding, it.Overdue, c.days, c.overdue)
			}
		})
	}
}

func TestValidateDeclaration(t *testing.T) {
	ok := domain.DeclareReconcilingItemRequest{Category: domain.ReconcilingCategoryOutstandingPayment,
		ExpectedClearingDate: "2026-12-03", Reason: "cheque #4471"}
	if err := domain.ValidateDeclaration(ok, exact.Must("-300"), "2026-11-30"); err != nil {
		t.Fatalf("valid declaration refused: %v", err)
	}
	dit := ok
	dit.Category = domain.ReconcilingCategoryDepositInTransit
	if err := domain.ValidateDeclaration(dit, exact.Must("250.5"), "2026-11-30"); err != nil {
		t.Fatalf("valid deposit in transit refused: %v", err)
	}
	bad := map[string]func(r *domain.DeclareReconcilingItemRequest) exact.Decimal{
		"deposit with a negative amount": func(r *domain.DeclareReconcilingItemRequest) exact.Decimal {
			r.Category = domain.ReconcilingCategoryDepositInTransit
			return exact.Must("-300")
		},
		"payment with a positive amount": func(r *domain.DeclareReconcilingItemRequest) exact.Decimal { return exact.Must("300") },
		"zero amount":                    func(r *domain.DeclareReconcilingItemRequest) exact.Decimal { return exact.Must("0") },
		"unknown category": func(r *domain.DeclareReconcilingItemRequest) exact.Decimal {
			r.Category = "FEE"
			return exact.Must("-1")
		},
		"bad date": func(r *domain.DeclareReconcilingItemRequest) exact.Decimal {
			r.ExpectedClearingDate = "2026-02-30"
			return exact.Must("-1")
		},
		"date before the statement": func(r *domain.DeclareReconcilingItemRequest) exact.Decimal {
			r.ExpectedClearingDate = "2026-11-29"
			return exact.Must("-1")
		},
		"blank reason": func(r *domain.DeclareReconcilingItemRequest) exact.Decimal {
			r.Reason = " \n "
			return exact.Must("-1")
		},
		"too much evidence": func(r *domain.DeclareReconcilingItemRequest) exact.Decimal {
			r.EvidenceRefs = make([]string, 21)
			return exact.Must("-1")
		},
		"blank evidence ref": func(r *domain.DeclareReconcilingItemRequest) exact.Decimal {
			r.EvidenceRefs = []string{" "}
			return exact.Must("-1")
		},
	}
	for name, mutate := range bad {
		t.Run(name, func(t *testing.T) {
			r := ok
			amount := mutate(&r)
			if err := domain.ValidateDeclaration(r, amount, "2026-11-30"); !errors.Is(err, domain.ErrReconcilingItemInvalid) {
				t.Fatalf("err = %v, want ErrReconcilingItemInvalid", err)
			}
		})
	}
}
