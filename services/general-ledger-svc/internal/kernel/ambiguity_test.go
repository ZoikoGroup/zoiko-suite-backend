package kernel

// ACC-04 negative path "posting rule ambiguity": when two active rule sets claim one event on one date, the kernel
// refuses to choose (AK-RULE/AMBIGUOUS_RULE, naming both candidates) instead of posting under either.

import (
	"context"
	"testing"
	"time"
)

type ambRepo struct {
	Repo
	ev    *AccountingEvent
	bk    *Book
	rules []RuleSet
}

func (r *ambRepo) GetEvent(context.Context, string, string) (*AccountingEvent, error) { return r.ev, nil }
func (r *ambRepo) GetBook(context.Context, string, string) (*Book, error)             { return r.bk, nil }
func (r *ambRepo) ActiveRuleSets(context.Context, string, string, string, string, string, time.Time) ([]RuleSet, error) {
	return r.rules, nil
}

func TestTwoActiveRuleSetsAreRefusedNotChosen(t *testing.T) {
	a := rule(invoiceContent())
	b := rule(invoiceContent())
	b.RuleSetID, b.Name, b.Version = "r2", "ar-invoice-alt", "1.0.0"
	svc := &Service{Repo: &ambRepo{ev: event(okFacts()), bk: book(), rules: []RuleSet{*a, *b}}}

	_, err := svc.Evaluate(context.Background(), tenant, EvaluateRequest{AccountingEventID: "e1", BookID: "b1"}, nil)
	wantFam(t, err, FamRule, "AMBIGUOUS_RULE")
	e, _ := AsException(err)
	cands, _ := e.Facts["candidates"].([]string)
	if len(cands) != 2 || cands[0] != "ar-invoice 1.0.0" || cands[1] != "ar-invoice-alt 1.0.0" {
		t.Fatalf("both candidates are named: %v", e.Facts["candidates"])
	}
}
