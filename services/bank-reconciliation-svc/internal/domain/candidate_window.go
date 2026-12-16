package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// BR-04c (CTO directive D4.4): the frozen candidate window. A second population,
// separate from the as-of book population, holding the cash account's postings
// in the days up to the statement date. The date-tolerance pass reads only it.
// It changes neither the as-of population, its hash, the balance proof nor any
// certificate. Frozen means COPIED: the lines are stored with the window, so
// what the run saw is the stored evidence, not something re-derived from the
// ledger later.

var (
	ErrCandidateWindowNotFrozen     = errorString("the run has no frozen candidate window")
	ErrCandidateWindowExists        = errorString("the run's candidate window is already frozen")
	ErrCandidateWindowNotNeeded     = errorString("the run's pinned tolerance is zero days (or the rules have no tolerance pass): there is no window to freeze")
	ErrCandidateWindowSourceMissing = errorString("the ledger source cannot read a candidate window")
	ErrCandidateWindowIntegrity     = errorString("the stored candidate window no longer matches its recorded hash")
)

// WindowItem is one posting in a candidate window.
type WindowItem struct {
	RecordID        string
	JournalID       string
	Reference       string
	AccountCode     string
	Amount          exact.Decimal
	Currency        string
	TransactionDate string // YYYY-MM-DD
	PostedAt        string // RFC 3339 UTC; "" when the ledger did not say
	JournalStatus   string // FINALIZED, REVERSED, ...
	ReversalOf      string // journal id this journal reverses, "" if none
	InAsOf          bool   // the posting is also in the run's as-of book population (set from the stored line)
}

// CandidateWindow is what the ledger answered for [DateFrom, DateTo].
type CandidateWindow struct {
	CashAccountCode string
	DateFrom        string
	DateTo          string
	Watermark       string
	Source          string
	Items           []WindowItem
}

// WindowBounds is the window a run's pinned tolerance asks for: the statement
// date and the TolDays calendar days before it. Postings dated AFTER the
// statement date are never candidates: future evidence needs a later run's
// clearance or a governed supersession (D4.4), and is never imported here.
func WindowBounds(statementDate string, tolDays int) (from, to string, err error) {
	d, perr := time.Parse("2006-01-02", statementDate)
	if perr != nil || d.Format("2006-01-02") != statementDate {
		return "", "", fmt.Errorf("statement date %q is not YYYY-MM-DD", statementDate)
	}
	if tolDays < 1 || tolDays > MaxToleranceWindowDays {
		return "", "", fmt.Errorf("tolerance of %d days is outside 1..%d", tolDays, MaxToleranceWindowDays)
	}
	return d.AddDate(0, 0, -tolDays).Format("2006-01-02"), statementDate, nil
}

// MaxToleranceWindowDays bounds the window so a mis-set tolerance cannot turn
// into an unbounded read or an unreviewable match.
const MaxToleranceWindowDays = 10

// Hash is a content digest of the window: bounds, account and every line, in
// record-id order. The same recipe is recomputed from the stored lines.
func (w CandidateWindow) Hash() string {
	items := append([]WindowItem(nil), w.Items...)
	sort.Slice(items, func(i, j int) bool { return items[i].RecordID < items[j].RecordID })
	var sb strings.Builder
	fmt.Fprintf(&sb, "window|%s|%s|%s\n", w.CashAccountCode, w.DateFrom, w.DateTo)
	for _, it := range items {
		fmt.Fprintf(&sb, "%s|%s|%s|%s|%s|%s|%s|%s|%s\n", it.RecordID, strings.ToLower(it.JournalID), it.Reference, it.AccountCode,
			canonicalAmount(it.Amount), it.Currency, it.TransactionDate, it.JournalStatus, strings.ToLower(it.ReversalOf))
	}
	sum := sha256.Sum256([]byte(sb.String()))
	return hex.EncodeToString(sum[:])
}

// CandidateWindowSpec is what the run's pin and population say the window must
// be, so the caller knows what to read and the store can check what came back.
type CandidateWindowSpec struct {
	RunID           string
	LegalEntityID   string
	CashAccountCode string
	StatementDate   string
	DateFrom        string
	DateTo          string
	ToleranceDays   int
	PolicyID        string
	PolicyVersion   int
	PolicyDigest    string
}

// CandidateWindowSummary is the frozen window's summary row.
type CandidateWindowSummary struct {
	WindowID        string        `json:"window_id"`
	RunID           string        `json:"run_id"`
	PopulationID    string        `json:"population_id"`
	CashAccountCode string        `json:"cash_account_code"`
	DateFrom        string        `json:"date_from"`
	DateTo          string        `json:"date_to"`
	ToleranceDays   int           `json:"tolerance_days"`
	PolicyID        string        `json:"tolerance_policy_id"`
	PolicyVersion   int           `json:"tolerance_policy_version"`
	PolicyDigest    string        `json:"tolerance_policy_digest"`
	LineCount       int           `json:"line_count"`
	TotalAmount     exact.Decimal `json:"total_amount"`
	WindowHash      string        `json:"window_hash"`
	SourceWatermark string        `json:"source_watermark"`
	Source          string        `json:"source"`
	FrozenBy        string        `json:"frozen_by"`
	FrozenAt        time.Time     `json:"frozen_at"`
}

// WindowCandidate is one journal of the candidate window the tolerance pass may
// offer: its cash-account postings netted, dated on one day.
type WindowCandidate struct {
	JournalID string
	Reference string
	Amount    exact.Decimal
	Currency  string
	Date      string
}

