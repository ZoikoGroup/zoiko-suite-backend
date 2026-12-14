package handler

import (
	"testing"

	"zoiko.io/general-ledger-svc/internal/domain"
)

func TestParseManualJournalPolicy(t *testing.T) {
	p, err := ParseManualJournalPolicy("10000.00", "opening, closing")
	if err != nil || p.EvidenceThreshold != domain.MustAmount("10000") || !p.EvidenceTypes[domain.JournalTypeOpening] || !p.EvidenceTypes[domain.JournalTypeClosing] {
		t.Fatalf("%+v %v", p, err)
	}
	if p, err = ParseManualJournalPolicy("", ""); err != nil || !p.EvidenceThreshold.IsZero() || p.EvidenceTypes != nil {
		t.Fatalf("an empty configuration requires nothing: %+v %v", p, err)
	}
	// a typo must stop the service, not quietly switch the control off
	for _, bad := range [][2]string{{"ten thousand", ""}, {"-5", ""}, {"", "ADJUSTMENTS"}, {"10000.0000000000005", ""}} {
		if _, err := ParseManualJournalPolicy(bad[0], bad[1]); err == nil {
			t.Fatalf("%v must be refused", bad)
		}
	}
}

func TestEvidenceRule(t *testing.T) {
	p := ManualJournalPolicy{EvidenceThreshold: domain.MustAmount("10000"), EvidenceTypes: map[domain.JournalType]bool{domain.JournalTypeOpening: true}}
	manual := &domain.JournalHeader{JournalType: domain.JournalTypeStandard}
	if p.evidenceRequired(manual, domain.MustAmount("10000")) || !p.evidenceRequired(manual, domain.MustAmount("10000.01")) {
		t.Fatal("evidence is needed above the threshold, not at it")
	}
	if !p.evidenceRequired(&domain.JournalHeader{JournalType: domain.JournalTypeOpening}, domain.MustAmount("0.01")) {
		t.Fatal("a designated type always needs evidence")
	}
	if p.evidenceRequired(&domain.JournalHeader{JournalType: domain.JournalTypeOpening, EvidenceRefs: []string{"d"}}, domain.MustAmount("999999.99")) {
		t.Fatal("evidence supplied")
	}
	src := "evt"
	if p.evidenceRequired(&domain.JournalHeader{JournalType: domain.JournalTypeOpening, SourceEventID: &src}, domain.MustAmount("999999.99")) {
		t.Fatal("a system journal is not a manual journal")
	}
	if (ManualJournalPolicy{}).evidenceRequired(manual, domain.MustAmount("999999.99")) {
		t.Fatal("the zero policy requires nothing")
	}
}
