package domain

import (
	"strings"
	"testing"
)

var passID = MatchingPass{ID: "IDENT", Kind: PassStableIdentity, Action: PassActionConfirm}

func origin(journal, objectID string) IdentityOrigin {
	return IdentityOrigin{JournalID: journal, System: "payment-run-svc", ObjectType: "PAYMENT_INSTRUCTION", ObjectID: objectID}
}

func alias(line, payment, source string) IdentityAlias {
	return IdentityAlias{LineID: line, Reference: "BANKREF-" + line, PaymentID: payment, SourceReference: source, EvidenceID: "ev-" + payment, EvidenceHash: strings.Repeat("a", 64)}
}

func TestIdentity_UniqueVerifiedLinkMatches(t *testing.T) {
	snap := &IdentitySnapshot{Origins: []IdentityOrigin{origin("j1", "PI-1")}, Aliases: []IdentityAlias{alias("l1", "pay-1", "PI-1")}}
	p := PlanMatches(engRules(passID), []EngineBankLine{bl("l1", "BANKREF-l1", "-100.00", "2026-10-30")},
		[]EngineBookJournal{bj("j1", "ANY-TEXT", "-100", "2026-10-29")}, snap)
	got := matchPairs(p)
	if got["l1"] != "IDENT>j1" || len(p.Exceptions) != 0 {
		t.Fatalf("a unique verified identity with the same amount, currency and an eligible date matches: %v %v", got, p.Exceptions)
	}
	if p.Matches[0].Confidence != ConfidenceVerifiedIdentity {
		t.Fatalf("confidence %q", p.Matches[0].Confidence)
	}
	// The text of the references plays no part: identity comes from the verified chain.
}

func TestIdentity_NoSnapshotIsDormantAndSaysSo(t *testing.T) {
	p := PlanMatches(engRules(passID), []EngineBankLine{bl("l1", "R", "5", "2026-10-30")}, []EngineBookJournal{bj("j1", "R", "5", "2026-10-30")}, nil)
	if len(p.Matches) != 0 || len(p.Exceptions) != 0 || len(p.SkippedPasses) != 1 {
		t.Fatalf("no snapshot, no identity matching: %+v", p)
	}
	// And the exact-only entry point never runs the identity pass.
	q := PlanExactMatches(engRules(passID), []EngineBankLine{bl("l1", "R", "5", "2026-10-30")}, []EngineBookJournal{bj("j1", "R", "5", "2026-10-30")})
	if len(q.Matches) != 0 || len(q.SkippedPasses) != 1 {
		t.Fatalf("%+v", q)
	}
}

// Fail closed, every way identity can be unclear.
func TestIdentity_AmbiguityAndMismatchNeverMatch(t *testing.T) {
	line := func(id string) EngineBankLine { return bl(id, "R-"+id, "100", "2026-10-30") }
	journal := func(id string) EngineBookJournal { return bj(id, "x", "100", "2026-10-30") }
	cases := []struct {
		name  string
		snap  IdentitySnapshot
		lines []EngineBankLine
		books []EngineBookJournal
		code  string // exception code expected on l1 ("" = none)
	}{
		{"one reference resolves to two payments",
			IdentitySnapshot{Origins: []IdentityOrigin{origin("j1", "PI-1")}, Aliases: []IdentityAlias{alias("l1", "pay-1", "PI-1"), alias("l1", "pay-2", "PI-2")}},
			[]EngineBankLine{line("l1")}, []EngineBookJournal{journal("j1")}, EngineReasonAmbiguousIdentity},
		{"two journals share the origin",
			IdentitySnapshot{Origins: []IdentityOrigin{origin("j1", "PI-1"), origin("j2", "PI-1")}, Aliases: []IdentityAlias{alias("l1", "pay-1", "PI-1")}},
			[]EngineBankLine{line("l1")}, []EngineBookJournal{journal("j1"), journal("j2")}, EngineReasonAmbiguousIdentity},
		{"two lines resolve to one payment",
			IdentitySnapshot{Origins: []IdentityOrigin{origin("j1", "PI-1")}, Aliases: []IdentityAlias{alias("l1", "pay-1", "PI-1"), alias("l2", "pay-1", "PI-1")}},
			[]EngineBankLine{line("l1"), line("l2")}, []EngineBookJournal{journal("j1")}, EngineReasonAmbiguousIdentity},
		{"amount differs (a partial payment)",
			IdentitySnapshot{Origins: []IdentityOrigin{origin("j1", "PI-1")}, Aliases: []IdentityAlias{alias("l1", "pay-1", "PI-1")}},
			[]EngineBankLine{line("l1")}, []EngineBookJournal{bj("j1", "x", "99.99", "2026-10-30")}, EngineReasonIdentityMismatch},
		{"direction differs",
			IdentitySnapshot{Origins: []IdentityOrigin{origin("j1", "PI-1")}, Aliases: []IdentityAlias{alias("l1", "pay-1", "PI-1")}},
			[]EngineBankLine{line("l1")}, []EngineBookJournal{bj("j1", "x", "-100", "2026-10-30")}, EngineReasonIdentityMismatch},
		{"currency differs",
			IdentitySnapshot{Origins: []IdentityOrigin{origin("j1", "PI-1")}, Aliases: []IdentityAlias{alias("l1", "pay-1", "PI-1")}},
			[]EngineBankLine{line("l1")}, []EngineBookJournal{{JournalID: "j1", Reference: "x", Amount: journal("j1").Amount, Currency: "EUR", Date: "2026-10-30"}}, EngineReasonIdentityMismatch},
		{"journal dated after the bank line",
			IdentitySnapshot{Origins: []IdentityOrigin{origin("j1", "PI-1")}, Aliases: []IdentityAlias{alias("l1", "pay-1", "PI-1")}},
			[]EngineBankLine{line("l1")}, []EngineBookJournal{bj("j1", "x", "100", "2026-10-31")}, EngineReasonIdentityMismatch},
		{"journal date unknown",
			IdentitySnapshot{Origins: []IdentityOrigin{origin("j1", "PI-1")}, Aliases: []IdentityAlias{alias("l1", "pay-1", "PI-1")}},
			[]EngineBankLine{line("l1")}, []EngineBookJournal{bj("j1", "x", "100", "")}, EngineReasonIdentityMismatch},
		{"alias has no instruction reference",
			IdentitySnapshot{Origins: []IdentityOrigin{origin("j1", "")}, Aliases: []IdentityAlias{alias("l1", "pay-1", "")}},
			[]EngineBankLine{line("l1")}, []EngineBookJournal{journal("j1")}, EngineReasonAmbiguousIdentity},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			snap := c.snap
			p := PlanMatches(engRules(passID), c.lines, c.books, &snap)
			if len(p.Matches) != 0 {
				t.Fatalf("must not match: %+v", p.Matches)
			}
			if got := excCodes(p)["l1"]; got != "IDENT:"+c.code {
				t.Fatalf("l1 exception %q, want IDENT:%s (%v)", got, c.code, excCodes(p))
			}
		})
	}
}