// WindowCandidates reduces the window to the journals the tolerance pass may
// offer. A journal is excluded, fail closed, when:
//   - any of its postings is also in the as-of book population (the exact
//     passes own those);
//   - it is not FINALIZED (a REVERSED journal, or one whose status is unknown);
//   - it reverses another journal, or another journal in the window reverses it;
//   - its cash postings disagree on currency or date, or net to zero.
//
// heldJournals are journals a live match group or a live reconciling item
// already holds (the store supplies them): an outstanding item is cleared by its
// own governed act (BR-17f), never matched here.
func WindowCandidates(items []WindowItem, heldJournals map[string]bool) []WindowCandidate {
	type agg struct {
		amount     *bigRat
		currencies map[string]bool
		dates      map[string]bool
		refs       map[string]bool
		excluded   bool
	}
	byJournal := map[string]*agg{}
	reverses := map[string]bool{} // journals reversed by a journal in the window
	for _, it := range items {
		id := strings.ToLower(strings.TrimSpace(it.JournalID))
		if it.ReversalOf != "" {
			reverses[strings.ToLower(it.ReversalOf)] = true
		}
		a := byJournal[id]
		if a == nil {
			a = &agg{amount: newBigRat(), currencies: map[string]bool{}, dates: map[string]bool{}, refs: map[string]bool{}}
			byJournal[id] = a
		}
		a.amount.add(it.Amount)
		a.currencies[it.Currency], a.dates[it.TransactionDate], a.refs[it.Reference] = true, true, true
		if it.JournalStatus != "FINALIZED" || it.ReversalOf != "" || it.InAsOf {
			a.excluded = true
		}
	}
	ids := make([]string, 0, len(byJournal))
	for id := range byJournal {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []WindowCandidate
	for _, id := range ids {
		a := byJournal[id]
		if a.excluded || reverses[id] || heldJournals[id] || len(a.currencies) != 1 || len(a.dates) != 1 || a.amount.zero() {
			continue
		}
		c := WindowCandidate{JournalID: id, Amount: a.amount.decimal()}
		for cur := range a.currencies {
			c.Currency = cur
		}
		for d := range a.dates {
			c.Date = d
		}
		if len(a.refs) == 1 {
			for r := range a.refs {
				c.Reference = r
			}
		}
		if c.Amount == "" {
			continue
		}
		out = append(out, c)
	}
	return out
}

// PlanToleranceMatches proposes, for each bank line, a window journal with
// exactly its amount and currency dated 1..days calendar days BEFORE the line.
// The same discipline as the exact passes: a proposal needs exactly one
// candidate for the line AND exactly one line for the candidate; otherwise every
// bank line involved becomes an AMBIGUOUS_MATCH exception and nothing is picked.
// Equal-dated journals belong to the exact passes and are not offered; later-
// dated ones are never offered (future evidence needs a later run, D4.4).
func PlanToleranceMatches(pass MatchingPass, days int, banks []EngineBankLine, cands []WindowCandidate) EnginePlan {
	plan := EnginePlan{}
	if days < 1 || days > MaxToleranceWindowDays {
		plan.SkippedPasses = append(plan.SkippedPasses, pass.ID+": the pinned tolerance is outside 1.."+fmt.Sprint(MaxToleranceWindowDays)+" days")
		return plan
	}
	sort.Slice(banks, func(i, j int) bool { return banks[i].ID < banks[j].ID })
	sort.Slice(cands, func(i, j int) bool { return cands[i].JournalID < cands[j].JournalID })
	near := map[string][]string{}  // bank line id -> candidate journal ids
	taken := map[string][]string{} // candidate journal id -> bank line ids
	for _, b := range banks {
		bd, err := time.Parse("2006-01-02", b.Date)
		if b.ID == "" || err != nil || b.Amount == "" || b.Amount.Sign() == 0 {
			continue
		}
		for _, c := range cands {
			cd, err := time.Parse("2006-01-02", c.Date)
			if err != nil || c.Currency != b.Currency || c.Amount.Cmp(b.Amount) != 0 {
				continue
			}
			if diff := int(bd.Sub(cd).Hours() / 24); diff >= 1 && diff <= days {
				near[b.ID] = append(near[b.ID], c.JournalID)
				taken[c.JournalID] = append(taken[c.JournalID], b.ID)
			}
		}
	}
	plan.EligibleBankLines, plan.EligibleBookJournals = len(banks), len(cands)
	amountOf := map[string]exact.Decimal{}
	for _, c := range cands {
		amountOf[c.JournalID] = c.Amount
	}
	for _, b := range banks {
		js := near[b.ID]
		switch {
		case len(js) == 0:
		case len(js) == 1 && len(taken[js[0]]) == 1:
			plan.Matches = append(plan.Matches, EnginePlannedMatch{PassID: pass.ID, Kind: PassDateTolerance, Confidence: ConfidenceWithinTolerance,
				LineID: b.ID, JournalID: js[0], Amount: amountOf[js[0]], FromWindow: true})
		default:
			plan.Exceptions = append(plan.Exceptions, EngineException{LineID: b.ID, PassID: pass.ID, Code: EngineReasonAmbiguousMatch,
				Detail: fmt.Sprintf("%d candidate postings within %d days and %d competing bank lines on the same amount", len(js), days, competing(js, taken))})
		}
	}
	return plan
}

func competing(js []string, taken map[string][]string) int {
	n := 0
	for _, j := range js {
		if c := len(taken[j]); c > n {
			n = c
		}
	}
	return n
}
