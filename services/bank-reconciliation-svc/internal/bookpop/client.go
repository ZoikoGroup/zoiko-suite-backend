// Package bookpop reads the BOOK side of a bank reconciliation (BR-02a): the
// general-ledger postings on the run's cash account for its statement date,
// through general-ledger-svc's control population contract
// (docs/architecture/control-population-contract.md, population
// "account-postings").
//
// The contract's caller rules (watermark, declared totals, tie-out, cursor,
// caps, exact amounts) are enforced by internal/popclient, shared with the
// BANK side (BR-11b); this package adds the BOOK side's own checks: every
// record is on the requested cash account and statement date and names its
// journal. Anything else fails closed: a population that can't be proven
// complete is never frozen.
//
// The ledger reads the BOOK side for the human who froze the run: the
// verified X-Principal-Id is forwarded, and general-ledger-svc authorizes that
// principal for GL_CONTROL_POPULATION_READ on the entity.
package bookpop

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/popclient"
)

const population = "account-postings"

// Query identifies one BOOK side: the cash account's postings on one
// statement date, read as one principal.
type Query struct {
	TenantID        string
	PrincipalID     string
	LegalEntityID   string
	CashAccountCode string
	StatementDate   string // YYYY-MM-DD
	CorrelationID   string
}

// Source reads a BOOK side.
type Source interface {
	Fetch(ctx context.Context, q Query) (*domain.BookPopulation, error)
}

// HTTPSource reads it from general-ledger-svc.
type HTTPSource struct {
	pop *popclient.Client
}

// NewHTTPSource reads from general-ledger-svc at baseURL (no trailing slash).
func NewHTTPSource(baseURL string) *HTTPSource {
	return &HTTPSource{pop: popclient.New("general-ledger-svc", baseURL, popclient.Errors{
		Unavailable:  domain.ErrBookSourceUnavailable,
		Inconsistent: domain.ErrBookSourceInconsistent,
		Forbidden:    domain.ErrBookSourceForbidden,
	})}
}

// params is the exact query the BOOK side is read with. It is recorded on the
// population (Source), so the same population can be read again.
func params(q Query) url.Values {
	v := url.Values{}
	v.Set("legal_entity_id", q.LegalEntityID)
	v.Set("account_codes", q.CashAccountCode)
	// DEBIT: amount = debit - credit, so money into the bank account is
	// positive, the same sign as a statement line.
	v.Set("normal_balance", "DEBIT")
	v.Set("date_from", q.StatementDate)
	v.Set("date_to", q.StatementDate)
	return v
}

// Fetch reads every page of the BOOK side and proves it complete.
func (s *HTTPSource) Fetch(ctx context.Context, q Query) (*domain.BookPopulation, error) {
	if q.TenantID == "" || q.PrincipalID == "" || q.LegalEntityID == "" || q.CashAccountCode == "" || q.StatementDate == "" {
		return nil, fmt.Errorf("%w: tenant, principal, legal entity, cash account and statement date are required", domain.ErrBookSourceUnavailable)
	}
	res, err := s.pop.Fetch(ctx, population, params(q), popclient.Headers{
		TenantID: q.TenantID, PrincipalID: q.PrincipalID, LegalEntityID: q.LegalEntityID, CorrelationID: q.CorrelationID,
	})
	if err != nil {
		return nil, err
	}
	out := &domain.BookPopulation{CashAccountCode: q.CashAccountCode, Source: res.Query, Watermark: res.Watermark}
	for _, r := range res.Records {
		it, err := toItem(r, q)
		if err != nil {
			return nil, err
		}
		out.Items = append(out.Items, it)
	}
	return out, nil
}