func TestIdentity_NoOriginOrNoAliasLeavesTheLineAlone(t *testing.T) {
	// A verified payment with no ledger posting yet, and a journal with no origin: nothing to match, nothing to flag.
	snap := &IdentitySnapshot{Origins: []IdentityOrigin{origin("jX", "PI-OTHER")}, Aliases: []IdentityAlias{alias("l1", "pay-1", "PI-1")}}
	p := PlanMatches(engRules(passID), []EngineBankLine{bl("l1", "R", "100", "2026-10-30"), bl("l2", "R2", "50", "2026-10-30")},
		[]EngineBookJournal{bj("jX", "x", "100", "2026-10-30"), bj("jN", "x", "50", "2026-10-30")}, snap)
	if len(p.Matches) != 0 || len(p.Exceptions) != 0 {
		t.Fatalf("%+v", p)
	}
}

// A weaker pass cannot re-propose what the identity pass found ambiguous, and an earlier exact match is not re-used.
func TestIdentity_QuarantineAndPassOrder(t *testing.T) {
	snap := &IdentitySnapshot{Origins: []IdentityOrigin{origin("j1", "PI-1"), origin("j2", "PI-1")}, Aliases: []IdentityAlias{alias("l1", "pay-1", "PI-1")}}
	lines := []EngineBankLine{bl("l1", "R", "100", "2026-10-30")}
	books := []EngineBookJournal{bj("j1", "R", "100", "2026-10-30"), bj("j2", "z", "100", "2026-10-30")}
	p := PlanMatches(engRules(passID, passAD), lines, books, snap)
	if len(p.Matches) != 0 {
		t.Fatalf("the amount-date pass must not pick up what identity found ambiguous: %+v", p.Matches)
	}
	// An earlier exact pass takes the line: identity then has nothing live.
	snap2 := &IdentitySnapshot{Origins: []IdentityOrigin{origin("j1", "PI-1")}, Aliases: []IdentityAlias{alias("l1", "pay-1", "PI-1")}}
	q := PlanMatches(engRules(passKey, passID), []EngineBankLine{bl("l1", "R", "100", "2026-10-30")}, []EngineBookJournal{bj("j1", "R", "100", "2026-10-30")}, snap2)
	if got := matchPairs(q); len(got) != 1 || got["l1"] != "KEY>j1" {
		t.Fatalf("%v", got)
	}
}

