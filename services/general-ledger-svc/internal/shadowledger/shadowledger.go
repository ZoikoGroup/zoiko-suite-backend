// Package shadowledger compares a legacy finance system's trial balance with a ZoikoSuite trial balance dataset and
// produces an Equivalence Report (Blueprint Phase 3, "Shadow Ledger"). It is pure: it reads two populations and
// decides, and never touches the ledger (ZS-SVC-V-001 PDC-I-23: shadow evaluation does not mutate production data).
//
// The legacy side is a frozen extract: each line is a legacy account, the ZoikoSuite account it maps to (the
// customer's chart mapping, stated per line as a migration batch states it), and its net balance (debit positive).
// Several legacy accounts may map to one ZoikoSuite account; they are summed. A legacy trial balance that does not
// balance is not a valid comparison input and is refused. Amounts are exact decimals; the tolerance is an explicit,
// non-negative absolute difference per account, zero unless stated.
package shadowledger

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Line statuses and verdicts.
const (
	Matched    = "MATCHED"
	Different  = "DIFFERENT"
	OnlyLegacy = "ONLY_LEGACY"
	OnlyZoiko  = "ONLY_ZOIKO"

	Equivalent    = "EQUIVALENT"
	NotEquivalent = "NOT_EQUIVALENT"
)

// LegacyLine is one line of the legacy trial balance extract.
type LegacyLine struct {
	LegacyAccount string `json:"legacy_account"`
	AccountCode   string `json:"account_code"`
	NetBalance    string `json:"net_balance"`
}

// ZoikoLine is one account of the ZoikoSuite dataset.
type ZoikoLine struct {
	AccountCode string
	NetBalance  string
}

// Row is one account of the report.
type Row struct {
	AccountCode    string   `json:"account_code"`
	LegacyAccounts []string `json:"legacy_accounts"`
	LegacyNet      string   `json:"legacy_net"`
	ZoikoNet       string   `json:"zoiko_net"`
	Difference     string   `json:"difference"`
	Status         string   `json:"status"`
}

// Result is the comparison.
type Result struct {
	Verdict           string `json:"verdict"`
	Rows              []Row  `json:"rows"`
	MatchedCount      int    `json:"matched_count"`
	DifferentCount    int    `json:"different_count"`
	OnlyLegacyCount   int    `json:"only_legacy_count"`
	OnlyZoikoCount    int    `json:"only_zoiko_count"`
	LegacyTotalDebit  string `json:"legacy_total_debit"`
	LegacyTotalCredit string `json:"legacy_total_credit"`
	ZoikoTotalDebit   string `json:"zoiko_total_debit"`
	ZoikoTotalCredit  string `json:"zoiko_total_credit"`
}

// ErrInvalidExtract is a legacy extract that cannot be compared; the message says why.
var ErrInvalidExtract = errors.New("invalid legacy extract")

// MaxAccountCodeLength is the longest ZoikoSuite account code a report row can hold (shadow_equivalence_lines.account_code
// VARCHAR(64)). A longer code is refused as an invalid extract, not left to fail in the database as an outage.
const MaxAccountCodeLength = 64

// identifierSeparators are the characters the hashes use to join fields ('|' between fields, ',' between legacy
// accounts, a newline between lines). An identifier containing one could make two different extracts hash the same,
// so it is refused (tracker SL-01; ZS-SVC-Z-001 INV-24: a hash pins its canonical serialization).
const identifierSeparators = "|,"

// checkIdentifier refuses an account identifier that is empty, carries a hash separator or a control character, or
// (maxLen > 0) is longer than maxLen characters.
func checkIdentifier(v string, maxLen int) string {
	v = strings.TrimSpace(v)
	switch {
	case v == "":
		return "is empty"
	case strings.ContainsAny(v, identifierSeparators):
		return "contains '|' or ','"
	case strings.IndexFunc(v, unicode.IsControl) >= 0:
		return "contains a control character"
	case maxLen > 0 && utf8.RuneCountInString(v) > maxLen:
		return fmt.Sprintf("is longer than %d characters", maxLen)
	}
	return ""
}

