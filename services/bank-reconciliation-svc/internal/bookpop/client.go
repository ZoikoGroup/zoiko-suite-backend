// Package bookpop reads the BOOK side of a bank reconciliation (BR-02a): the
// general-ledger postings on the run's cash account for its statement date,
// through general-ledger-svc's control population contract
// (docs/architecture/control-population-contract.md, population
// "account-postings").
//
// Every rule a caller of that contract must honour is enforced here, ported
// from financial-control-svc's internal/source client, which already relies
// on it: a watermark is required and must be identical on every page;
// declared_totals are required, identical on every page, and must tie to the
// records actually received (count and exact per-currency totals); the
// cursor must advance. Anything else fails closed: a population that can't be
// proven complete is never frozen.
//
// The ledger reads the BOOK side for the human who froze the run: the
// verified X-Principal-Id is forwarded, and general-ledger-svc authorizes that
// principal for GL_CONTROL_POPULATION_READ on the entity.
package bookpop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

const (
	population = "account-postings"
	// pageSize is general-ledger-svc's maximum page for this population.
	pageSize = 5000
	// maxRecords is the contract's hard cap (above it the source answers 422).
	maxRecords = 200000
	// maxPages bounds the loop even if a source misbehaves.
	maxPages       = maxRecords/pageSize + 2
	maxResponseLen = 64 << 20
)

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
	baseURL string
	http    *http.Client
}

// NewHTTPSource reads from general-ledger-svc at baseURL (no trailing slash).
func NewHTTPSource(baseURL string) *HTTPSource {
	return &HTTPSource{baseURL: baseURL, http: &http.Client{Timeout: 15 * time.Second}}
}

type wireRecord struct {
	RecordID   string            `json:"record_id"`
	Reference  string            `json:"reference"`
	Amount     string            `json:"amount"`
	Currency   string            `json:"currency"`
	Date       string            `json:"date"`
	Attributes map[string]string `json:"attributes"`
}

type wireTotals struct {
	RowCount int               `json:"row_count"`
	Totals   map[string]string `json:"totals"`
}

type wirePage struct {
	Records        []wireRecord `json:"records"`
	NextCursor     string       `json:"next_cursor"`
	Watermark      string       `json:"watermark"`
	DeclaredTotals *wireTotals  `json:"declared_totals"`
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
	base := params(q)
	out := &domain.BookPopulation{
		CashAccountCode: q.CashAccountCode,
		Source:          "general-ledger-svc/v1/control-populations/" + population + "?" + base.Encode(),
	}
	var declared *wireTotals
	cursor := ""
	for page := 0; ; page++ {
		if page > maxPages {
			return nil, fmt.Errorf("%w: more than %d pages", domain.ErrBookSourceInconsistent, maxPages)
		}
		p, err := s.page(ctx, q, base, cursor)
		if err != nil {
			return nil, err
		}
		if p.Watermark == "" {
			return nil, fmt.Errorf("%w: no watermark, so the population can't be reproduced", domain.ErrBookSourceInconsistent)
		}
		if p.DeclaredTotals == nil {
			return nil, fmt.Errorf("%w: no declared_totals, so a short transfer can't be detected", domain.ErrBookSourceInconsistent)
		}
		if page == 0 {
			out.Watermark, declared = p.Watermark, p.DeclaredTotals
		} else {
			if p.Watermark != out.Watermark {
				return nil, fmt.Errorf("%w: watermark changed mid-read (%s -> %s)", domain.ErrBookSourceInconsistent, out.Watermark, p.Watermark)
			}
			if !sameTotals(declared, p.DeclaredTotals) {
				return nil, fmt.Errorf("%w: declared_totals changed mid-read", domain.ErrBookSourceInconsistent)
			}
		}
		for _, r := range p.Records {
			it, err := toItem(r, q)
			if err != nil {
				return nil, err
			}
			out.Items = append(out.Items, it)
		}
		if len(out.Items) > maxRecords {
			return nil, fmt.Errorf("%w: more than %d records", domain.ErrBookSourceInconsistent, maxRecords)
		}
		if p.NextCursor == "" {
			break
		}
		if p.NextCursor == cursor {
			return nil, fmt.Errorf("%w: cursor did not advance", domain.ErrBookSourceInconsistent)
		}
		cursor = p.NextCursor
	}
	if err := tieOut(out.Items, declared); err != nil {
		return nil, err
	}
	return out, nil
}

