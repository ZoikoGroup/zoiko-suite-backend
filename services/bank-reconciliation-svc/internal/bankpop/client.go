// Package bankpop reads the BANK side of a bank reconciliation from BNK-03
// (banking-connector-svc), BR-11b. Two populations of the control population
// contract are read for the run's bank account and statement date:
//
//   - bank-statements: which statements exist and their status, because an
//     accepted statement with no lines (a no-activity day) and no statement at
//     all both have no lines, and only the first is valid;
//   - bank-statement-lines: the lines (not canonical transactions, so a line
//     whose code mapping failed is still counted).
//
// The rules, each from the docs: no statement is ErrStatementMissing
// (ZS-CONTROL-001 §14 "missing statement days are exceptions"); a RECEIVED or
// VALIDATING one is ErrStatementNotAccepted (BNK-03 "partial import cannot
// masquerade as complete"); more than one ACCEPTED is ErrStatementAmbiguous;
// QUARANTINED / REJECTED ones are excluded and recorded (§9: exclusions carry
// count impact). The two reads must describe the same statements; if a
// statement changed between them the read fails closed (retry).
package bankpop

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
	"zoiko.io/bank-reconciliation-svc/internal/popclient"
)

var iso4217 = regexp.MustCompile(`^[A-Z]{3}$`)

const (
	statementsPopulation = "bank-statements"
	linesPopulation      = "bank-statement-lines"
)

// Query identifies one BANK side, read as one principal.
type Query struct {
	TenantID      string
	PrincipalID   string
	LegalEntityID string
	BankAccountID string
	StatementDate string // YYYY-MM-DD
	CorrelationID string
}

// Source reads a BANK side.
type Source interface {
	Fetch(ctx context.Context, q Query) (*domain.BankPopulation, error)
}

// HTTPSource reads it from banking-connector-svc.
type HTTPSource struct {
	pop *popclient.Client
}

// NewHTTPSource reads from banking-connector-svc at baseURL (no trailing slash).
func NewHTTPSource(baseURL string) *HTTPSource {
	return &HTTPSource{pop: popclient.New("banking-connector-svc", baseURL, popclient.Errors{
		Unavailable:  domain.ErrBankSourceUnavailable,
		Inconsistent: domain.ErrBankSourceInconsistent,
		Forbidden:    domain.ErrBankSourceForbidden,
	})}
}

func params(q Query) url.Values {
	v := url.Values{}
	v.Set("legal_entity_id", q.LegalEntityID)
	v.Set("bank_account_id", q.BankAccountID)
	v.Set("date_from", q.StatementDate)
	v.Set("date_to", q.StatementDate)
	return v
}

