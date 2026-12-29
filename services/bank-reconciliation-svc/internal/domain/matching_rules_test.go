package domain_test

// BR-04a: a matching rule set is a versioned, approved, digested document
// describing HOW matching is done: which passes run, in what order, what each
// may do on its own. It never carries a tolerance value (the governed
// tolerance is referenced from financial-control-svc, one authority) and a
// pass that depends on a tolerance can never confirm by itself
// (ZS-CONTROL-001 invariant 5). These tests pin the document's validation and
// the digest recipe; the lifecycle is tested against Postgres in internal/store.

import (
	"errors"
	"strings"
	"testing"
	"time"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

const validRules = `{"schema":1,"passes":[
  {"id":"DUPLICATES","kind":"DUPLICATES"},
  {"id":"EXACT_KEY","kind":"EXACT_KEY","action":"CONFIRM","key":["reference","amount","currency"]},
  {"id":"EXACT_AMOUNT_DATE","kind":"EXACT_AMOUNT_DATE","action":"PROPOSE"},
  {"id":"DATE_TOLERANCE","kind":"DATE_TOLERANCE","action":"PROPOSE",
   "tolerance":{"source":"financial-control-svc","metric":"RECONCILIATION_CANDIDATE_DATE_MATCH","context":"BANK_RECONCILIATION_MATCHING"}}
 ],"ambiguity":"LEAVE_UNMATCHED"}`

// Computed independently of this code (SHA-256 of the canonical encoding
// below, in Python): the recipe is a contract, not whatever the encoder emits.
const validRulesCanonical = `{"schema":1,"passes":[{"id":"DUPLICATES","kind":"DUPLICATES"},{"id":"EXACT_KEY","kind":"EXACT_KEY","action":"CONFIRM","key":["amount","currency","reference"]},{"id":"EXACT_AMOUNT_DATE","kind":"EXACT_AMOUNT_DATE","action":"PROPOSE"},{"id":"DATE_TOLERANCE","kind":"DATE_TOLERANCE","action":"PROPOSE","tolerance":{"source":"financial-control-svc","metric":"RECONCILIATION_CANDIDATE_DATE_MATCH","context":"BANK_RECONCILIATION_MATCHING"}}],"ambiguity":"LEAVE_UNMATCHED"}`
const validRulesDigest = "d33a0903233af217cc317081a4903a49f53cc515bf0beff151c9b826586e7bfc"

func mustParse(t *testing.T, doc string) domain.MatchingRules {
	t.Helper()
	r, err := domain.ParseMatchingRules([]byte(doc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return r
}

func TestParseMatchingRules_ValidDocument(t *testing.T) {
	r := mustParse(t, validRules)
	if len(r.Passes) != 4 || r.Schema != 1 || r.Ambiguity != "LEAVE_UNMATCHED" {
		t.Fatalf("got %+v", r)
	}
	if !r.UsesTolerance() {
		t.Fatal("the rule set has a date-tolerance pass")
	}
	if p, ok := r.TolerancePass(); !ok || p.ID != "DATE_TOLERANCE" || p.Tolerance.Metric != "RECONCILIATION_CANDIDATE_DATE_MATCH" {
		t.Fatalf("tolerance pass: %+v %v", p, ok)
	}
	if p, ok := r.Pass("EXACT_KEY"); !ok || p.Action != domain.PassActionConfirm {
		t.Fatalf("pass lookup: %+v %v", p, ok)
	}
	if _, ok := r.Pass("NOPE"); ok {
		t.Fatal("an unknown pass must not be found")
	}

	exactOnly := mustParse(t, `{"schema":1,"passes":[{"id":"EXACT_AMOUNT_DATE","kind":"EXACT_AMOUNT_DATE","action":"PROPOSE"}],"ambiguity":"LEAVE_UNMATCHED"}`)
	if exactOnly.UsesTolerance() {
		t.Fatal("an exact-only rule set needs no tolerance (and so no financial-control)")
	}
}

// Each of these is refused, and refused as a matching-rules problem.
func TestParseMatchingRules_RefusesInvalidDocuments(t *testing.T) {
	tol := `"tolerance":{"source":"financial-control-svc","metric":"M_ONE","context":"BANK_RECONCILIATION_MATCHING"}`
	ok := `{"id":"EXACT_AMOUNT_DATE","kind":"EXACT_AMOUNT_DATE","action":"PROPOSE"}`
	wrap := func(passes string) string {
		return `{"schema":1,"passes":[` + passes + `],"ambiguity":"LEAVE_UNMATCHED"}`
	}
	many := make([]string, 9)
	for i := range many {
		many[i] = `{"id":"P` + string(rune('A'+i)) + `","kind":"EXACT_AMOUNT_DATE","action":"PROPOSE"}`
	}
	cases := map[string]string{
		"empty":                              ``,
		"not an object":                      `[]`,
		"trailing garbage":                   validRules + ` {}`,
		"wrong schema":                       `{"schema":2,"passes":[` + ok + `],"ambiguity":"LEAVE_UNMATCHED"}`,
		"no schema":                          `{"passes":[` + ok + `],"ambiguity":"LEAVE_UNMATCHED"}`,
		"no passes":                          wrap(``),
		"too many passes":                    wrap(strings.Join(many, ",")),
		"only duplicates":                    wrap(`{"id":"DUPLICATES","kind":"DUPLICATES"}`),
		"duplicate pass id":                  wrap(ok + `,` + ok),
		"lower-case pass id":                 wrap(`{"id":"exact","kind":"EXACT_AMOUNT_DATE","action":"PROPOSE"}`),
		"unknown kind":                       wrap(`{"id":"FUZZY","kind":"FUZZY_MATCH","action":"CONFIRM"}`),
		"unknown field":                      wrap(`{"id":"EXACT_AMOUNT_DATE","kind":"EXACT_AMOUNT_DATE","action":"PROPOSE","score":0.9}`),
		"missing ambiguity":                  `{"schema":1,"passes":[` + ok + `]}`,
		"first-candidate pick":               `{"schema":1,"passes":[` + ok + `],"ambiguity":"FIRST_CANDIDATE"}`,
		"duplicates with action":             wrap(`{"id":"DUPLICATES","kind":"DUPLICATES","action":"CONFIRM"},` + ok),
		"exact without action":               wrap(`{"id":"EXACT_AMOUNT_DATE","kind":"EXACT_AMOUNT_DATE"}`),
		"exact bad action":                   wrap(`{"id":"EXACT_AMOUNT_DATE","kind":"EXACT_AMOUNT_DATE","action":"AUTO"}`),
		"key without amount":                 wrap(`{"id":"K","kind":"EXACT_KEY","action":"CONFIRM","key":["reference","currency"]}`),
		"key without currency":               wrap(`{"id":"K","kind":"EXACT_KEY","action":"CONFIRM","key":["reference","amount"]}`),
		"key without reference":              wrap(`{"id":"K","kind":"EXACT_KEY","action":"CONFIRM","key":["amount","currency"]}`),
		"key with unknown field":             wrap(`{"id":"K","kind":"EXACT_KEY","action":"CONFIRM","key":["reference","amount","currency","memo"]}`),
		"key with duplicate":                 wrap(`{"id":"K","kind":"EXACT_KEY","action":"CONFIRM","key":["reference","amount","currency","amount"]}`),
		"exact key missing key":              wrap(`{"id":"K","kind":"EXACT_KEY","action":"CONFIRM"}`),
		"amount-date with key":               wrap(`{"id":"EXACT_AMOUNT_DATE","kind":"EXACT_AMOUNT_DATE","action":"PROPOSE","key":["amount"]}`),
		"exact with tolerance":               wrap(`{"id":"EXACT_AMOUNT_DATE","kind":"EXACT_AMOUNT_DATE","action":"PROPOSE",` + tol + `}`),
		"tolerance pass confirms":            wrap(`{"id":"D","kind":"DATE_TOLERANCE","action":"CONFIRM",` + tol + `}`),
		"tolerance without action":           wrap(`{"id":"D","kind":"DATE_TOLERANCE",` + tol + `}`),
		"tolerance pass without a reference": wrap(`{"id":"D","kind":"DATE_TOLERANCE","action":"PROPOSE"}`),
		"tolerance other source":             wrap(`{"id":"D","kind":"DATE_TOLERANCE","action":"PROPOSE","tolerance":{"source":"env","metric":"M_ONE","context":"BANK_RECONCILIATION_MATCHING"}}`),
		"tolerance other context":            wrap(`{"id":"D","kind":"DATE_TOLERANCE","action":"PROPOSE","tolerance":{"source":"financial-control-svc","metric":"M_ONE","context":"ADVISORY_CANDIDATE_SEARCH"}}`),
		"tolerance empty metric":             wrap(`{"id":"D","kind":"DATE_TOLERANCE","action":"PROPOSE","tolerance":{"source":"financial-control-svc","metric":"","context":"BANK_RECONCILIATION_MATCHING"}}`),
		"tolerance bad metric":               wrap(`{"id":"D","kind":"DATE_TOLERANCE","action":"PROPOSE","tolerance":{"source":"financial-control-svc","metric":"lower","context":"BANK_RECONCILIATION_MATCHING"}}`),
		"inline tolerance value":             wrap(`{"id":"D","kind":"DATE_TOLERANCE","action":"PROPOSE","tolerance":{"source":"financial-control-svc","metric":"M_ONE","context":"BANK_RECONCILIATION_MATCHING","days":30}}`),
		"identity without action":            wrap(`{"id":"I","kind":"STABLE_IDENTITY"}`),
		"identity bad action":                wrap(`{"id":"I","kind":"STABLE_IDENTITY","action":"AUTO"}`),
		"identity with key":                  wrap(`{"id":"I","kind":"STABLE_IDENTITY","action":"CONFIRM","key":["amount"]}`),
		"identity with tolerance":            wrap(`{"id":"I","kind":"STABLE_IDENTITY","action":"CONFIRM",` + tol + `}`),
		"two identity passes":                wrap(`{"id":"I1","kind":"STABLE_IDENTITY","action":"CONFIRM"},{"id":"I2","kind":"STABLE_IDENTITY","action":"PROPOSE"}`),
		"two tolerance passes": wrap(`{"id":"D1","kind":"DATE_TOLERANCE","action":"PROPOSE",` + tol + `},` +
			`{"id":"D2","kind":"DATE_TOLERANCE","action":"PROPOSE",` + tol + `}`),
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := domain.ParseMatchingRules([]byte(doc))
			if err == nil {
				t.Fatalf("must be refused: %s", doc)
			}
			if !errors.Is(err, domain.ErrInvalidMatchingRules) {
				t.Fatalf("must be reported as ErrInvalidMatchingRules, got %v", err)
			}
		})
	}
}

// The recipe, written out: a canonical JSON object (struct order, key list
// sorted, no whitespace) whose SHA-256 pins the content.
func TestMatchingRules_DigestRecipe(t *testing.T) {
	r := mustParse(t, validRules)
	got, err := r.Digest()
	if err != nil {
		t.Fatal(err)
	}
	if got != validRulesDigest {
		t.Fatalf("digest %s, want %s (recipe drifted; the canonical form is %s)", got, validRulesDigest, validRulesCanonical)
	}
}

// What must not change the digest: how the document was written. What must:
// any change to its meaning, including the order of passes (it is the order
// they run in).
func TestMatchingRules_DigestIsAboutMeaningNotFormatting(t *testing.T) {
	base, _ := mustParse(t, validRules).Digest()

	reordered := `{"ambiguity":"LEAVE_UNMATCHED","passes":[
	  {"kind":"DUPLICATES","id":"DUPLICATES"},
	  {"key":["currency","reference","amount"],"action":"CONFIRM","kind":"EXACT_KEY","id":"EXACT_KEY"},
	  {"action":"PROPOSE","kind":"EXACT_AMOUNT_DATE","id":"EXACT_AMOUNT_DATE"},
	  {"tolerance":{"context":"BANK_RECONCILIATION_MATCHING","metric":"RECONCILIATION_CANDIDATE_DATE_MATCH","source":"financial-control-svc"},
	   "action":"PROPOSE","kind":"DATE_TOLERANCE","id":"DATE_TOLERANCE"}],"schema":1}`
	if d, _ := mustParse(t, reordered).Digest(); d != base {
		t.Error("member order, whitespace and the order of key fields are formatting: the digest must not change")
	}

	changed := map[string]string{
		"pass order": strings.Replace(strings.Replace(validRules, `{"id":"EXACT_KEY"`, `{"id":"TMP"`, 1), `{"id":"EXACT_AMOUNT_DATE","kind":"EXACT_AMOUNT_DATE","action":"PROPOSE"},`, ``, 1),
		"action":     strings.Replace(validRules, `"id":"EXACT_KEY","kind":"EXACT_KEY","action":"CONFIRM"`, `"id":"EXACT_KEY","kind":"EXACT_KEY","action":"PROPOSE"`, 1),
		"metric":     strings.Replace(validRules, `RECONCILIATION_CANDIDATE_DATE_MATCH`, `RECONCILIATION_OTHER_METRIC`, 1),
		"pass id":    strings.Replace(validRules, `"id":"EXACT_AMOUNT_DATE"`, `"id":"EXACT_AMT_DATE"`, 1),
		"key set":    strings.Replace(validRules, `["reference","amount","currency"]`, `["reference","amount","currency","date"]`, 1),
	}
	for name, doc := range changed {
		r, err := domain.ParseMatchingRules([]byte(doc))
		if err != nil {
			continue // the variation itself is invalid; covered above
		}
		if d, _ := r.Digest(); d == base {
			t.Errorf("changing %s must change the digest", name)
		}
	}
	swapped := mustParse(t, validRules)
	swapped.Passes[1], swapped.Passes[2] = swapped.Passes[2], swapped.Passes[1]
	if d, _ := swapped.Digest(); d == base {
		t.Error("the order of passes is the order they run in: swapping two must change the digest")
	}
}

func TestConfidenceClassFor(t *testing.T) {
	for kind, want := range map[domain.PassKind]string{
		domain.PassExactKey: "EXACT_KEY", domain.PassExactAmountDate: "EXACT_AMOUNT_DATE", domain.PassDateTolerance: "WITHIN_TOLERANCE", domain.PassStableIdentity: "VERIFIED_IDENTITY"} {
		if got, ok := domain.ConfidenceClassFor(kind); !ok || got != want {
			t.Errorf("%s: got %q %v, want %q", kind, got, ok, want)
		}
	}
	// A duplicate detector produces no match, and "ambiguous" is the absence of one.
	for _, kind := range []domain.PassKind{domain.PassDuplicates, "AMBIGUOUS", "", "FUZZY"} {
		if _, ok := domain.ConfidenceClassFor(kind); ok {
			t.Errorf("%q must have no confidence class", kind)
		}
	}
}

// ── the governed tolerance a run pins (BR-04a; financial-control XC-10) ───────

func pinnedFixture() domain.PinnedTolerance {
	return domain.PinnedTolerance{
		PolicyID: "tol-1", TenantID: "t-1", LegalEntityID: "e-1", Metric: "RECONCILIATION_CANDIDATE_DATE_MATCH", PolicyVersion: 3,
		AbsoluteTolerance: "0.00", PercentageTolerance: "0", PercentageBase: "", DateToleranceDays: 3, DateBasis: "CALENDAR", Currency: "EUR",
		PermittedContexts: []string{"BANK_RECONCILIATION_MATCHING", "ADVISORY_CANDIDATE_SEARCH"}, EffectiveFrom: "2026-12-01",
		ApprovedBy: "checker-1", ApprovedAt: time.Date(2026, 11, 20, 9, 30, 15, 123456000, time.UTC),
		Context: "BANK_RECONCILIATION_MATCHING", AsOf: "2026-12-03",
	}
}

// Cross-service contract: financial-control-svc computes this digest and this
// service recomputes it. The expected value was computed independently from
// the recipe financial-control's own test writes out byte for byte, so the two
// services agree on it (a change on either side fails one of the two tests).
func TestPinnedTolerance_DigestMatchesFinancialControl(t *testing.T) {
	const fromFinancialControl = "8551bcdeefec4c13bd4cf0ea25b6a5ff9704bf55c02aa52096132133b1e18901"
	if got := pinnedFixture().ComputeDigest(); got != fromFinancialControl {
		t.Fatalf("digest %s, want %s: the cross-service recipe drifted", got, fromFinancialControl)
	}
}

func TestPinnedTolerance_DigestSensitivity(t *testing.T) {
	base := pinnedFixture().ComputeDigest()
	for name, mutate := range map[string]func(*domain.PinnedTolerance){
		"days":      func(p *domain.PinnedTolerance) { p.DateToleranceDays = 4 },
		"version":   func(p *domain.PinnedTolerance) { p.PolicyVersion = 4 },
		"approver":  func(p *domain.PinnedTolerance) { p.ApprovedBy = "someone-else" },
		"approved":  func(p *domain.PinnedTolerance) { p.ApprovedAt = p.ApprovedAt.Add(time.Nanosecond) },
		"contexts":  func(p *domain.PinnedTolerance) { p.PermittedContexts = []string{"BANK_RECONCILIATION_MATCHING"} },
		"as of":     func(p *domain.PinnedTolerance) { p.AsOf = "2026-12-04" },
		"context":   func(p *domain.PinnedTolerance) { p.Context = "ADVISORY_CANDIDATE_SEARCH" },
		"effective": func(p *domain.PinnedTolerance) { p.EffectiveFrom = "2026-12-02" },
		"tenant":    func(p *domain.PinnedTolerance) { p.TenantID = "t-2" },
		"entity":    func(p *domain.PinnedTolerance) { p.LegalEntityID = "e-2" },
		"basis":     func(p *domain.PinnedTolerance) { p.DateBasis = "BUSINESS" },
	} {
		p := pinnedFixture()
		p.PermittedContexts = append([]string(nil), p.PermittedContexts...)
		mutate(&p)
		if p.ComputeDigest() == base {
			t.Errorf("changing %s must change the digest", name)
		}
	}
	p := pinnedFixture()
	p.ApprovedAt = p.ApprovedAt.In(time.FixedZone("IST", 5*3600+1800))
	if p.ComputeDigest() != base {
		t.Error("approved_at is an instant: its time zone must not change the digest")
	}
}

func TestParseMatchingRules_StableIdentityPassIsValid(t *testing.T) {
	for _, action := range []string{"CONFIRM", "PROPOSE"} {
		r, err := domain.ParseMatchingRules([]byte(`{"schema":1,"passes":[{"id":"IDENT","kind":"STABLE_IDENTITY","action":"` + action + `"}],"ambiguity":"LEAVE_UNMATCHED"}`))
		if err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		if got := r.Passes[0].EffectiveAction(); string(got) != action {
			t.Fatalf("effective action %q, want %q", got, action)
		}
		if r.UsesTolerance() {
			t.Fatal("an identity pass needs no governed tolerance")
		}
	}
}
