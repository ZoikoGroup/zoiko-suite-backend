package domain

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"time"
)

// BR-04a: matching rule sets.
//
// A rule set describes HOW matching is done: which passes run, in what order,
// and what each may do on its own. It is a versioned, approved, digested
// document (the DATA-07 governance pattern, ZS-CONTROL-001 invariant 4: rules
// are "versioned and pinned to the run"). It deliberately carries no tolerance
// VALUE: the governed date tolerance lives in financial-control-svc and is
// referenced, so two services never hold competing tolerance configurations.
// And a pass that depends on a tolerance can never confirm a match by itself
// (invariant 5: "a tolerance never converts missing or unauthorized records
// into valid records"): it can only PROPOSE, for a human to confirm.

const (
	// MatchingContext is the context a governed tolerance must permit to be
	// pinned for bank-reconciliation matching.
	MatchingContext = "BANK_RECONCILIATION_MATCHING"
	// ToleranceSourceFinancialControl names the one authority for a tolerance.
	ToleranceSourceFinancialControl = "financial-control-svc"
	// MatchingRulesSchema is the rule document's schema version.
	MatchingRulesSchema = 1
	// AmbiguityLeaveUnmatched: when more than one candidate qualifies, none is
	// picked: the line stays for a human. The only value, by design.
	AmbiguityLeaveUnmatched = "LEAVE_UNMATCHED"

	maxMatchingPasses = 8
)

// PassKind is the closed set of matching passes a rule set may name.
type PassKind string

const (
	PassDuplicates      PassKind = "DUPLICATES"        // duplicate detection, before ordinary matching
	PassExactKey        PassKind = "EXACT_KEY"         // a stable key: reference + amount + currency
	PassExactAmountDate PassKind = "EXACT_AMOUNT_DATE" // exact signed amount, currency and date
	PassDateTolerance   PassKind = "DATE_TOLERANCE"    // exact amount within a governed date tolerance
	// PassStableIdentity (BR-04e, identity.go) is declared beside its planner.
)

// PassAction is what a pass may do with a unique candidate on its own.
type PassAction string

const (
	PassActionConfirm PassAction = "CONFIRM" // the match is established by the rule
	PassActionPropose PassAction = "PROPOSE" // a human must confirm
)

// Confidence classes: a deterministic classification of WHY a match exists,
// never a probability.
const (
	ConfidenceExactKey        = "EXACT_KEY"
	ConfidenceExactAmountDate = "EXACT_AMOUNT_DATE"
	ConfidenceWithinTolerance = "WITHIN_TOLERANCE"
)

// ConfidenceClassFor is the confidence class a match made by a pass of this
// kind carries. A duplicate detector makes no match, and "ambiguous" is the
// absence of one, so neither has a class.
func ConfidenceClassFor(kind PassKind) (string, bool) {
	switch kind {
	case PassExactKey:
		return ConfidenceExactKey, true
	case PassExactAmountDate:
		return ConfidenceExactAmountDate, true
	case PassDateTolerance:
		return ConfidenceWithinTolerance, true
	case PassStableIdentity:
		return ConfidenceVerifiedIdentity, true
	}
	return "", false
}

// EffectiveAction is what a pass may actually do with a unique candidate,
// whatever its text says: an EXACT_AMOUNT_DATE pass can only PROPOSE, and so
// can a tolerance pass. It is applied at execution, so a version approved
// before the validator forbade CONFIRM (immutable, digest-sealed) cannot
// confirm a match. Nothing a caller supplies enters it.
func (p MatchingPass) EffectiveAction() PassAction {
	if p.Kind == PassExactAmountDate || p.Kind == PassDateTolerance {
		return PassActionPropose
	}
	return p.Action
}

// ToleranceRef names the governed tolerance a pass depends on. No value.
type ToleranceRef struct {
	Source  string `json:"source"`
	Metric  string `json:"metric"`
	Context string `json:"context"`
}

// MatchingPass is one ordered step of a rule set.
type MatchingPass struct {
	ID        string        `json:"id"`
	Kind      PassKind      `json:"kind"`
	Action    PassAction    `json:"action,omitempty"`
	Key       []string      `json:"key,omitempty"`
	Tolerance *ToleranceRef `json:"tolerance,omitempty"`
}

// MatchingRules is the rule document. Its JSON field order is part of the
// digest recipe: schema, passes (in run order), ambiguity.
type MatchingRules struct {
	Schema    int            `json:"schema"`
	Passes    []MatchingPass `json:"passes"`
	Ambiguity string         `json:"ambiguity"`
}

