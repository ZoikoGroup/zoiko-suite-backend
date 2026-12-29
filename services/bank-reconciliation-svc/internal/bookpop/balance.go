package bookpop

import (
	"context"
	"fmt"
	"net/url"
	"regexp"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
	"zoiko.io/bank-reconciliation-svc/internal/popclient"
)

// balancePopulation is general-ledger-svc's account-balances population
// (BR-02b): per currency, the account's balance at a cut-off.
const balancePopulation = "account-balances"

var iso4217 = regexp.MustCompile(`^[A-Z]{3}$`)

// BalanceQuery identifies the BOOK-side balance: the cash account's balance at
// the statement date, read as one principal.
type BalanceQuery struct {
	TenantID        string
	PrincipalID     string
	LegalEntityID   string
	CashAccountCode string
	AsOf            string // YYYY-MM-DD, inclusive
	CorrelationID   string
}

// BalanceSource reads the BOOK-side balance.
type BalanceSource interface {
	FetchBalance(ctx context.Context, q BalanceQuery) (*domain.BookBalance, error)
}

var _ BalanceSource = (*HTTPSource)(nil)

func balanceParams(q BalanceQuery) url.Values {
	v := url.Values{}
	v.Set("legal_entity_id", q.LegalEntityID)
	v.Set("account_codes", q.CashAccountCode)
	// DEBIT: debit - credit, so cash at the bank is positive, the sign of a
	// statement balance.
	v.Set("normal_balance", "DEBIT")
	v.Set("as_of", q.AsOf)
	return v
}

// FetchBalance reads the cash account's balance at q.AsOf and proves every
// record is that account, that cut-off, one currency each.
func (s *HTTPSource) FetchBalance(ctx context.Context, q BalanceQuery) (*domain.BookBalance, error) {
	if q.TenantID == "" || q.PrincipalID == "" || q.LegalEntityID == "" || q.CashAccountCode == "" || q.AsOf == "" {
		return nil, fmt.Errorf("%w: tenant, principal, legal entity, cash account and as-of date are required", domain.ErrBookSourceUnavailable)
	}
	res, err := s.pop.Fetch(ctx, balancePopulation, balanceParams(q), popclient.Headers{
		TenantID: q.TenantID, PrincipalID: q.PrincipalID, LegalEntityID: q.LegalEntityID, CorrelationID: q.CorrelationID,
	})
	if err != nil {
		return nil, err
	}
	inconsistent := func(format string, a ...any) error {
		return fmt.Errorf("%w: account-balances: "+format, append([]any{domain.ErrBookSourceInconsistent}, a...)...)
	}
	out := &domain.BookBalance{AccountCode: q.CashAccountCode, AsOf: q.AsOf, Balances: map[string]exact.Decimal{},
		Watermark: res.Watermark, Source: res.Query}
	for _, r := range res.Records {
		switch {
		case r.Reference != q.CashAccountCode || r.Attributes["account_code"] != q.CashAccountCode:
			return nil, inconsistent("record %q is account %q, not %q", r.RecordID, r.Reference, q.CashAccountCode)
		case r.Attributes["as_of"] != q.AsOf:
			return nil, inconsistent("record %q is as of %q, not %q", r.RecordID, r.Attributes["as_of"], q.AsOf)
		case r.Date > q.AsOf: // YYYY-MM-DD compares as text
			return nil, inconsistent("record %q is dated %s, after the cut-off %s", r.RecordID, r.Date, q.AsOf)
		case !iso4217.MatchString(r.Currency):
			return nil, inconsistent("record %q has currency %q, not an ISO 4217 code", r.RecordID, r.Currency)
		case r.RecordID != q.CashAccountCode+":"+r.Currency:
			return nil, inconsistent("record id %q is not %s:%s", r.RecordID, q.CashAccountCode, r.Currency)
		}
		if _, dup := out.Balances[r.Currency]; dup {
			return nil, inconsistent("two balances in %s", r.Currency)
		}
		out.Balances[r.Currency] = r.Amount
	}
	return out, nil
}
