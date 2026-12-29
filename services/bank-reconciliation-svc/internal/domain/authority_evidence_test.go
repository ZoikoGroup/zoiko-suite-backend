package domain

import (
	"context"
	"testing"
	"time"
)

func TestCheckObligations(t *testing.T) {
	cases := []struct {
		name string
		obl  []string
		ok   bool
	}{
		{"none", nil, true},
		{"independent review satisfied by SoD", []string{"REQUIRE_INDEPENDENT_REVIEW"}, true},
		{"evidence tag", []string{"EVIDENCE_TAG:BREAK_GLASS:incident=I-1"}, true},
		{"compensating control", []string{"COMPENSATING_CONTROL:CC-9"}, true},
		{"unknown obligation fails closed", []string{"RECORD_HIGH_RISK_EVIDENCE", "WIRE_TRANSFER_HOLD"}, false},
		{"prefix is not a match", []string{"EVIDENCE_TAGS"}, false},
	}
	for _, c := range cases {
		d := AuthorityDecision{Obligations: c.obl}
		if got := d.CheckObligations() == nil; got != c.ok {
			t.Errorf("%s: ok=%v, want %v", c.name, got, c.ok)
		}
	}
}

func TestCheckLive(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	past, future := now.Add(-time.Second), now.Add(time.Second)
	if err := (&AuthorityDecision{}).CheckLive(now); err != nil {
		t.Errorf("no expiry must be live: %v", err)
	}
	if err := (&AuthorityDecision{ExpiresAt: &future}).CheckLive(now); err != nil {
		t.Errorf("future expiry must be live: %v", err)
	}
	if err := (&AuthorityDecision{ExpiresAt: &past}).CheckLive(now); err != ErrAuthorityDecisionExpired {
		t.Errorf("past expiry must refuse, got %v", err)
	}
	exact := now
	if err := (&AuthorityDecision{ExpiresAt: &exact}).CheckLive(now); err != ErrAuthorityDecisionExpired {
		t.Errorf("expiry at the instant must refuse, got %v", err)
	}
}

func TestSortedUnique(t *testing.T) {
	got := SortedUnique([]string{"b", "a", "b", "c", "a"})
	if len(got) != 3 || got[0] != "a" || got[1] != "b" || got[2] != "c" {
		t.Errorf("got %v", got)
	}
	if got := SortedUnique(nil); got == nil || len(got) != 0 {
		t.Errorf("nil input must give empty non-nil slice, got %#v", got)
	}
}

func TestAuthorityDecisionContext(t *testing.T) {
	if _, ok := AuthorityDecisionFrom(context.Background()); ok {
		t.Fatal("empty context must carry no decision")
	}
	ctx := WithAuthorityDecision(context.Background(), AuthorityDecision{DecisionID: "d-1"})
	if d, ok := AuthorityDecisionFrom(ctx); !ok || d.DecisionID != "d-1" {
		t.Fatalf("got %+v %v", d, ok)
	}
}
