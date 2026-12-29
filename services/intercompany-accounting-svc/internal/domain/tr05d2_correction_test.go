package domain

import (
	"errors"
	"math/big"
	"strings"
	"testing"
)

func tr05d2Pair(cur, cpCur string) *IntercompanyEntry {
	return &IntercompanyEntry{
		IntercompanyEntryID: "e1", SourceLegalEntityID: "le-a", TargetLegalEntityID: "le-b",
		SourceJournalID: "sj", Amount: "1000", CurrencyCode: cur, CounterpartyAmount: "900", CounterpartyCurrencyCode: cpCur,
	}
}

func dec(s string) *Decimal { d := Decimal(s); return &d }

func TestTR05d2ValidateOpenCorrection(t *testing.T) {
	same := tr05d2Pair("USD", "USD")
	cross := tr05d2Pair("USD", "EUR")
	ok := OpenCorrectionRequest{CorrectionRef: "treasury-return:r1", Principal: "400", Reason: "returned", EvidenceRef: "bnk07:e1"}

	c, err := ValidateOpenCorrection(same, ok)
	if err != nil {
		t.Fatal(err)
	}
	if c.CounterpartyPrincipal != "400" || c.CurrencyCode != "USD" || c.CounterpartyCurrencyCode != "USD" {
		t.Fatalf("same-currency default: %+v", c)
	}

	withCP := ok
	withCP.CounterpartyPrincipal = dec("400.0000")
	if _, err := ValidateOpenCorrection(same, withCP); err != nil {
		t.Fatalf("equal counterparty principal refused: %v", err)
	}

	cases := map[string]struct {
		entry *IntercompanyEntry
		mut   func(r *OpenCorrectionRequest)
	}{
		"blank ref":                {same, func(r *OpenCorrectionRequest) { r.CorrectionRef = "  " }},
		"control char ref":         {same, func(r *OpenCorrectionRequest) { r.CorrectionRef = "a\x00b" }},
		"long ref":                 {same, func(r *OpenCorrectionRequest) { r.CorrectionRef = strings.Repeat("r", 256) }},
		"blank reason":             {same, func(r *OpenCorrectionRequest) { r.Reason = "\t" }},
		"long reason":              {same, func(r *OpenCorrectionRequest) { r.Reason = strings.Repeat("x", 2001) }},
		"blank evidence":           {same, func(r *OpenCorrectionRequest) { r.EvidenceRef = "" }},
		"zero principal":           {same, func(r *OpenCorrectionRequest) { r.Principal = "0" }},
		"negative principal":       {same, func(r *OpenCorrectionRequest) { r.Principal = "-1" }},
		"five decimals":            {same, func(r *OpenCorrectionRequest) { r.Principal = "1.00001" }},
		"overflow":                 {same, func(r *OpenCorrectionRequest) { r.Principal = "100000000000000" }},
		"same ccy cp differs":      {same, func(r *OpenCorrectionRequest) { r.CounterpartyPrincipal = dec("399") }},
		"cross ccy cp missing":     {cross, func(r *OpenCorrectionRequest) {}},
		"cross ccy cp zero":        {cross, func(r *OpenCorrectionRequest) { r.CounterpartyPrincipal = dec("0") }},
		"cross ccy cp 5 decimals ": {cross, func(r *OpenCorrectionRequest) { r.CounterpartyPrincipal = dec("1.00001") }},
	}
	for name, tc := range cases {
		req := ok
		tc.mut(&req)
		if _, err := ValidateOpenCorrection(tc.entry, req); !errors.Is(err, ErrCorrectionInvalid) {
			t.Errorf("%s: want ErrCorrectionInvalid, got %v", name, err)
		}
	}

	crossOK := ok
	crossOK.CounterpartyPrincipal = dec("360.5")
	c, err = ValidateOpenCorrection(cross, crossOK)
	if err != nil || c.CounterpartyPrincipal != "360.5" || c.CounterpartyCurrencyCode != "EUR" {
		t.Fatalf("cross-currency: %+v %v", c, err)
	}
	// The largest amount NUMERIC(18,4) stores is accepted.
	max := ok
	max.Principal = "99999999999999.9999"
	if _, err := ValidateOpenCorrection(same, max); err != nil {
		t.Fatalf("max principal refused: %v", err)
	}
}