// ErrInvalidMatchingRules: the rule document is malformed or breaks a rule.
var ErrInvalidMatchingRules = errorString("invalid matching rules")

var (
	passIDRe    = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,31}$`)
	metricRe    = regexp.MustCompile(`^[A-Z][A-Z0-9_]{2,63}$`)
	keyFieldSet = map[string]bool{"reference": true, "amount": true, "currency": true, "date": true}
)

func invalidRules(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalidMatchingRules}, a...)...)
}

// ParseMatchingRules decodes and validates a rule document. Strict: an unknown
// field (an inline tolerance value, a score, anything not in the schema) is
// refused, as is anything after the document.
func ParseMatchingRules(raw []byte) (MatchingRules, error) {
	r, err := decodeRules(raw)
	if err != nil {
		return MatchingRules{}, err
	}
	if err := r.Validate(); err != nil {
		return MatchingRules{}, err
	}
	return r, nil
}

// ParseStoredMatchingRules is ParseMatchingRules for a document already
// stored: it checks the document's structure but not the policy rules added
// after it may have been approved (today: an EXACT_AMOUNT_DATE pass cannot
// CONFIRM). An approved version is immutable and digest-sealed, so a version
// approved under an older validator must still load and verify; what it may
// do is bounded at execution by MatchingPass.EffectiveAction, not by
// rewriting it. New documents are never parsed with this.
func ParseStoredMatchingRules(raw []byte) (MatchingRules, error) {
	r, err := decodeRules(raw)
	if err != nil {
		return MatchingRules{}, err
	}
	if err := r.validate(false); err != nil {
		return MatchingRules{}, err
	}
	return r, nil
}

func decodeRules(raw []byte) (MatchingRules, error) {
	var r MatchingRules
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return MatchingRules{}, invalidRules("%v", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return MatchingRules{}, invalidRules("unexpected content after the document")
	}
	return r, nil
}

// Validate checks every rule of the document. Errors wrap ErrInvalidMatchingRules.
func (r MatchingRules) Validate() error { return r.validate(true) }

// validate checks the document. current adds the policy rules that apply to
// documents written now (see ParseStoredMatchingRules); the structural rules
// apply always.
func (r MatchingRules) validate(current bool) error {
	if r.Schema != MatchingRulesSchema {
		return invalidRules("schema must be %d", MatchingRulesSchema)
	}
	if r.Ambiguity != AmbiguityLeaveUnmatched {
		return invalidRules("ambiguity must be %q: a rule set never picks between equal candidates", AmbiguityLeaveUnmatched)
	}
	if n := len(r.Passes); n < 1 || n > maxMatchingPasses {
		return invalidRules("a rule set has 1 to %d passes, got %d", maxMatchingPasses, n)
	}
	ids := map[string]bool{}
	matchingPasses, tolerancePasses, identityPasses := 0, 0, 0
	for i, p := range r.Passes {
		if !passIDRe.MatchString(p.ID) {
			return invalidRules("pass %d: id %q must be 1 to 32 upper-case letters, digits or underscores, starting with a letter", i+1, p.ID)
		}
		if ids[p.ID] {
			return invalidRules("pass id %q is used twice", p.ID)
		}
		ids[p.ID] = true
		if p.Kind != PassDuplicates {
			matchingPasses++
		}
		if err := p.validate(current); err != nil {
			return err
		}
		if p.Kind == PassDateTolerance {
			tolerancePasses++
		}
		if p.Kind == PassStableIdentity {
			identityPasses++
		}
	}
	if matchingPasses == 0 {
		return invalidRules("a rule set needs at least one matching pass besides %s", PassDuplicates)
	}
	if identityPasses > 1 {
		return invalidRules("at most one %s pass is allowed", PassStableIdentity)
	}
	if tolerancePasses > 1 {
		return invalidRules("at most one %s pass is allowed (a run pins one tolerance)", PassDateTolerance)
	}
	return nil
}

func (p MatchingPass) validate(current bool) error {
	switch p.Kind {
	case PassDuplicates:
		if p.Action != "" || len(p.Key) != 0 || p.Tolerance != nil {
			return invalidRules("pass %s: %s takes no action, key or tolerance", p.ID, PassDuplicates)
		}
	case PassExactKey:
		if err := validateAction(p); err != nil {
			return err
		}
		if p.Tolerance != nil {
			return invalidRules("pass %s: an exact pass takes no tolerance", p.ID)
		}
		seen := map[string]bool{}
		for _, f := range p.Key {
			if !keyFieldSet[f] {
				return invalidRules("pass %s: key field %q is not one of reference, amount, currency, date", p.ID, f)
			}
			if seen[f] {
				return invalidRules("pass %s: key field %q is listed twice", p.ID, f)
			}
			seen[f] = true
		}
		// A key that leaves out the amount or the currency could "match"
		// different amounts or currencies: a tolerance by the back door.
		for _, need := range []string{"amount", "currency", "reference"} {
			if !seen[need] {
				return invalidRules("pass %s: an exact key must include %s", p.ID, need)
			}
		}
	case PassExactAmountDate:
		if err := validateAction(p); err != nil {
			return err
		}
		// Amount and date alone is not an authoritative key: no stable
		// reference is shared between a bank line and a ledger cash posting
		// (ADR-BR04-02/03), so such a pass can only propose to a human.
		if current && p.Action != PassActionPropose {
			return invalidRules("pass %s: an %s pass can only %s (amount and date are not an authoritative key; a human confirms)", p.ID, PassExactAmountDate, PassActionPropose)
		}
		if len(p.Key) != 0 || p.Tolerance != nil {
			return invalidRules("pass %s: %s takes no key or tolerance", p.ID, PassExactAmountDate)
		}
	case PassStableIdentity:
		// BR-04e: the key is the verified identity chain, not text a rule can name. It takes no key and no tolerance; a
		// rule set may let it confirm (a unique verified identity with the same amount, currency and date) or propose.
		if err := validateAction(p); err != nil {
			return err
		}
		if len(p.Key) != 0 || p.Tolerance != nil {
			return invalidRules("pass %s: %s takes no key or tolerance", p.ID, PassStableIdentity)
		}
	case PassDateTolerance:
		// Invariant 5: a tolerance never establishes a match on its own.
		if p.Action != PassActionPropose {
			return invalidRules("pass %s: a %s pass can only %s (a human confirms a tolerance-based match)", p.ID, PassDateTolerance, PassActionPropose)
		}
		if len(p.Key) != 0 {
			return invalidRules("pass %s: %s takes no key", p.ID, PassDateTolerance)
		}
		t := p.Tolerance
		if t == nil {
			return invalidRules("pass %s: a %s pass must reference its governed tolerance", p.ID, PassDateTolerance)
		}
		if t.Source != ToleranceSourceFinancialControl {
			return invalidRules("pass %s: the tolerance source must be %s", p.ID, ToleranceSourceFinancialControl)
		}
		if t.Context != MatchingContext {
			return invalidRules("pass %s: the tolerance context must be %s", p.ID, MatchingContext)
		}
		if !metricRe.MatchString(t.Metric) {
			return invalidRules("pass %s: tolerance metric %q must be 3 to 64 upper-case letters, digits or underscores", p.ID, t.Metric)
		}
	default:
		return invalidRules("pass %s: unknown kind %q", p.ID, p.Kind)
	}
	return nil
}

func validateAction(p MatchingPass) error {
	if p.Action != PassActionConfirm && p.Action != PassActionPropose {
		return invalidRules("pass %s: action must be %s or %s", p.ID, PassActionConfirm, PassActionPropose)
	}
	return nil
}

// UsesTolerance reports whether the rule set depends on a governed tolerance.
// A rule set that does not (exact passes only) can be pinned without
// financial-control-svc.
func (r MatchingRules) UsesTolerance() bool {
	_, ok := r.TolerancePass()
	return ok
}

// TolerancePass is the rule set's date-tolerance pass, if it has one.
func (r MatchingRules) TolerancePass() (MatchingPass, bool) {
	for _, p := range r.Passes {
		if p.Kind == PassDateTolerance {
			return p, true
		}
	}
	return MatchingPass{}, false
}

// Pass finds a pass by id.
func (r MatchingRules) Pass(id string) (MatchingPass, bool) {
	for _, p := range r.Passes {
		if p.ID == id {
			return p, true
		}
	}
	return MatchingPass{}, false
}

// canonical returns the document in its canonical form: the key fields of an
// exact key are a set, so they are sorted; passes keep their order (it is the
// order they run in).
func (r MatchingRules) canonical() MatchingRules {
	c := MatchingRules{Schema: r.Schema, Ambiguity: r.Ambiguity, Passes: make([]MatchingPass, len(r.Passes))}
	for i, p := range r.Passes {
		q := p
		if len(p.Key) > 0 {
			q.Key = append([]string(nil), p.Key...)
			sort.Strings(q.Key)
		}
		if p.Tolerance != nil {
			t := *p.Tolerance
			q.Tolerance = &t
		}
		c.Passes[i] = q
	}
	return c
}

// Digest is the lower-case hex SHA-256 of the canonical encoding. It is what a
// run pins and what a match records, and it is re-verified whenever a rule
// version is loaded: a stored document that no longer hashes to its sealed
// digest is an integrity failure, never silently used.
func (r MatchingRules) Digest() (string, error) { return r.digest(true) }

// StoredDigest is Digest for a stored document (see ParseStoredMatchingRules):
// the same canonical encoding and hash, without the policy rules added since it
// was approved, so a historical approved version still verifies against its
// sealed digest. Never used to seal a new version.
func (r MatchingRules) StoredDigest() (string, error) { return r.digest(false) }

func (r MatchingRules) digest(current bool) (string, error) {
	if err := r.validate(current); err != nil {
		return "", err
	}
	b, err := json.Marshal(r.canonical())
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// ── the governed tolerance a run pins ────────────────────────────────────────

// PinnedTolerance is a governed tolerance as resolved from
// financial-control-svc for a context and a date, with everything needed to
// prove later which approved tolerance a run used without asking
// financial-control again: the policy id and exact version, the metric and
// context, the values and basis, the effective date and resolution date, the
// approver, and the digest of the resolution.
type PinnedTolerance struct {
	PolicyID            string
	TenantID            string
	LegalEntityID       string
	Metric              string
	PolicyVersion       int
	AbsoluteTolerance   string
	PercentageTolerance string
	PercentageBase      string
	DateToleranceDays   int
	DateBasis           string
	Currency            string
	PermittedContexts   []string
	EffectiveFrom       string
	ApprovedBy          string
	ApprovedAt          time.Time
	Context             string
	AsOf                string // the resolution date
	PolicyDigest        string // as financial-control computed it
}

// toleranceDigestInput mirrors financial-control-svc's resolutionDigestInput
// field for field: the recipe is a contract between the two services.
type toleranceDigestInput struct {
	ToleranceID         string   `json:"tolerance_id"`
	TenantID            string   `json:"tenant_id"`
	LegalEntityID       string   `json:"legal_entity_id"`
	Metric              string   `json:"metric"`
	ToleranceVersion    int      `json:"tolerance_version"`
	AbsoluteTolerance   string   `json:"absolute_tolerance"`
	PercentageTolerance string   `json:"percentage_tolerance"`
	PercentageBase      string   `json:"percentage_base"`
	DateToleranceDays   int      `json:"date_tolerance_days"`
	DateBasis           string   `json:"date_basis"`
	Currency            string   `json:"currency"`
	PermittedContexts   []string `json:"permitted_contexts"`
	EffectiveFrom       string   `json:"effective_from"`
	ApprovedBy          string   `json:"approved_by"`
	ApprovedAt          string   `json:"approved_at"`
	Context             string   `json:"context"`
	AsOf                string   `json:"as_of"`
}

// ComputeDigest recomputes the resolution digest from the fields. The caller
// compares it with PolicyDigest: any difference means the answer (or the
// stored copy) was altered.
func (t PinnedTolerance) ComputeDigest() string {
	contexts := append([]string{}, t.PermittedContexts...)
	sort.Strings(contexts)
	b, err := json.Marshal(toleranceDigestInput{
		ToleranceID: t.PolicyID, TenantID: t.TenantID, LegalEntityID: t.LegalEntityID, Metric: t.Metric,
		ToleranceVersion: t.PolicyVersion, AbsoluteTolerance: t.AbsoluteTolerance, PercentageTolerance: t.PercentageTolerance,
		PercentageBase: t.PercentageBase, DateToleranceDays: t.DateToleranceDays, DateBasis: t.DateBasis, Currency: t.Currency,
		PermittedContexts: contexts, EffectiveFrom: t.EffectiveFrom, ApprovedBy: t.ApprovedBy,
		ApprovedAt: t.ApprovedAt.UTC().Format(time.RFC3339Nano), Context: t.Context, AsOf: t.AsOf,
	})
	if err != nil {
		return "" // unreachable: strings, ints and a slice of strings
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
