package domain_test

// BR-04a safety gap: an EXACT_AMOUNT_DATE pass can only PROPOSE (amount and
// date are not an authoritative key; ADR-BR04-02/03). Two protections: the
// validator refuses CONFIRM on it, and execution independently bounds it to
// PROPOSE, so a version approved under the older validator (immutable,
// digest-sealed) still loads and verifies but cannot confirm a match.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

const legacyConfirmDoc = `{"schema":1,"passes":[
  {"id":"EXACT1","kind":"EXACT_KEY","action":"CONFIRM","key":["reference","amount","currency"]},
  {"id":"AMTDATE","kind":"EXACT_AMOUNT_DATE","action":"CONFIRM"}],"ambiguity":"LEAVE_UNMATCHED"}`

// The canonical encoding the previous validator sealed for that document,
// written out by hand (key list sorted, no whitespace): the digest below is
// SHA-256 of these bytes, computed here and not by the code under test.
const legacyConfirmCanonical = `{"schema":1,"passes":[{"id":"EXACT1","kind":"EXACT_KEY","action":"CONFIRM","key":["amount","currency","reference"]},{"id":"AMTDATE","kind":"EXACT_AMOUNT_DATE","action":"CONFIRM"}],"ambiguity":"LEAVE_UNMATCHED"}`