func TestTR05d2DeriveAndExpectedLeg(t *testing.T) {
	entry := tr05d2Pair("USD", "EUR")
	c := &IntercompanyCorrection{Principal: "400", CurrencyCode: "USD", CounterpartyPrincipal: "360", CounterpartyCurrencyCode: "EUR"}
	c.Derive()
	if c.Status != CorrectionStatusIncomplete || len(c.MissingLegs) != 2 || c.Legs == nil {
		t.Fatalf("no legs: %+v", c)
	}
	src, err := c.ExpectedLeg(entry, LegSource)
	if err != nil || src.LegalEntityID != "le-a" || src.OriginalJournalID != "sj" || src.Amount != "400" || src.CurrencyCode != "USD" {
		t.Fatalf("source leg %+v %v", src, err)
	}
	if _, err := c.ExpectedLeg(entry, LegTarget); !errors.Is(err, ErrCorrectionTargetNotBooked) {
		t.Fatalf("target without journal: %v", err)
	}
	tj := "tj"
	entry.TargetJournalID = &tj
	tgt, err := c.ExpectedLeg(entry, LegTarget)
	if err != nil || tgt.LegalEntityID != "le-b" || tgt.OriginalJournalID != "tj" || tgt.Amount != "360" || tgt.CurrencyCode != "EUR" {
		t.Fatalf("target leg %+v %v", tgt, err)
	}
	if _, err := c.ExpectedLeg(entry, "both"); !errors.Is(err, ErrCorrectionInvalid) {
		t.Fatalf("bad leg: %v", err)
	}

	c.Legs = []CorrectionLeg{*src}
	c.Derive()
	if c.Status != CorrectionStatusIncomplete || len(c.MissingLegs) != 1 || c.MissingLegs[0] != LegTarget {
		t.Fatalf("one leg: %+v", c)
	}
	c.Legs = append(c.Legs, *tgt)
	c.Derive()
	if c.Status != CorrectionStatusComplete || len(c.MissingLegs) != 0 {
		t.Fatalf("two legs: %+v", c)
	}
}

func TestTR05d2SameContent(t *testing.T) {
	a := &IntercompanyCorrection{IntercompanyEntryID: "e", Principal: "400", CounterpartyPrincipal: "400", Reason: "r", EvidenceRef: "ev"}
	b := *a
	b.Principal = "400.0000"
	if !a.SameContent(&b) {
		t.Fatal("400 and 400.0000 are the same amount")
	}
	for name, mut := range map[string]func(c *IntercompanyCorrection){
		"entry":     func(c *IntercompanyCorrection) { c.IntercompanyEntryID = "f" },
		"principal": func(c *IntercompanyCorrection) { c.Principal = "400.0001" },
		"cp":        func(c *IntercompanyCorrection) { c.CounterpartyPrincipal = "399" },
		"reason":    func(c *IntercompanyCorrection) { c.Reason = "r2" },
		"evidence":  func(c *IntercompanyCorrection) { c.EvidenceRef = "ev2" },
	} {
		o := *a
		mut(&o)
		if a.SameContent(&o) {
			t.Errorf("%s: different content reported the same", name)
		}
	}
}

func TestTR05d2Residuals(t *testing.T) {
	e := &EntryCorrections{Amount: "1000", CounterpartyAmount: "900", Corrections: []IntercompanyCorrection{
		{Principal: "400", CounterpartyPrincipal: "360", Status: CorrectionStatusComplete},
		{Principal: "0.0001", CounterpartyPrincipal: "0.0001", Status: CorrectionStatusIncomplete},
	}}
	if err := e.Residuals(); err != nil {
		t.Fatal(err)
	}
	if e.CorrectedPrincipal != "400.0001" || e.UncorrectedPrincipal != "599.9999" ||
		e.CorrectedCounterpartyPrincipal != "360.0001" || e.UncorrectedCounterpartyPrincipal != "539.9999" || e.IncompleteCount != 1 {
		t.Fatalf("%+v", e)
	}
	empty := &EntryCorrections{Amount: "5", CounterpartyAmount: "5"}
	if err := empty.Residuals(); err != nil || empty.CorrectedPrincipal != "0" || empty.UncorrectedPrincipal != "5" {
		t.Fatalf("%+v %v", empty, err)
	}
}

