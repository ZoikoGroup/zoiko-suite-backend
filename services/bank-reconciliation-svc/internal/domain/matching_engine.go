package domain

import (
	"fmt"
	"sort"
	"strings"

	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// BR-04b: the matching engine's exact passes. Pure and deterministic: it takes
// the run's candidate bank lines and book journals plus the pinned rules and
// returns a plan; it reads nothing, writes nothing and calls no service. The
// store executes the plan through RecordEngineMatch (which re-checks every
// match against the pin and the frozen populations) in one transaction.
//
// Principles (CTO directive D4.3, ZS-CONTROL-001 invariants 4 and 5):
//   - A match needs a UNIQUE candidate on BOTH sides. One bank line and two
//     book journals that qualify is ambiguity, not "pick the first"; so is two
//     bank lines and one journal. Nothing is ever picked between equals.
//   - Ambiguous and duplicate lines are quarantined for the rest of the run: a
//     weaker later pass cannot propose a match for evidence an earlier pass
//     found conflicting.
//   - Money is compared exactly (decimal strings, big rationals), never float.
//   - What a match may do (confirm or propose) is the pass's EFFECTIVE action
//     from the pinned rules, applied by RecordEngineMatch, not decided here.
//   - Only one-line to one-journal matches are made. Larger groups stay manual
//     until their cardinalities are tested and approved (D4.3).
//   - A tolerance pass is not run here: PlanToleranceMatches runs it after all
//     exact passes, over the frozen candidate window. No date is widened here.

// EngineBankLine is a candidate bank statement line.
type EngineBankLine struct {
	ID        string
	Reference string
	Amount    exact.Decimal
	Currency  string
	Date      string // statement date, YYYY-MM-DD
}

// EngineBookJournal is one journal's postings to the cash account in the run's
// frozen book population, netted. Reference and Date are empty when the
// journal's cash lines disagree on them (so a key or a date cannot be asserted).
type EngineBookJournal struct {
	JournalID string
	Reference string
	Amount    exact.Decimal
	Currency  string
	Date      string
}

// Why a line was set aside, stable reason codes.
const (
	EngineReasonDuplicateBankLines = "DUPLICATE_BANK_LINES"
	EngineReasonAmbiguousMatch     = "AMBIGUOUS_MATCH"
)

// EnginePlannedMatch is one unique 1:1 match the engine decided.
type EnginePlannedMatch struct {
	PassID     string
	Kind       PassKind
	Confidence string
	LineID     string
	JournalID  string
	Amount     exact.Decimal
	// FromWindow: the counterpart is a posting of the run's frozen candidate window (BR-04c), not of the as-of book population.
	FromWindow bool
}

// EngineException is a bank line the engine could not safely match and which a
// human must look at.
type EngineException struct {
	LineID string
	PassID string
	Code   string
	Detail string
}

// EnginePlan is the whole outcome of one engine run over a candidate set.
type EnginePlan struct {
	Matches    []EnginePlannedMatch
	Exceptions []EngineException
	// BookDuplicateJournals are journals that share reference, amount,
	// currency and date with another journal in the frozen book population
	// (a possible double posting). Reported only: the books are not this
	// service's to change, and the ambiguity rule already keeps them from
	// being matched to a single bank line.
	BookDuplicateJournals []string
	// SkippedPasses are rule-set passes the engine does not run (a tolerance
	// pass belongs to BR-04c) with the reason.
	SkippedPasses []string
	// Eligible counts what the engine considered.
	EligibleBankLines    int
	EligibleBookJournals int
}

// PlanExactMatches runs the pinned rules' exact passes in their order, without identity evidence: a STABLE_IDENTITY pass
// is skipped (reported in SkippedPasses).
func PlanExactMatches(rules MatchingRules, bank []EngineBankLine, book []EngineBookJournal) EnginePlan {
	return PlanMatches(rules, bank, book, nil)
}

// PlanMatches is PlanExactMatches with the run's frozen identity snapshot (BR-04e), which the STABLE_IDENTITY pass reads.
func PlanMatches(rules MatchingRules, bank []EngineBankLine, book []EngineBookJournal, identity *IdentitySnapshot) EnginePlan {
	plan := EnginePlan{}

	// Normalise and drop what cannot take part. A zero amount, a blank
	// currency or a missing id is not a candidate (nothing exact to compare).
	banks := make([]EngineBankLine, 0, len(bank))
	for _, b := range bank {
		b.ID, b.Reference, b.Currency = strings.TrimSpace(b.ID), strings.TrimSpace(b.Reference), strings.TrimSpace(b.Currency)
		if b.ID == "" || b.Currency == "" || b.Amount == "" || b.Amount.Sign() == 0 {
			continue
		}
		banks = append(banks, b)
	}
	books := make([]EngineBookJournal, 0, len(book))
	for _, j := range book {
		j.JournalID, j.Reference, j.Currency = strings.ToLower(strings.TrimSpace(j.JournalID)), strings.TrimSpace(j.Reference), strings.TrimSpace(j.Currency)
		if j.JournalID == "" || j.Currency == "" || j.Amount == "" || j.Amount.Sign() == 0 {
			continue
		}
		books = append(books, j)
	}
	// Deterministic order whatever the caller's.
	sort.Slice(banks, func(i, j int) bool { return banks[i].ID < banks[j].ID })
	sort.Slice(books, func(i, j int) bool { return books[i].JournalID < books[j].JournalID })
	plan.EligibleBankLines, plan.EligibleBookJournals = len(banks), len(books)

	bankLive := map[string]EngineBankLine{}
	for _, b := range banks {
		bankLive[b.ID] = b
	}
	bookLive := map[string]EngineBookJournal{}
	for _, j := range books {
		bookLive[j.JournalID] = j
	}

	for _, p := range rules.Passes {
		switch p.Kind {
		case PassDuplicates:
			planDuplicates(&plan, p, bankLive, bookLive)
		case PassExactKey:
			planKeyPass(&plan, p, p.Key, bankLive, bookLive)
		case PassExactAmountDate:
			planKeyPass(&plan, p, []string{"amount", "currency", "date"}, bankLive, bookLive)
		case PassStableIdentity:
			planIdentityPass(&plan, p, identity, bankLive, bookLive)
		case PassDateTolerance:
			// Runs after every exact pass, over the candidate window (PlanToleranceMatches); the store drives it.
		default:
			plan.SkippedPasses = append(plan.SkippedPasses, p.ID+": unknown pass kind")
		}
	}
	return plan
}

func bankKey(b EngineBankLine, fields []string) (string, bool) {
	return joinKey(fields, b.Reference, b.Amount, b.Currency, b.Date)
}

func bookKey(j EngineBookJournal, fields []string) (string, bool) {
	return joinKey(fields, j.Reference, j.Amount, j.Currency, j.Date)
}

// joinKey builds the exact key text for the named fields; ok is false when a
// named field is missing (a blank reference, a date the journal cannot assert):
// missing identity never matches.
func joinKey(fields []string, ref string, amount exact.Decimal, currency, date string) (string, bool) {
	parts := make([]string, 0, len(fields))
	for _, f := range fields {
		switch f {
		case "reference":
			if ref == "" {
				return "", false
			}
			parts = append(parts, "r="+ref)
		case "amount":
			// Canonical decimal: 100.0 and 100.00 are the same amount.
			parts = append(parts, "a="+canonicalAmount(amount))
		case "currency":
			parts = append(parts, "c="+currency)
		case "date":
			if date == "" {
				return "", false
			}
			parts = append(parts, "d="+date)
		}
	}
	// Length-prefix the parts so no value can imitate a separator.
	var sb strings.Builder
	for _, s := range parts {
		fmt.Fprintf(&sb, "%d:%s|", len(s), s)
	}
	return sb.String(), true
}

func amountText(a exact.Decimal) string {
	r := a.Rat()
	if r.IsInt() {
		return r.Num().String()
	}
	return r.FloatString(12) // scale <= 12 by the schema; trailing zeros trimmed below
}

func canonicalAmount(a exact.Decimal) string {
	s := amountText(a)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}

// planDuplicates sets aside bank lines that share reference, amount, currency
// and date with another bank line, and records journals that do on the book
// side. Lines with no reference are not judged duplicates (nothing says they
// are the same item); the key passes' uniqueness rule still stops them matching
// ambiguously.
func planDuplicates(plan *EnginePlan, p MatchingPass, bankLive map[string]EngineBankLine, bookLive map[string]EngineBookJournal) {
	fields := []string{"reference", "amount", "currency", "date"}
	byKey := map[string][]string{}
	for _, id := range sortedBankIDs(bankLive) {
		if k, ok := bankKey(bankLive[id], fields); ok {
			byKey[k] = append(byKey[k], id)
		}
	}
	for _, k := range sortedKeys(byKey) {
		ids := byKey[k]
		if len(ids) < 2 {
			continue
		}
		for _, id := range ids {
			plan.Exceptions = append(plan.Exceptions, EngineException{LineID: id, PassID: p.ID, Code: EngineReasonDuplicateBankLines,
				Detail: fmt.Sprintf("%d bank lines share reference, amount, currency and date", len(ids))})
			delete(bankLive, id)
		}
	}
	jByKey := map[string][]string{}
	for _, id := range sortedBookIDs(bookLive) {
		if k, ok := bookKey(bookLive[id], fields); ok {
			jByKey[k] = append(jByKey[k], id)
		}
	}
	for _, k := range sortedKeys(jByKey) {
		if ids := jByKey[k]; len(ids) > 1 {
			plan.BookDuplicateJournals = append(plan.BookDuplicateJournals, ids...)
		}
	}
	sort.Strings(plan.BookDuplicateJournals)
}

// planKeyPass matches, among what is still live, every key held by exactly one
// bank line and exactly one journal. A key held by more lines or journals on
// either side is ambiguous: its bank lines become exceptions and everything on
// both sides is withdrawn for the rest of the run.
func planKeyPass(plan *EnginePlan, p MatchingPass, fields []string, bankLive map[string]EngineBankLine, bookLive map[string]EngineBookJournal) {
	class, _ := ConfidenceClassFor(p.Kind)
	bankBy := map[string][]string{}
	for _, id := range sortedBankIDs(bankLive) {
		if k, ok := bankKey(bankLive[id], fields); ok {
			bankBy[k] = append(bankBy[k], id)
		}
	}
	bookBy := map[string][]string{}
	for _, id := range sortedBookIDs(bookLive) {
		if k, ok := bookKey(bookLive[id], fields); ok {
			bookBy[k] = append(bookBy[k], id)
		}
	}
	for _, k := range sortedKeys(bankBy) {
		lines, journals := bankBy[k], bookBy[k]
		switch {
		case len(journals) == 0:
			// Nothing to match: stays unmatched (an outstanding item).
		case len(lines) == 1 && len(journals) == 1:
			b, j := bankLive[lines[0]], bookLive[journals[0]]
			plan.Matches = append(plan.Matches, EnginePlannedMatch{PassID: p.ID, Kind: p.Kind, Confidence: class,
				LineID: b.ID, JournalID: j.JournalID, Amount: j.Amount})
			delete(bankLive, b.ID)
			delete(bookLive, j.JournalID)
		default:
			for _, id := range lines {
				plan.Exceptions = append(plan.Exceptions, EngineException{LineID: id, PassID: p.ID, Code: EngineReasonAmbiguousMatch,
					Detail: fmt.Sprintf("%d bank lines and %d journals qualify on the same %s", len(lines), len(journals), strings.Join(fields, "+"))})
				delete(bankLive, id)
			}
			for _, id := range journals {
				delete(bookLive, id)
			}
		}
	}
}

func sortedBankIDs(m map[string]EngineBankLine) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedBookIDs(m map[string]EngineBookJournal) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedKeys(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// EngineRunResult is what one RunMatchingEngine call recorded. Matches and
// Exceptions hold only what THIS call wrote: a repeat run over the same run
// records nothing and returns both empty.
type EngineRunResult struct {
	RunID                 string               `json:"run_id"`
	RuleVersionID         string               `json:"rule_version_id"`
	RuleVersion           int64                `json:"rule_version"`
	RulesSHA256           string               `json:"rules_sha256"`
	EligibleBankLines     int                  `json:"eligible_bank_lines"`
	EligibleBookJournals  int                  `json:"eligible_book_journals"`
	Matches               []EngineRunMatch     `json:"matches"`
	Exceptions            []EngineRunException `json:"exceptions"`
	BookDuplicateJournals []string             `json:"book_duplicate_journals"`
	SkippedPasses         []string             `json:"skipped_passes"`
}

// EngineRunMatch is one match group the engine recorded.
type EngineRunMatch struct {
	MatchGroupID string        `json:"match_group_id"`
	PassID       string        `json:"pass_id"`
	Confidence   string        `json:"confidence_class"`
	Status       string        `json:"status"` // CONFIRMED or PROPOSED
	LineID       string        `json:"statement_line_id"`
	JournalID    string        `json:"journal_id"`
	Amount       exact.Decimal `json:"amount"`
}

// EngineRunException is a line the engine set aside for a human.
type EngineRunException struct {
	LineID string `json:"statement_line_id"`
	PassID string `json:"pass_id"`
	Code   string `json:"code"`
	Detail string `json:"detail"`
}