func TestAmountDatePass_ValidationAllowsOnlyPropose(t *testing.T) {
	wrap := func(pass string) string {
		return `{"schema":1,"passes":[` + pass + `],"ambiguity":"LEAVE_UNMATCHED"}`
	}
	if _, err := domain.ParseMatchingRules([]byte(wrap(`{"id":"AMTDATE","kind":"EXACT_AMOUNT_DATE","action":"PROPOSE"}`))); err != nil {
		t.Fatalf("PROPOSE must be accepted: %v", err)
	}
	for name, pass := range map[string]string{
		"CONFIRM":        `{"id":"AMTDATE","kind":"EXACT_AMOUNT_DATE","action":"CONFIRM"}`,
		"no action":      `{"id":"AMTDATE","kind":"EXACT_AMOUNT_DATE"}`,
		"unknown action": `{"id":"AMTDATE","kind":"EXACT_AMOUNT_DATE","action":"AUTO"}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := domain.ParseMatchingRules([]byte(wrap(pass)))
			if !errors.Is(err, domain.ErrInvalidMatchingRules) {
				t.Fatalf("got %v, want ErrInvalidMatchingRules", err)
			}
		})
	}
	// The same document through Validate and Digest (what publishing uses).
	r := domain.MatchingRules{Schema: 1, Ambiguity: domain.AmbiguityLeaveUnmatched, Passes: []domain.MatchingPass{
		{ID: "AMTDATE", Kind: domain.PassExactAmountDate, Action: domain.PassActionConfirm}}}
	if err := r.Validate(); !errors.Is(err, domain.ErrInvalidMatchingRules) || !strings.Contains(err.Error(), "can only PROPOSE") {
		t.Fatalf("Validate: %v", err)
	}
	if _, err := r.Digest(); !errors.Is(err, domain.ErrInvalidMatchingRules) {
		t.Fatalf("a new version can never be sealed with CONFIRM on this pass: %v", err)
	}
}

// EXACT_KEY keeps both actions.
func TestExactKeyPass_ConfirmStillValid(t *testing.T) {
	for _, action := range []string{"CONFIRM", "PROPOSE"} {
		doc := `{"schema":1,"passes":[{"id":"EXACT1","kind":"EXACT_KEY","action":"` + action + `","key":["amount","currency","reference"]}],"ambiguity":"LEAVE_UNMATCHED"}`
		if _, err := domain.ParseMatchingRules([]byte(doc)); err != nil {
			t.Fatalf("EXACT_KEY %s must stay valid: %v", action, err)
		}
	}
}

// A version approved under the old validator must keep loading and verifying
// against its sealed digest (it is immutable), though new documents cannot be
// written that way.
func TestStoredRules_LegacyConfirmStillLoadsAndVerifies(t *testing.T) {
	sum := sha256.Sum256([]byte(legacyConfirmCanonical))
	sealed := hex.EncodeToString(sum[:])

	if _, err := domain.ParseMatchingRules([]byte(legacyConfirmDoc)); !errors.Is(err, domain.ErrInvalidMatchingRules) {
		t.Fatalf("a new document with CONFIRM must be refused: %v", err)
	}
	r, err := domain.ParseStoredMatchingRules([]byte(legacyConfirmDoc))
	if err != nil {
		t.Fatalf("the stored document must load: %v", err)
	}
	got, err := r.StoredDigest()
	if err != nil {
		t.Fatal(err)
	}
	if got != sealed {
		t.Fatalf("stored digest %s, want the sealed %s", got, sealed)
	}
	if _, err := r.Digest(); err == nil {
		t.Fatal("Digest (used to seal NEW versions) must still refuse it")
	}
	if err := r.Validate(); err == nil {
		t.Fatal("Validate (the current rules) must still refuse it, e.g. before a draft is approved")
	}
	// The stored parser is not a loophole: structural rules still apply.
	for name, doc := range map[string]string{
		"unknown field":       `{"schema":1,"passes":[{"id":"A","kind":"EXACT_AMOUNT_DATE","action":"CONFIRM","score":1}],"ambiguity":"LEAVE_UNMATCHED"}`,
		"amount-date has key": `{"schema":1,"passes":[{"id":"A","kind":"EXACT_AMOUNT_DATE","action":"CONFIRM","key":["amount"]}],"ambiguity":"LEAVE_UNMATCHED"}`,
		"no action":           `{"schema":1,"passes":[{"id":"A","kind":"EXACT_AMOUNT_DATE"}],"ambiguity":"LEAVE_UNMATCHED"}`,
		"wrong ambiguity":     `{"schema":1,"passes":[{"id":"A","kind":"EXACT_AMOUNT_DATE","action":"CONFIRM"}],"ambiguity":"PICK_FIRST"}`,
		"trailing content":    legacyConfirmDoc + ` {}`,
		"tolerance confirm":   `{"schema":1,"passes":[{"id":"A","kind":"DATE_TOLERANCE","action":"CONFIRM","tolerance":{"source":"financial-control-svc","metric":"RECON_DATE_MATCH","context":"BANK_RECONCILIATION_MATCHING"}}],"ambiguity":"LEAVE_UNMATCHED"}`,
	} {
		if _, err := domain.ParseStoredMatchingRules([]byte(doc)); !errors.Is(err, domain.ErrInvalidMatchingRules) {
			t.Errorf("%s: stored parser got %v, want ErrInvalidMatchingRules", name, err)
		}
	}
	// And a different meaning is still a different digest.
	proposing, _ := domain.ParseMatchingRules([]byte(strings.Replace(legacyConfirmDoc, `"kind":"EXACT_AMOUNT_DATE","action":"CONFIRM"`, `"kind":"EXACT_AMOUNT_DATE","action":"PROPOSE"`, 1)))
	if d, _ := proposing.Digest(); d == sealed {
		t.Fatal("changing an action must change the digest")
	}
}

func TestEffectiveAction(t *testing.T) {
	for _, c := range []struct {
		name string
		pass domain.MatchingPass
		want domain.PassAction
	}{
		{"amount-date CONFIRM is bounded to PROPOSE", domain.MatchingPass{Kind: domain.PassExactAmountDate, Action: domain.PassActionConfirm}, domain.PassActionPropose},
		{"amount-date PROPOSE", domain.MatchingPass{Kind: domain.PassExactAmountDate, Action: domain.PassActionPropose}, domain.PassActionPropose},
		{"amount-date with no action is still not CONFIRM", domain.MatchingPass{Kind: domain.PassExactAmountDate}, domain.PassActionPropose},
		{"tolerance CONFIRM is bounded to PROPOSE", domain.MatchingPass{Kind: domain.PassDateTolerance, Action: domain.PassActionConfirm}, domain.PassActionPropose},
		{"exact key CONFIRM is unchanged", domain.MatchingPass{Kind: domain.PassExactKey, Action: domain.PassActionConfirm}, domain.PassActionConfirm},
		{"exact key PROPOSE is unchanged", domain.MatchingPass{Kind: domain.PassExactKey, Action: domain.PassActionPropose}, domain.PassActionPropose},
	} {
		if got := c.pass.EffectiveAction(); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
