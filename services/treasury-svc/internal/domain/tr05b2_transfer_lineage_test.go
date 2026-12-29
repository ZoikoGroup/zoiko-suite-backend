package domain_test

import (
	"errors"
	"strings"
	"testing"

	"zoiko.io/treasury-svc/internal/domain"
)

// Tracker TR-05b2 (B50): a settled transfer's lineage names its people and its evidence, as recorded, never shortened.

func lineageTransfer() *domain.TreasuryTransfer {
	return &domain.TreasuryTransfer{
		TransferID: "t-1", MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1", AuthorizerPrincipalID: "authorizer-1",
		SubmittedByPrincipalID: "executor-1", PaymentAttemptID: "att-1", SettlementPaymentID: "pay-1",
	}
}

func lineageLegs() *domain.TransferLegs {
	return &domain.TransferLegs{
		Debit:  &domain.TransferLeg{Leg: domain.LegDebit, EvidenceReference: "stmt-line-9"},
		Credit: &domain.TransferLeg{Leg: domain.LegCredit, EvidenceReference: domain.CreditEvidencePrefix + "in-4"},
	}
}

func lineageString(l *domain.PostingLineage) string {
	parts := []string{}
	for _, a := range l.Authorizations {
		parts = append(parts, a.Role+"="+a.PrincipalID)
	}
	for _, e := range l.Evidence {
		parts = append(parts, e.Kind+"="+e.Ref)
	}
	return strings.Join(parts, ",")
}

func TestTR05b2_ASettledTransfersLineage(t *testing.T) {
	l, err := domain.TransferPostingLineage(lineageTransfer(), lineageLegs())
	if err != nil {
		t.Fatal(err)
	}
	want := "MAKER=maker-1,CHECKER=checker-1,AUTHORIZER=authorizer-1,EXECUTOR=executor-1," +
		"PAYMENT_ATTEMPT=att-1,SETTLED_PAYMENT=pay-1,DEBIT_LEG=stmt-line-9,CREDIT_LEG=banking-inbound-settlement:in-4"
	if got := lineageString(l); got != want {
		t.Fatalf("lineage\n got %s\nwant %s", got, want)
	}

	// What a transfer does not have is left out: released before B45 (no executor), no leg evidence configured, a
	// debit leg only.
	tr := lineageTransfer()
	tr.SubmittedByPrincipalID, tr.SettlementPaymentID = "", ""
	if l, err = domain.TransferPostingLineage(tr, nil); err != nil ||
		lineageString(l) != "MAKER=maker-1,CHECKER=checker-1,AUTHORIZER=authorizer-1,PAYMENT_ATTEMPT=att-1" {
		t.Fatalf("partial: %v %v", l, err)
	}
	legs := lineageLegs()
	legs.Credit = nil
	if l, err = domain.TransferPostingLineage(lineageTransfer(), legs); err != nil || !strings.HasSuffix(lineageString(l), "DEBIT_LEG=stmt-line-9") {
		t.Fatalf("debit only: %v %v", l, err)
	}
	legs = lineageLegs()
	legs.Debit = nil
	if l, err = domain.TransferPostingLineage(lineageTransfer(), legs); err != nil || strings.Contains(lineageString(l), "DEBIT_LEG") ||
		!strings.HasSuffix(lineageString(l), "CREDIT_LEG=banking-inbound-settlement:in-4") {
		t.Fatalf("credit only: %v %v", l, err)
	}
}

func TestTR05b2_ALineageThatCannotBeRecordedIsRefused(t *testing.T) {
	long := strings.Repeat("x", 256)
	for name, c := range map[string]struct {
		tr   func(*domain.TreasuryTransfer)
		legs func(*domain.TransferLegs)
		want string
	}{
		"a padded maker":             {tr: func(t *domain.TreasuryTransfer) { t.MakerPrincipalID = "maker-1 " }, want: "maker"},
		"a padded checker":           {tr: func(t *domain.TreasuryTransfer) { t.CheckerPrincipalID = " c" }, want: "checker"},
		"an authorizer too long":     {tr: func(t *domain.TreasuryTransfer) { t.AuthorizerPrincipalID = long }, want: "authorizer"},
		"an executor too long":       {tr: func(t *domain.TreasuryTransfer) { t.SubmittedByPrincipalID = long }, want: "executor"},
		"a padded attempt":           {tr: func(t *domain.TreasuryTransfer) { t.PaymentAttemptID = "att-1\t" }, want: "PAYMENT_ATTEMPT"},
		"a settled payment too long": {tr: func(t *domain.TreasuryTransfer) { t.SettlementPaymentID = long }, want: "SETTLED_PAYMENT"},
		"a debit leg too long":       {legs: func(l *domain.TransferLegs) { l.Debit.EvidenceReference = long }, want: "DEBIT_LEG"},
		"a padded credit leg":        {legs: func(l *domain.TransferLegs) { l.Credit.EvidenceReference = " in-4" }, want: "CREDIT_LEG"},
		"nobody authorized it": {tr: func(t *domain.TreasuryTransfer) {
			t.MakerPrincipalID, t.CheckerPrincipalID, t.AuthorizerPrincipalID, t.SubmittedByPrincipalID = "", "", "", ""
		}, want: "authorized"},
		"no evidence": {tr: func(t *domain.TreasuryTransfer) { t.PaymentAttemptID, t.SettlementPaymentID = "", "" },
			legs: func(l *domain.TransferLegs) { l.Debit, l.Credit = nil, nil }, want: "no payment or bank evidence"},
	} {
		t.Run(name, func(t *testing.T) {
			tr, legs := lineageTransfer(), lineageLegs()
			if c.tr != nil {
				c.tr(tr)
			}
			if c.legs != nil {
				c.legs(legs)
			}
			l, err := domain.TransferPostingLineage(tr, legs)
			if !errors.Is(err, domain.ErrTransferLineageInvalid) || l != nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v %v", l, err)
			}
		})
	}
	// The bound is general-ledger-svc's: 255 characters are recorded.
	tr := lineageTransfer()
	tr.SettlementPaymentID = strings.Repeat("x", 255)
	if _, err := domain.TransferPostingLineage(tr, nil); err != nil {
		t.Fatalf("255 characters: %v", err)
	}
}