// toItem validates one record against the query it answers: a source that
// returns a posting outside the requested account or date, with no journal,
// or with an inexact amount is not trusted.
func toItem(r wireRecord, q Query) (domain.BookItem, error) {
	bad := func(why string) (domain.BookItem, error) {
		return domain.BookItem{}, fmt.Errorf("%w: record %q %s", domain.ErrBookSourceInconsistent, r.RecordID, why)
	}
	if r.RecordID == "" {
		return bad("has no record_id")
	}
	amount, err := exact.Parse(r.Amount)
	if err != nil || r.Amount == "" {
		return bad("has an amount that isn't an exact decimal")
	}
	if r.Currency == "" {
		return bad("has no currency")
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
		Amount:          amount,
		Currency:        r.Currency,
		TransactionDate: r.Date,
	}, nil
}

// tieOut checks the source's own control totals against what was received, so
// a truncated or altered transfer can't pass as the whole population.
func tieOut(items []domain.BookItem, d *wireTotals) error {
	if d.RowCount != len(items) {
		return fmt.Errorf("%w: declared %d rows, received %d", domain.ErrBookSourceInconsistent, d.RowCount, len(items))
	}
	got := map[string]*big.Rat{}
	for _, it := range items {
		if got[it.Currency] == nil {
			got[it.Currency] = new(big.Rat)
		}
		got[it.Currency].Add(got[it.Currency], it.Amount.Rat())
	}
	for cur, sum := range got {
		want, ok := ratOf(d.Totals[cur])
		if !ok || want.Cmp(sum) != 0 {
			return fmt.Errorf("%w: %s total received is %s, declared %q", domain.ErrBookSourceInconsistent, cur, sum.FloatString(12), d.Totals[cur])
		}
	}
	for cur, v := range d.Totals {
		if got[cur] != nil {
			continue
		}
		if r, ok := ratOf(v); !ok || r.Sign() != 0 {
			return fmt.Errorf("%w: declared a %s total of %q with no records", domain.ErrBookSourceInconsistent, cur, v)
		}
	}
	return nil
}

func sameTotals(a, b *wireTotals) bool {
	if a.RowCount != b.RowCount || len(a.Totals) != len(b.Totals) {
		return false
	}
	for c, v := range a.Totals {
		x, ok1 := ratOf(v)
		y, ok2 := ratOf(b.Totals[c])
		if !ok1 || !ok2 || x.Cmp(y) != 0 {
			return false
		}
	}
	return true
}

func ratOf(s string) (*big.Rat, bool) {
	d, err := exact.Parse(s)
	if err != nil || s == "" {
		return nil, false
	}
	return d.Rat(), true
}

func (s *HTTPSource) page(ctx context.Context, q Query, base url.Values, cursor string) (*wirePage, error) {
	v := url.Values{}
	for k, vs := range base {
		v[k] = vs
	}
	v.Set("limit", strconv.Itoa(pageSize))
	if cursor != "" {
		v.Set("cursor", cursor)
	}
	u := s.baseURL + "/v1/control-populations/" + population + "?" + v.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrBookSourceUnavailable, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Tenant-Id", q.TenantID)
	req.Header.Set("X-Principal-Id", q.PrincipalID)
	req.Header.Set("X-Legal-Entity-Id", q.LegalEntityID)
	if q.CorrelationID != "" {
		req.Header.Set("X-Correlation-ID", q.CorrelationID)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrBookSourceUnavailable, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("%w", domain.ErrBookSourceForbidden)
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("%w: HTTP %d: %s", domain.ErrBookSourceUnavailable, resp.StatusCode, body)
	}
	var p wirePage
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseLen)).Decode(&p); err != nil {
		return nil, fmt.Errorf("%w: unreadable page: %v", domain.ErrBookSourceInconsistent, err)
	}
	return &p, nil
}

// IsSourceError reports whether err is one of the BOOK-side source errors, so
// a caller can map it without listing them.
func IsSourceError(err error) bool {
	return errors.Is(err, domain.ErrBookSourceUnavailable) || errors.Is(err, domain.ErrBookSourceInconsistent) ||
		errors.Is(err, domain.ErrBookSourceForbidden)
}
