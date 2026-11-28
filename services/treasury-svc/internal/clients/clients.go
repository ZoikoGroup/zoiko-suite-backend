package clients

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"time"

	"go.uber.org/zap"
	"zoiko.io/treasury-svc/internal/domain"
)

type Clients struct {
	apURL          string
	arURL          string
	obligationsURL string
	http           *http.Client
	log            *zap.Logger
}

func New(apURL, arURL, obligationsURL string, log *zap.Logger) *Clients {
	return &Clients{
		apURL:          apURL,
		arURL:          arURL,
		obligationsURL: obligationsURL,
		http:           &http.Client{Timeout: 3 * time.Second, Transport: newRetryTransport()},
		log:            log,
	}
}

type apInvoice struct {
	InvoiceID     string         `json:"invoice_id"`
	Amount        domain.Decimal `json:"amount"`
	CurrencyCode  string         `json:"currency_code"`
	Status        string         `json:"status"`
	LegalEntityID string         `json:"legal_entity_id"`
	DueDate       time.Time      `json:"due_date"`
}

type arInvoice struct {
	InvoiceID     string         `json:"invoice_id"`
	Amount        domain.Decimal `json:"amount"`
	CurrencyCode  string         `json:"currency_code"`
	Status        string         `json:"status"`
	LegalEntityID string         `json:"legal_entity_id"`
	DueDate       time.Time      `json:"due_date"`
}

type obligation struct {
	ObligationID     string    `json:"obligation_id"`
	LegalEntityID    string    `json:"legal_entity_id"`
	ObligationType   string    `json:"obligation_type"`
	ObligationStatus string    `json:"obligation_status"`
	SourceReference  string    `json:"source_reference"`
	DueDate          time.Time `json:"due_date"`
}

// GetPendingAPCommitments gets the sum of AP commitments (validated, approved, payment_requested)
func (c *Clients) GetPendingAPCommitments(ctx context.Context, tenantID, legalEntityID, currencyCode string) (domain.Decimal, error) {
	u, err := url.Parse(c.apURL + "/v1/invoices")
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("tenant_id", tenantID)
	q.Set("legal_entity_id", legalEntityID)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("X-Tenant-Id", tenantID)

	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("failed to query AP service", zap.Error(err))
		return "", domain.ErrAPServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		c.log.Error("AP service returned non-200 status", zap.Int("status", resp.StatusCode))
		return "", domain.ErrAPServiceUnavailable
	}

	var list []apInvoice
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return "", err
	}

	sum := new(big.Rat)
	for _, inv := range list {
		if inv.CurrencyCode == currencyCode && (inv.Status == "VALIDATED" || inv.Status == "APPROVED" || inv.Status == "PAYMENT_REQUESTED") {
			r, err := domain.ValidateMoney(inv.Amount)
			if err != nil {
				return "", fmt.Errorf("accounts-payable-svc invoice %s: %w", inv.InvoiceID, err)
			}
			sum.Add(sum, r)
		}
	}
	return domain.Decimal(domain.CanonicalAmount(sum)), nil
}

// GetOutstandingObligations queries obligations service and parses numeric values from SourceReference
func (c *Clients) GetOutstandingObligations(ctx context.Context, tenantID, legalEntityID, currencyCode string) (domain.Decimal, domain.Decimal, error) {
	u, err := url.Parse(c.obligationsURL + "/v1/obligations")
	if err != nil {
		return "", "", err
	}
	q := u.Query()
	q.Set("legal_entity_id", legalEntityID)
	q.Set("status", "OPEN") // or IN_PROGRESS/OVERDUE
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("X-Tenant-Id", tenantID)

	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("failed to query Obligations service", zap.Error(err))
		return "", "", domain.ErrObligationsUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return "0", "0", nil
	}
	if resp.StatusCode != http.StatusOK {
		c.log.Error("Obligations service returned non-200 status", zap.Int("status", resp.StatusCode))
		return "", "", domain.ErrObligationsUnavailable
	}

	var list []obligation
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return "", "", err
	}

	var payrollSum, taxSum domain.Decimal = "0", "0"

	// V1 DOCUMENTED GAP: obligations-svc's Obligation struct carries no monetary
	// field — SourceReference is a human-readable citation string (e.g.
	// "Contract #4821 Clause 12.3", "IN-GST-FILING-RULE-07"), not a dollar amount.
	// Parsing digits from it produces fabricated numbers that flow into
	// EffectiveCash and liquidity-breach decisions. Until obligations-svc exposes
	// a real amount field, we return 0/0 here rather than presenting invented
	// figures as authoritative financial data. Track resolution in:
	// https://github.com/ZoikoGroup/zoiko-suite-backend/issues (obligations-svc amount field).
	_ = list // list is decoded to validate the response is well-formed

	return payrollSum, taxSum, nil
}

// GetForecastedInflows aggregates outstanding customer receivables (issued, sent, overdue status)
func (c *Clients) GetForecastedInflows(ctx context.Context, tenantID, legalEntityID, currencyCode string) (domain.Decimal, error) {
	u, err := url.Parse(c.arURL + "/v1/invoices")
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("tenant_id", tenantID)
	q.Set("legal_entity_id", legalEntityID)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("X-Tenant-Id", tenantID)

	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("failed to query AR service", zap.Error(err))
		return "", domain.ErrARServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		c.log.Error("AR service returned non-200 status", zap.Int("status", resp.StatusCode))
		return "", domain.ErrARServiceUnavailable
	}

	var list []arInvoice
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return "", err
	}

	sum := new(big.Rat)
	for _, inv := range list {
		if inv.CurrencyCode == currencyCode && (inv.Status == "ISSUED" || inv.Status == "SENT" || inv.Status == "OVERDUE") {
			r, err := domain.ValidateMoney(inv.Amount)
			if err != nil {
				return "", fmt.Errorf("accounts-receivable-svc invoice %s: %w", inv.InvoiceID, err)
			}
			sum.Add(sum, r)
		}
	}
	return domain.Decimal(domain.CanonicalAmount(sum)), nil
}