// Fetch reads the statements and lines for the account and date and returns
// the one ACCEPTED statement's lines.
func (s *HTTPSource) Fetch(ctx context.Context, q Query) (*domain.BankPopulation, error) {
	if q.TenantID == "" || q.PrincipalID == "" || q.LegalEntityID == "" || q.BankAccountID == "" || q.StatementDate == "" {
		return nil, fmt.Errorf("%w: tenant, principal, legal entity, bank account and statement date are required", domain.ErrBankSourceUnavailable)
	}
	h := popclient.Headers{TenantID: q.TenantID, PrincipalID: q.PrincipalID, LegalEntityID: q.LegalEntityID, CorrelationID: q.CorrelationID}
	stmts, err := s.pop.Fetch(ctx, statementsPopulation, params(q), h)
	if err != nil {
		return nil, err
	}
	lines, err := s.pop.Fetch(ctx, linesPopulation, params(q), h)
	if err != nil {
		return nil, err
	}

	inconsistent := func(format string, a ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{domain.ErrBankSourceInconsistent}, a...)...)
	}
	inScope := func(r popclient.Record) error {
		if r.Date != q.StatementDate {
			return inconsistent("record %q is dated %s, outside the requested %s", r.RecordID, r.Date, q.StatementDate)
		}
		if !strings.EqualFold(r.Attributes["bank_account_id"], q.BankAccountID) {
			return inconsistent("record %q is on account %q, not the requested %q", r.RecordID, r.Attributes["bank_account_id"], q.BankAccountID)
		}
		return nil
	}

	status := map[string]string{}
	var accepted []string
	byID := map[string]popclient.Record{}
	excluded := map[string]*domain.ExcludedStatement{}
	for _, r := range stmts.Records {
		if err := inScope(r); err != nil {
			return nil, err
		}
		st := r.Attributes["status"]
		status[r.RecordID] = st
		byID[r.RecordID] = r
		switch st {
		case "ACCEPTED":
			accepted = append(accepted, r.RecordID)
		case "QUARANTINED", "REJECTED":
			excluded[r.RecordID] = &domain.ExcludedStatement{StatementID: r.RecordID, Status: st}
		case "RECEIVED", "VALIDATING":
			return nil, fmt.Errorf("%w (statement %s is %s)", domain.ErrStatementNotAccepted, r.RecordID, st)
		default:
			return nil, inconsistent("statement %q has an unknown status %q", r.RecordID, st)
		}
	}
	switch len(accepted) {
	case 0:
		if len(excluded) > 0 {
			return nil, fmt.Errorf("%w (only quarantined or rejected statements exist)", domain.ErrStatementMissing)
		}
		return nil, domain.ErrStatementMissing
	case 1:
	default:
		sort.Strings(accepted)
		return nil, fmt.Errorf("%w (%s)", domain.ErrStatementAmbiguous, strings.Join(accepted, ", "))
	}

	// BR-02b: the statement's balances. The closing balance is the record
	// amount; the opening balance an attribute (exact text). A statement
	// without one can't be proven, so the source is treated as inconsistent
	// (e.g. an older connector), never as zero.
	st := byID[accepted[0]]
	opening, perr := exact.Parse(st.Attributes["opening_balance"])
	if st.Attributes["opening_balance"] == "" || perr != nil {
		return nil, inconsistent("statement %q has no usable opening_balance (%q)", st.RecordID, st.Attributes["opening_balance"])
	}
	if !iso4217.MatchString(st.Currency) {
		return nil, inconsistent("statement %q has currency %q, not an ISO 4217 code", st.RecordID, st.Currency)
	}
	out := &domain.BankPopulation{
		StatementID:    accepted[0],
		Currency:       st.Currency,
		OpeningBalance: opening,
		ClosingBalance: st.Amount,
		Watermark:      "statements=" + stmts.Watermark + ";lines=" + lines.Watermark,
		Source:         stmts.Query + " + " + lines.Query,
	}
	for _, r := range lines.Records {
		if err := inScope(r); err != nil {
			return nil, err
		}
		sid := r.Attributes["statement_id"]
		known, ok := status[sid]
		if !ok || r.Attributes["statement_status"] != known {
			// A statement was ingested or changed status between the two
			// reads: the pair doesn't describe one state. Retry.
			return nil, inconsistent("line %q belongs to statement %q, which the statements read didn't show as %q", r.RecordID, sid, r.Attributes["statement_status"])
		}
		if !iso4217.MatchString(r.Currency) {
			// ZS-DATA-001 types currency as ISO 4217; a non-ISO code can't be
			// reconciled (or stored in a 3-character column) without guessing.
			return nil, inconsistent("line %q has currency %q, not an ISO 4217 code", r.RecordID, r.Currency)
		}
		if ex := excluded[sid]; ex != nil {
			ex.LineCount++
			continue
		}
		out.Lines = append(out.Lines, domain.BankLine{
			LineID: r.RecordID, StatementID: sid, Reference: r.Reference, Amount: r.Amount, Currency: r.Currency,
			PostedDate: r.Attributes["posted_date"], CanonicalTxnID: r.Attributes["canonical_transaction_id"],
		})
	}
	// BR-02b: opening + lines = closing, exactly (Banking spec §9). BNK-03
	// checked this at acceptance (XC-04); this re-checks what was read, so a
	// statement whose lines and balances disagree never becomes evidence.
	activity := make([]exact.Decimal, 0, len(out.Lines)+1)
	activity = append(activity, out.OpeningBalance)
	for _, l := range out.Lines {
		if l.Currency != out.Currency {
			return nil, inconsistent("line %q is in %s, statement %q in %s", l.LineID, l.Currency, out.StatementID, out.Currency)
		}
		activity = append(activity, l.Amount)
	}
	if exact.Sum(activity...).Cmp(out.ClosingBalance.Rat()) != 0 {
		return nil, inconsistent("statement %q: opening %s + lines does not equal closing %s", out.StatementID, out.OpeningBalance, out.ClosingBalance)
	}
	for _, ex := range excluded {
		out.Excluded = append(out.Excluded, *ex)
	}
	sort.Slice(out.Excluded, func(i, j int) bool { return out.Excluded[i].StatementID < out.Excluded[j].StatementID })
	return out, nil
}