func TestTR05d2ValidateLegRequest(t *testing.T) {
	ok := RecordCorrectionLegRequest{Leg: LegSource, CorrectionJournalID: "j", EvidenceRef: "ev"}
	if err := ValidateLegRequest(ok); err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]RecordCorrectionLegRequest{
		"leg":      {Leg: "SOURCE", CorrectionJournalID: "j", EvidenceRef: "ev"},
		"journal":  {Leg: LegTarget, CorrectionJournalID: " ", EvidenceRef: "ev"},
		"evidence": {Leg: LegTarget, CorrectionJournalID: "j", EvidenceRef: ""},
	} {
		if err := ValidateLegRequest(r); !errors.Is(err, ErrCorrectionInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func rat(s string) *big.Rat { r, _ := new(big.Rat).SetString(s); return r }

func TestTR05d2CorrectionMovement(t *testing.T) {
	// Directive example: payer A, receivable Dr 1000 originally; the
	// correction credits the receivable 400 (cash 390 + fee 10 debited).
	orig, found, err := IntercompanyNet([]NetLine{{Debit: "1000", Intercompany: true}, {Credit: "1000"}})
	if err != nil || !found || orig.Cmp(rat("1000")) != 0 {
		t.Fatalf("orig %v %v %v", orig, found, err)
	}
	corr, found, err := IntercompanyNet([]NetLine{{Debit: "390"}, {Debit: "10"}, {Credit: "400", Intercompany: true}})
	if err != nil || !found || corr.Cmp(rat("-400")) != 0 {
		t.Fatalf("corr %v %v %v", corr, found, err)
	}
	if err := CheckCorrectionMovement(orig, corr, rat("400")); err != nil {
		t.Fatalf("directive example refused: %v", err)
	}
	// Receiver B: payable credited 1000 originally, debited 400 back.
	if err := CheckCorrectionMovement(rat("-1000"), rat("400"), rat("400")); err != nil {
		t.Fatalf("receiver side refused: %v", err)
	}
	for name, tc := range map[string][3]string{
		"same direction":   {"1000", "400", "400"},
		"short":            {"1000", "-399.9999", "400"},
		"long":             {"1000", "-400.0001", "400"},
		"no movement":      {"1000", "0", "400"},
		"original nothing": {"0", "-400", "400"},
	} {
		if err := CheckCorrectionMovement(rat(tc[0]), rat(tc[1]), rat(tc[2])); !errors.Is(err, ErrCorrectionLegMismatch) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, found, _ := IntercompanyNet([]NetLine{{Debit: "5"}}); found {
		t.Fatal("no intercompany line reported found")
	}
	if _, _, err := IntercompanyNet([]NetLine{{Debit: "x", Intercompany: true}}); err == nil {
		t.Fatal("unreadable amount accepted")
	}
}

func TestTR05d2ReciprocalCorrectionIncompleteGroup(t *testing.T) {
	out, err := BuildReciprocalBalances("le-a", "le-b", "2026-12", []ReciprocalBalanceGroup{
		{MatchStatus: "ZZZ_UNKNOWN", SourceLegalEntityID: "le-a", TargetLegalEntityID: "le-b", CurrencyCode: "USD", Amount: "1"},
		{MatchStatus: ReciprocalStatusCorrectionIncomplete, SourceLegalEntityID: "le-a", TargetLegalEntityID: "le-b", CurrencyCode: "USD", Amount: "400"},
		// The store sums the pair (1000) and its correction (-400) into one group.
		{MatchStatus: MatchStatusMatched, SourceLegalEntityID: "le-a", TargetLegalEntityID: "le-b", CurrencyCode: "USD", Amount: "600"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, s := range out.ByMatchStatus {
		order = append(order, s.MatchStatus)
	}
	if strings.Join(order, ",") != "MATCHED,CORRECTION_INCOMPLETE,ZZZ_UNKNOWN" {
		t.Fatalf("order %v", order)
	}
	if out.ByMatchStatus[1].Net[0].Amount != "400" {
		t.Fatalf("%+v", out.ByMatchStatus[1])
	}
}