func TestIdentity_PlanIsDeterministicWhateverTheInputOrder(t *testing.T) {
	snap := IdentitySnapshot{
		Origins: []IdentityOrigin{origin("j1", "PI-1"), origin("j2", "PI-2"), origin("j3", "PI-3")},
		Aliases: []IdentityAlias{alias("l1", "pay-1", "PI-1"), alias("l2", "pay-2", "PI-2"), alias("l3", "pay-3", "PI-3")},
	}
	lines := []EngineBankLine{bl("l1", "a", "1", "2026-10-30"), bl("l2", "b", "2", "2026-10-30"), bl("l3", "c", "3", "2026-10-30")}
	books := []EngineBookJournal{bj("j1", "a", "1", "2026-10-30"), bj("j2", "b", "2", "2026-10-30"), bj("j3", "c", "3", "2026-10-30")}
	a := PlanMatches(engRules(passID), lines, books, &snap)
	rev := IdentitySnapshot{Origins: []IdentityOrigin{snap.Origins[2], snap.Origins[1], snap.Origins[0]}, Aliases: []IdentityAlias{snap.Aliases[2], snap.Aliases[0], snap.Aliases[1]}}
	b := PlanMatches(engRules(passID), []EngineBankLine{lines[2], lines[0], lines[1]}, []EngineBookJournal{books[1], books[2], books[0]}, &rev)
	if len(a.Matches) != 3 || len(matchPairs(a)) != 3 {
		t.Fatalf("%v", matchPairs(a))
	}
	for k, v := range matchPairs(a) {
		if matchPairs(b)[k] != v {
			t.Fatalf("order changed the plan: %v vs %v", matchPairs(a), matchPairs(b))
		}
	}
	if snap.OriginsHash() != rev.OriginsHash() || snap.AliasesHash() != rev.AliasesHash() {
		t.Fatal("hashes must not depend on order")
	}
}

func TestIdentity_ResolveLinkIsTheStrictCheck(t *testing.T) {
	snap := IdentitySnapshot{Origins: []IdentityOrigin{origin("J1", "PI-1"), origin("j2", "PI-2")}, Aliases: []IdentityAlias{alias("l1", "pay-1", "PI-1")}}
	if l, ok := ResolveIdentityLink(snap, "l1", "j1"); !ok || l.PaymentID != "pay-1" || l.OriginID != "PI-1" || l.JournalID != "j1" {
		t.Fatalf("journal ids compare case-insensitively: %+v %v", l, ok)
	}
	for name, c := range map[string][2]string{"wrong journal": {"l1", "j2"}, "unknown line": {"l9", "j1"}, "unknown journal": {"l1", "j9"}} {
		if _, ok := ResolveIdentityLink(snap, c[0], c[1]); ok {
			t.Errorf("%s must not resolve", name)
		}
	}
	two := IdentitySnapshot{Origins: snap.Origins, Aliases: []IdentityAlias{alias("l1", "pay-1", "PI-1"), alias("l1", "pay-2", "PI-1")}}
	if _, ok := ResolveIdentityLink(two, "l1", "j1"); ok {
		t.Error("two payments for one line is not identity, even when they share an instruction")
	}
	blank := IdentitySnapshot{Origins: []IdentityOrigin{origin("j1", "")}, Aliases: []IdentityAlias{alias("l1", "pay-1", "")}}
	if _, ok := ResolveIdentityLink(blank, "l1", "j1"); ok {
		t.Error("blank == blank is not identity")
	}
}

func TestIdentity_HashesSeeEveryField(t *testing.T) {
	base := IdentitySnapshot{Origins: []IdentityOrigin{origin("j1", "PI-1")}, Aliases: []IdentityAlias{alias("l1", "pay-1", "PI-1")}}
	oh, ah := base.OriginsHash(), base.AliasesHash()
	mutO := []func(o *IdentityOrigin){func(o *IdentityOrigin) { o.JournalID = "j2" }, func(o *IdentityOrigin) { o.System = "x" },
		func(o *IdentityOrigin) { o.ObjectType = "x" }, func(o *IdentityOrigin) { o.ObjectID = "x" }}
	for i, m := range mutO {
		c := IdentitySnapshot{Origins: []IdentityOrigin{base.Origins[0]}}
		m(&c.Origins[0])
		if c.OriginsHash() == oh {
			t.Errorf("origin field %d is not in the hash", i)
		}
	}
	mutA := []func(a *IdentityAlias){func(a *IdentityAlias) { a.LineID = "x" }, func(a *IdentityAlias) { a.Reference = "x" },
		func(a *IdentityAlias) { a.PaymentID = "x" }, func(a *IdentityAlias) { a.SourceReference = "x" },
		func(a *IdentityAlias) { a.EvidenceID = "x" }, func(a *IdentityAlias) { a.EvidenceHash = "x" }, func(a *IdentityAlias) { a.MappingVersion = "x" }}
	for i, m := range mutA {
		c := IdentitySnapshot{Aliases: []IdentityAlias{base.Aliases[0]}}
		m(&c.Aliases[0])
		if c.AliasesHash() == ah {
			t.Errorf("alias field %d is not in the hash", i)
		}
	}
}
