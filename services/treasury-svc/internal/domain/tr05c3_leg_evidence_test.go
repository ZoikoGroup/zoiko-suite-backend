package domain_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"zoiko.io/treasury-svc/internal/domain"
)

func vd(s string) *string { return &s }

func leg(booking string, value *string) *domain.TransferLeg {
	return &domain.TransferLeg{BookingDate: booking, ValueDate: value}
}

func TestLegsValueDate(t *testing.T) {
	for _, c := range []struct {
		name          string
		debit, credit *domain.TransferLeg
		date          string
		ok, differ    bool
	}{
		{"no legs", nil, nil, "", false, false},
		{"debit only", leg("2026-12-10", vd("2026-12-10")), nil, "", false, false},
		{"credit only", nil, leg("2026-12-10", vd("2026-12-10")), "", false, false},
		{"debit value unknown", leg("2026-12-10", nil), leg("2026-12-10", vd("2026-12-10")), "", false, false},
		{"credit value unknown", leg("2026-12-10", vd("2026-12-10")), leg("2026-12-10", nil), "", false, false},
		{"same day", leg("2026-12-10", vd("2026-12-09")), leg("2026-12-11", vd("2026-12-09")), "2026-12-09", true, false},
		{"different days", leg("2026-12-10", vd("2026-12-09")), leg("2026-12-10", vd("2026-12-10")), "", false, true},
		// The booking dates never stand in for the value dates.
		{"booking dates agree, values unknown", leg("2026-12-10", nil), leg("2026-12-10", nil), "", false, false},
	} {
		d, ok, differ := domain.LegsValueDate(c.debit, c.credit)
		if d != c.date || ok != c.ok || differ != c.differ {
			t.Errorf("%s: %q %v %v", c.name, d, ok, differ)
		}
	}
}

func TestClassifyCloseBlocker(t *testing.T) {
	settled := time.Date(2026, 12, 17, 23, 30, 0, 0, time.FixedZone("UTC-2", -2*3600)) // 2026-12-18 in UTC
	base := func(status string, debit, credit *domain.TransferLeg, reversed bool) domain.CloseCandidate {
		return domain.CloseCandidate{TransferID: "t1", Status: status, SourceLegalEntityID: "A", TargetLegalEntityID: "B",
			Amount: "100", CurrencyCode: "USD", SettledAt: settled, Debit: debit, Credit: credit, CreditReversed: reversed}
	}
	for _, c := range []struct {
		name      string
		c         domain.CloseCandidate
		kind      string // "" = not a blocker
		affects   string
		reasonHas string
	}{
		{"held, no debit evidence", base(domain.TransferSubmitted, nil, nil, false), domain.CloseBlockerJournalHeld, "2026-12-18", "no statement evidence"},
		{"held, debit value unknown", base(domain.TransferSubmitted, leg("2026-12-15", nil), nil, false), domain.CloseBlockerJournalHeld, "2026-12-15", "no value date for the debit"},
		{"held, credit missing", base(domain.TransferSubmitted, leg("2026-12-15", vd("2026-12-14")), nil, false), domain.CloseBlockerJournalHeld, "2026-12-14", "credit leg is not evidenced"},
		{"held, credit reversed", base(domain.TransferSubmitted, leg("2026-12-15", vd("2026-12-14")), nil, true), domain.CloseBlockerJournalHeld, "2026-12-14", "reversed"},
		{"held, credit value unknown", base(domain.TransferSubmitted, leg("2026-12-15", vd("2026-12-14")), leg("2026-12-15", nil), false), domain.CloseBlockerJournalHeld, "2026-12-14", "no value date for the credit"},
		{"held, both agree", base(domain.TransferSubmitted, leg("2026-12-15", vd("2026-12-14")), leg("2026-12-15", vd("2026-12-14")), false), domain.CloseBlockerJournalHeld, "2026-12-14", "not posted yet"},
		{"held, differ", base(domain.TransferSubmitted, leg("2026-12-15", vd("2026-12-14")), leg("2026-12-15", vd("2026-12-12")), false), domain.CloseBlockerLegDatesDiffer, "2026-12-12", "different bank value dates"},
		{"posted, differ", base(domain.TransferCompleted, leg("2026-12-15", vd("2026-12-14")), leg("2026-12-15", vd("2026-12-16")), false), domain.CloseBlockerLegDatesDiffer, "2026-12-14", "different bank value dates"},
		{"posted, credit reversed", base(domain.TransferLedgerPosted, leg("2026-12-15", vd("2026-12-14")), nil, true), domain.CloseBlockerCreditReversed, "2026-12-14", "since reversed"},
		{"posted, agree", base(domain.TransferCompleted, leg("2026-12-15", vd("2026-12-14")), leg("2026-12-15", vd("2026-12-14")), true), "", "", ""},
		{"posted before leg evidence existed", base(domain.TransferCompleted, nil, nil, false), "", "", ""},
	} {
		b := domain.ClassifyCloseBlocker(c.c)
		if c.kind == "" {
			if b != nil {
				t.Errorf("%s: blocker %+v", c.name, b)
			}
			continue
		}
		if b == nil || b.Kind != c.kind || b.AffectsFrom != c.affects || !strings.Contains(b.Reason, c.reasonHas) ||
			b.SourceLegalEntityID != "A" || b.TargetLegalEntityID != "B" || b.Amount != "100" {
			t.Errorf("%s: %+v", c.name, b)
		}
	}
}

func TestParseThroughDate(t *testing.T) {
	if d, err := domain.ParseThroughDate("2026-12-31"); err != nil || d.Format(time.DateOnly) != "2026-12-31" {
		t.Fatalf("%v %v", d, err)
	}
	for _, bad := range []string{"", "2026-02-30", "31/12/2026", "2026-12-31T00:00:00Z", " 2026-12-31"} {
		if _, err := domain.ParseThroughDate(bad); !errors.Is(err, domain.ErrInvalidThroughDate) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestStatementLegEvidence(t *testing.T) {
	ref, booking := "bank-statement-line:1", "2026-12-10"
	empty := ""
	for _, c := range []struct {
		f    domain.PaymentFinality
		want bool
	}{
		{domain.PaymentFinality{}, false},
		{domain.PaymentFinality{SettlementEvidenceReference: &ref}, false},
		{domain.PaymentFinality{SettlementBookingDate: &booking}, false},
		{domain.PaymentFinality{SettlementEvidenceReference: &empty, SettlementBookingDate: &booking}, false},
		{domain.PaymentFinality{SettlementEvidenceReference: &ref, SettlementBookingDate: &booking}, true},
	} {
		if got := domain.StatementLegEvidence(c.f); got != c.want {
			t.Errorf("%+v: %v", c.f, got)
		}
	}
}