// GetLiquidityForecastData queries AR, AP and obligations-svc and builds the expected inflows and outflows that FX
// exposure (BNK-10) and the liquidity forecast are composed from.
//
// Every source must answer. A source that is unreachable, answers anything but 200, or sends a body that does not
// decode is an error (domain.ErrARServiceUnavailable / ErrAPServiceUnavailable / ErrObligationsUnavailable), never an
// empty list: BNK-08 "if a critical source is stale/unavailable, view must show stale/partial confidence and may block
// treasury decisions", BNK-10 "missing/stale material source ... reduces confidence/blocks publication". These used to
// be skipped silently, so an AR outage read as "no receivables" and an exposure snapshot computed during one could be
// published with a falsely low figure (SPEC_DEVIATIONS A38; the bank-balance half of the same rule is A11). A source
// answering 200 with an empty list is a real empty population and is kept.
func (c *Clients) GetLiquidityForecastData(ctx context.Context, tenantID, legalEntityID, currencyCode string) ([]domain.ExpectedCashFlow, []domain.ExpectedCashFlow, error) {
	var inflows, outflows []domain.ExpectedCashFlow

	// 1. AR invoices: receivables still to be collected.
	var ar []arInvoice
	if err := c.fetchList(ctx, c.arURL+"/v1/invoices", tenantID, legalEntityID, true, "accounts-receivable-svc", domain.ErrARServiceUnavailable, &ar); err != nil {
		return nil, nil, err
	}
	for _, inv := range ar {
		if inv.CurrencyCode == currencyCode && (inv.Status == "ISSUED" || inv.Status == "SENT" || inv.Status == "OVERDUE") {
			if _, verr := domain.ValidateMoney(inv.Amount); verr != nil {
				return nil, nil, fmt.Errorf("accounts-receivable-svc invoice %s: %w", inv.InvoiceID, verr)
			}
			inflows = append(inflows, domain.ExpectedCashFlow{Amount: inv.Amount, DueDate: inv.DueDate, Category: "RECEIVABLE"})
		}
	}

	// 2. AP invoices: payables still to be paid.
	var ap []apInvoice
	if err := c.fetchList(ctx, c.apURL+"/v1/invoices", tenantID, legalEntityID, true, "accounts-payable-svc", domain.ErrAPServiceUnavailable, &ap); err != nil {
		return nil, nil, err
	}
	for _, inv := range ap {
		if inv.CurrencyCode == currencyCode && (inv.Status == "VALIDATED" || inv.Status == "APPROVED" || inv.Status == "PAYMENT_REQUESTED") {
			if _, verr := domain.ValidateMoney(inv.Amount); verr != nil {
				return nil, nil, fmt.Errorf("accounts-payable-svc invoice %s: %w", inv.InvoiceID, verr)
			}
			outflows = append(outflows, domain.ExpectedCashFlow{Amount: inv.Amount, DueDate: inv.DueDate, Category: "PAYABLE"})
		}
	}

	// 3. Obligations.
	var obs []obligation
	if err := c.fetchList(ctx, c.obligationsURL+"/v1/obligations", tenantID, legalEntityID, false, "obligations-svc", domain.ErrObligationsUnavailable, &obs); err != nil {
		return nil, nil, err
	}
	// V1 DOCUMENTED GAP: no monetary field on Obligation — use due_date
	// for schedule forecasting only; amount is excluded until the field exists.
	for _, o := range obs {
		if o.ObligationStatus == "CLOSED" {
			continue
		}
		outflows = append(outflows, domain.ExpectedCashFlow{
			Amount:   "0", // No monetary field available in obligations-svc v1
			DueDate:  o.DueDate,
			Category: "OBLIGATION",
		})
	}

	return inflows, outflows, nil
}

// fetchList GETs one source population into out. Anything but a decodable 200 is unavailable (wrapping unavailable,
// with the source and the reason), and the response body is always closed: it used to be left open on every non-200,
// holding a connection per failed call.
func (c *Clients) fetchList(ctx context.Context, base, tenantID, legalEntityID string, withTenantParam bool, source string, unavailable error, out any) error {
	u, err := url.Parse(base)
	if err != nil {
		return fmt.Errorf("%w: bad %s URL: %v", unavailable, source, err)
	}
	q := u.Query()
	if withTenantParam {
		q.Set("tenant_id", tenantID)
	}
	q.Set("legal_entity_id", legalEntityID)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return fmt.Errorf("%w: %v", unavailable, err)
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("liquidity source unreachable", zap.String("source", source), zap.Error(err))
		return fmt.Errorf("%w: %v", unavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		c.log.Error("liquidity source answered non-200", zap.String("source", source), zap.Int("status", resp.StatusCode))
		return fmt.Errorf("%w: answered %d", unavailable, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		c.log.Error("liquidity source sent an undecodable body", zap.String("source", source), zap.Error(err))
		return fmt.Errorf("%w: undecodable response: %v", unavailable, err)
	}
	return nil
}