var decimalRE = regexp.MustCompile(`^-?[0-9]{1,26}(\.[0-9]{1,12})?$`)

// ParseAmount parses a plain signed decimal (no exponent, no fraction, at most 12 decimals): the ledger's capacity.
func ParseAmount(s string) (*big.Rat, bool) {
	s = strings.TrimSpace(s)
	if !decimalRE.MatchString(s) {
		return nil, false
	}
	r, ok := new(big.Rat).SetString(s)
	return r, ok
}

// Text renders an exact amount with at least two decimals and never rounds.
func Text(r *big.Rat) string {
	x := new(big.Rat).Set(r)
	n := 0
	for !x.IsInt() && n < 12 {
		x.Mul(x, big.NewRat(10, 1))
		n++
	}
	if n < 2 {
		n = 2
	}
	return r.FloatString(n)
}

// LinesHash is the content hash of the legacy lines in a canonical order, so the same extract hashes the same however
// its lines were ordered.
func LinesHash(lines []LegacyLine) string {
	keys := make([]string, 0, len(lines))
	for _, l := range lines {
		r, _ := ParseAmount(l.NetBalance)
		amt := l.NetBalance
		if r != nil {
			amt = Text(r)
		}
		keys = append(keys, strings.TrimSpace(l.LegacyAccount)+"|"+strings.TrimSpace(l.AccountCode)+"|"+amt)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		fmt.Fprintln(h, k)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Validate refuses an extract that cannot be compared: no lines, a line without both accounts, an account identifier
// the report cannot hold or hash unambiguously, a malformed amount, a legacy account listed twice, or a legacy trial
// balance that does not balance.
func Validate(lines []LegacyLine) error {
	if len(lines) == 0 {
		return fmt.Errorf("%w: the extract has no lines", ErrInvalidExtract)
	}
	seen := map[string]bool{}
	sum := new(big.Rat)
	for i, l := range lines {
		if strings.TrimSpace(l.LegacyAccount) == "" || strings.TrimSpace(l.AccountCode) == "" {
			return fmt.Errorf("%w: line %d needs the legacy account and the ZoikoSuite account it maps to", ErrInvalidExtract, i+1)
		}
		if why := checkIdentifier(l.LegacyAccount, 0); why != "" {
			return fmt.Errorf("%w: line %d legacy_account %s", ErrInvalidExtract, i+1, why)
		}
		if why := checkIdentifier(l.AccountCode, MaxAccountCodeLength); why != "" {
			return fmt.Errorf("%w: line %d account_code %s", ErrInvalidExtract, i+1, why)
		}
		r, ok := ParseAmount(l.NetBalance)
		if !ok {
			return fmt.Errorf("%w: line %d net_balance %q is not a plain decimal with at most 12 places", ErrInvalidExtract, i+1, l.NetBalance)
		}
		k := strings.TrimSpace(l.LegacyAccount)
		if seen[k] {
			return fmt.Errorf("%w: legacy account %s appears twice", ErrInvalidExtract, k)
		}
		seen[k] = true
		sum.Add(sum, r)
	}
	if sum.Sign() != 0 {
		return fmt.Errorf("%w: the legacy trial balance does not balance (net %s)", ErrInvalidExtract, Text(sum))
	}
	return nil
}

func sides(r *big.Rat) (dr, cr *big.Rat) {
	if r.Sign() >= 0 {
		return r, new(big.Rat)
	}
	return new(big.Rat), new(big.Rat).Neg(r)
}

// Compare decides the report. lines must have passed Validate; tolerance is >= 0.
func Compare(lines []LegacyLine, zoiko []ZoikoLine, tolerance *big.Rat) Result {
	type acc struct {
		legacy, zoiko  *big.Rat
		hasL, hasZ     bool
		legacyAccounts []string
	}
	by := map[string]*acc{}
	get := func(code string) *acc {
		a := by[code]
		if a == nil {
			a = &acc{legacy: new(big.Rat), zoiko: new(big.Rat)}
			by[code] = a
		}
		return a
	}
	ldr, lcr, zdr, zcr := new(big.Rat), new(big.Rat), new(big.Rat), new(big.Rat)
	for _, l := range lines {
		r, _ := ParseAmount(l.NetBalance)
		a := get(strings.TrimSpace(l.AccountCode))
		a.legacy.Add(a.legacy, r)
		a.hasL = true
		a.legacyAccounts = append(a.legacyAccounts, strings.TrimSpace(l.LegacyAccount))
	}
	for _, z := range zoiko {
		r, ok := new(big.Rat).SetString(z.NetBalance)
		if !ok {
			r = new(big.Rat)
		}
		a := get(z.AccountCode)
		a.zoiko.Add(a.zoiko, r)
		a.hasZ = true
	}
	codes := make([]string, 0, len(by))
	for c := range by {
		codes = append(codes, c)
	}
	sort.Strings(codes)
	res := Result{Verdict: Equivalent, Rows: make([]Row, 0, len(codes))}
	for _, c := range codes {
		a := by[c]
		sort.Strings(a.legacyAccounts)
		if a.legacyAccounts == nil {
			a.legacyAccounts = []string{}
		}
		d, cr := sides(a.legacy)
		ldr.Add(ldr, d)
		lcr.Add(lcr, cr)
		d, cr = sides(a.zoiko)
		zdr.Add(zdr, d)
		zcr.Add(zcr, cr)
		diff := new(big.Rat).Sub(a.legacy, a.zoiko)
		within := new(big.Rat).Abs(diff).Cmp(tolerance) <= 0
		row := Row{AccountCode: c, LegacyAccounts: a.legacyAccounts, LegacyNet: Text(a.legacy), ZoikoNet: Text(a.zoiko), Difference: Text(diff)}
		switch {
		// An account present on only one side is equivalent only when its balance is within tolerance of zero
		// there (a zero-balance account one system lists and the other omits); otherwise it is a missing account.
		case !a.hasZ && !within:
			row.Status = OnlyLegacy
			res.OnlyLegacyCount++
		case !a.hasL && !within:
			row.Status = OnlyZoiko
			res.OnlyZoikoCount++
		case within:
			row.Status = Matched
			res.MatchedCount++
		default:
			row.Status = Different
			res.DifferentCount++
		}
		if row.Status != Matched {
			res.Verdict = NotEquivalent
		}
		res.Rows = append(res.Rows, row)
	}
	res.LegacyTotalDebit, res.LegacyTotalCredit = Text(ldr), Text(lcr)
	res.ZoikoTotalDebit, res.ZoikoTotalCredit = Text(zdr), Text(zcr)
	return res
}

// ReportHash is the evidence hash of a report: its inputs (dataset, extract, lines, tolerance) and every result row,
// in a fixed order, so the report can be re-derived and checked.
func ReportHash(trialBalanceID, extractHash, linesHash, tolerance string, r Result) string {
	h := sha256.New()
	fmt.Fprintf(h, "tb=%s\nextract=%s\nlines=%s\ntolerance=%s\nverdict=%s\n", trialBalanceID, extractHash, linesHash, tolerance, r.Verdict)
	for _, row := range r.Rows {
		fmt.Fprintf(h, "%s|%s|%s|%s|%s|%s\n", row.AccountCode, strings.Join(row.LegacyAccounts, ","), row.LegacyNet, row.ZoikoNet, row.Difference, row.Status)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Request is a comparison request: the ZoikoSuite dataset and the frozen legacy extract.
type Request struct {
	TrialBalanceSnapshotID string       `json:"trial_balance_snapshot_id"`
	SourceSystem           string       `json:"source_system"`
	SourceExtractRef       string       `json:"source_extract_ref"`
	SourceExtractHash      string       `json:"source_extract_hash"`
	Tolerance              string       `json:"tolerance,omitempty"`
	Lines                  []LegacyLine `json:"lines"`
}

// Canonical returns the lines as the report records them and LinesHash hashes them: identifiers trimmed, amounts in
// their exact canonical text, sorted by legacy account. lines must have passed Validate.
func Canonical(lines []LegacyLine) []LegacyLine {
	out := make([]LegacyLine, 0, len(lines))
	for _, l := range lines {
		r, _ := ParseAmount(l.NetBalance)
		out = append(out, LegacyLine{LegacyAccount: strings.TrimSpace(l.LegacyAccount), AccountCode: strings.TrimSpace(l.AccountCode), NetBalance: Text(r)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LegacyAccount < out[j].LegacyAccount })
	return out
}

// Report is a stored Equivalence Report.
type Report struct {
	ReportID               string  `json:"report_id"`
	LegalEntityID          string  `json:"legal_entity_id"`
	FiscalPeriod           string  `json:"fiscal_period"`
	BookID                 *string `json:"book_id"`
	TrialBalanceSnapshotID string  `json:"trial_balance_snapshot_id"`
	SourceSystem           string  `json:"source_system"`
	SourceExtractRef       string  `json:"source_extract_ref"`
	SourceExtractHash      string  `json:"source_extract_hash"`
	LinesHash              string  `json:"lines_hash"`
	Tolerance              string  `json:"tolerance"`
	AccountCount           int     `json:"account_count"`
	ReportHash             string  `json:"report_hash"`
	CreatedBy              string  `json:"created_by"`
	CreatedAt              string  `json:"created_at"`
	Result
	// LegacyLines is the legacy extract as compared (Canonical), so lines_hash and the report can be re-derived from the
	// report alone. Returned with a single report; absent on a report made before migration 000043, which did not keep it.
	LegacyLines []LegacyLine `json:"legacy_lines,omitempty"`
}

// Summary is the shadow-equivalence success rate over the latest report of each period and book in a listing
// (Blueprint metric "shadow-equivalence success rate"): repeated attempts at one period count once, as their latest.
type Summary struct {
	Scopes          int    `json:"scopes"`
	EquivalentCount int    `json:"equivalent_count"`
	SuccessRate     string `json:"success_rate"`
}

// NewSummary is the Summary of scopes counted scopes of which equivalent ended EQUIVALENT.
func NewSummary(scopes, equivalent int) Summary {
	s := Summary{Scopes: scopes, EquivalentCount: equivalent, SuccessRate: "0.0000"}
	if scopes > 0 {
		s.SuccessRate = big.NewRat(int64(equivalent), int64(scopes)).FloatString(4)
	}
	return s
}

// Summarize computes the Summary of reports ordered newest first. It is the rule the store applies in SQL over every
// report in scope; called on one page of a listing it would describe that page only.
func Summarize(newestFirst []Report) Summary {
	seen := map[string]bool{}
	scopes, equivalent := 0, 0
	for _, r := range newestFirst {
		book := ""
		if r.BookID != nil {
			book = *r.BookID
		}
		k := r.FiscalPeriod + "|" + book
		if seen[k] {
			continue
		}
		seen[k] = true
		scopes++
		if r.Verdict == Equivalent {
			equivalent++
		}
	}
	return NewSummary(scopes, equivalent)
}

var sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidateRequest checks the request's own fields; Validate checks the lines.
func ValidateRequest(req Request) (*big.Rat, error) {
	switch {
	case strings.TrimSpace(req.TrialBalanceSnapshotID) == "":
		return nil, fmt.Errorf("%w: trial_balance_snapshot_id is required", ErrInvalidExtract)
	case strings.TrimSpace(req.SourceSystem) == "" || strings.TrimSpace(req.SourceExtractRef) == "":
		return nil, fmt.Errorf("%w: source_system and source_extract_ref say where the legacy figures came from", ErrInvalidExtract)
	case !sha256RE.MatchString(req.SourceExtractHash):
		return nil, fmt.Errorf("%w: source_extract_hash is the SHA-256 of the legacy extract, 64 lower-case hex digits", ErrInvalidExtract)
	}
	tol := big.NewRat(0, 1)
	if strings.TrimSpace(req.Tolerance) != "" {
		t, ok := ParseAmount(req.Tolerance)
		if !ok || t.Sign() < 0 {
			return nil, fmt.Errorf("%w: tolerance is a non-negative plain decimal", ErrInvalidExtract)
		}
		tol = t
	}
	return tol, Validate(req.Lines)
}