// toItem validates one record against the query it answers: a source that
// returns a posting outside the requested account or date, or with no
// journal, is not trusted.
func toItem(r popclient.Record, q Query) (domain.BookItem, error) {
	bad := func(why string) (domain.BookItem, error) {
		return domain.BookItem{}, fmt.Errorf("%w: record %q %s", domain.ErrBookSourceInconsistent, r.RecordID, why)
	}
	if r.Date != q.StatementDate {
		return bad(fmt.Sprintf("is dated %s, outside the requested %s", r.Date, q.StatementDate))
	}
	journalID := r.Attributes["journal_id"]
	if journalID == "" {
		return bad("has no journal_id")
	}
	if acct := r.Attributes["account_code"]; acct != q.CashAccountCode {
		return bad(fmt.Sprintf("is on account %q, not the requested %q", acct, q.CashAccountCode))
	}
	return domain.BookItem{
		RecordID:        r.RecordID,
		JournalID:       journalID,
		Reference:       r.Reference,
		AccountCode:     q.CashAccountCode,
		Amount:          r.Amount,
		Currency:        r.Currency,
		TransactionDate: r.Date,
	}, nil
}

// IsSourceError reports whether err is one of the BOOK-side source errors, so
// a caller can map it without listing them.
func IsSourceError(err error) bool {
	return errors.Is(err, domain.ErrBookSourceUnavailable) || errors.Is(err, domain.ErrBookSourceInconsistent) ||
		errors.Is(err, domain.ErrBookSourceForbidden)
}

// WindowQuery identifies one candidate window (BR-04c): the cash account's
// postings in an inclusive transaction-date range.
type WindowQuery struct {
	TenantID        string
	PrincipalID     string
	LegalEntityID   string
	CashAccountCode string
	DateFrom        string
	DateTo          string
	CorrelationID   string
}

// WindowSource is a Source that can also read a window. Optional: a source that
// does not implement it cannot freeze one, and the tolerance pass stays dormant.
type WindowSource interface {
	FetchWindow(ctx context.Context, q WindowQuery) (*domain.CandidateWindow, error)
}

// FetchWindow reads every page of the account's postings dated DateFrom..DateTo
// and proves the read complete (the same checks as Fetch).
func (s *HTTPSource) FetchWindow(ctx context.Context, q WindowQuery) (*domain.CandidateWindow, error) {
	if q.TenantID == "" || q.PrincipalID == "" || q.LegalEntityID == "" || q.CashAccountCode == "" || q.DateFrom == "" || q.DateTo == "" {
		return nil, fmt.Errorf("%w: tenant, principal, legal entity, cash account and both window dates are required", domain.ErrBookSourceUnavailable)
	}
	v := url.Values{}
	v.Set("legal_entity_id", q.LegalEntityID)
	v.Set("account_codes", q.CashAccountCode)
	v.Set("normal_balance", "DEBIT")
	v.Set("date_from", q.DateFrom)
	v.Set("date_to", q.DateTo)
	res, err := s.pop.Fetch(ctx, population, v, popclient.Headers{
		TenantID: q.TenantID, PrincipalID: q.PrincipalID, LegalEntityID: q.LegalEntityID, CorrelationID: q.CorrelationID,
	})
	if err != nil {
		return nil, err
	}
	out := &domain.CandidateWindow{CashAccountCode: q.CashAccountCode, DateFrom: q.DateFrom, DateTo: q.DateTo,
		Source: res.Query, Watermark: res.Watermark}
	for _, r := range res.Records {
		bad := func(why string) (*domain.CandidateWindow, error) {
			return nil, fmt.Errorf("%w: record %q %s", domain.ErrBookSourceInconsistent, r.RecordID, why)
		}
		if r.Date < q.DateFrom || r.Date > q.DateTo {
			return bad(fmt.Sprintf("is dated %s, outside the requested %s..%s", r.Date, q.DateFrom, q.DateTo))
		}
		if r.Attributes["journal_id"] == "" {
			return bad("has no journal_id")
		}
		if acct := r.Attributes["account_code"]; acct != q.CashAccountCode {
			return bad(fmt.Sprintf("is on account %q, not the requested %q", acct, q.CashAccountCode))
		}
		out.Items = append(out.Items, domain.WindowItem{
			RecordID: r.RecordID, JournalID: r.Attributes["journal_id"], Reference: r.Reference,
			AccountCode: q.CashAccountCode, Amount: r.Amount, Currency: r.Currency, TransactionDate: r.Date,
			PostedAt: r.Attributes["posted_at"], JournalStatus: r.Attributes["journal_status"],
			ReversalOf: r.Attributes["reversal_of_journal_id"],
		})
	}
	return out, nil
}
