package clients

// Tracker TR-16b (SPEC_DEVIATIONS A28, B40): the accounting period of a cross-entity transfer's journal comes from
// REF-05 (accounting-period-svc), the period authority, not from the calendar month. ZS-SVC-U-001 REF-05: "Posting
// services must consult period state server-side"; period boundaries come from the entity's fiscal calendar.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
)

type periodResolution struct {
	PeriodKey      string `json:"period_key"`
	State          string `json:"state"`
	PostingAllowed *bool  `json:"posting_allowed"`
	Reason         string `json:"reason"`
	Code           string `json:"code"`
}

// ResolvePostingPeriod asks accounting-period-svc which period of legalEntityID covers date and whether it accepts a
// posting (GET /v1/accounting-periods:resolve, purpose=post, no book or module scope: the same question
// general-ledger-svc's own gate asks, so both name the same period).
//
// A period that exists but refuses postings is returned with PostingAllowed false and no error: the caller still
// needs its key to find a journal posted before it closed. No period covering the date, or several that disagree, is
// ErrAccountingPeriodNotOpen. Anything else (unreachable, unconfigured, a 5xx, an unreadable answer) is
// ErrAccountingPeriodUnavailable: the gate never defaults to open.
func (c *TransferClients) ResolvePostingPeriod(ctx context.Context, tenantID, legalEntityID string, date time.Time) (domain.PostingPeriod, error) {
	if c.accountingPeriodURL == "" {
		c.log.Error("ACCOUNTING_PERIOD_URL is not configured: a cross-entity journal's period cannot be resolved")
		return domain.PostingPeriod{}, domain.ErrAccountingPeriodUnavailable
	}
	day := date.UTC().Format("2006-01-02")
	q := url.Values{}
	q.Set("legal_entity_id", legalEntityID)
	q.Set("date", day)
	q.Set("purpose", "post")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.accountingPeriodURL+"/v1/accounting-periods:resolve?"+q.Encode(), nil)
	if err != nil {
		return domain.PostingPeriod{}, domain.ErrAccountingPeriodUnavailable
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("accounting-period-svc unreachable", zap.Error(err))
		return domain.PostingPeriod{}, domain.ErrAccountingPeriodUnavailable
	}
	defer resp.Body.Close()
	var body periodResolution
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body)
	switch resp.StatusCode {
	case http.StatusOK:
		if decodeErr != nil || body.PostingAllowed == nil || body.PeriodKey == "" {
			c.log.Error("accounting-period-svc returned an unreadable resolution", zap.Int("status", resp.StatusCode))
			return domain.PostingPeriod{}, domain.ErrAccountingPeriodUnavailable
		}
		return domain.PostingPeriod{Key: body.PeriodKey, Date: day, State: body.State,
			PostingAllowed: *body.PostingAllowed, Reason: body.Reason}, nil
	case http.StatusNotFound:
		return domain.PostingPeriod{}, fmt.Errorf("%w: no accounting period of legal entity %s covers %s", domain.ErrAccountingPeriodNotOpen, legalEntityID, day)
	case http.StatusConflict:
		return domain.PostingPeriod{}, fmt.Errorf("%w: several accounting periods of legal entity %s cover %s and disagree", domain.ErrAccountingPeriodNotOpen, legalEntityID, day)
	default:
		c.log.Error("unexpected status from accounting-period-svc", zap.Int("status", resp.StatusCode), zap.String("code", body.Code))
		return domain.PostingPeriod{}, domain.ErrAccountingPeriodUnavailable
	}
}

// glPeriodRefusals are general-ledger-svc's definitive refusals of a posting date (writePeriodErr): retrying the same
// posting will not get past them until the Controller reopens the period.
var glPeriodRefusals = map[string]bool{
	"period_locked":                true,
	"soft_close_override_required": true,
	"period_not_registered":        true,
	"period_ambiguous":             true,
}

// glPeriodRefusal turns general-ledger-svc's refusal of the posting period into ErrAccountingPeriodNotOpen; nil when
// err is not one.
func glPeriodRefusal(err error) error {
	var se *statusError
	if errors.As(err, &se) && glPeriodRefusals[se.code] {
		return fmt.Errorf("%w: general-ledger-svc refused the posting (%s)", domain.ErrAccountingPeriodNotOpen, se.code)
	}
	return nil
}

type postingBySource struct {
	Status    string  `json:"status"`
	JournalID *string `json:"journal_id"`
}

// FindTreasuryTransferJournal returns the journal general-ledger-svc committed for transferID (its source_event_id),
// found false when there is none (GET /v1/postings/by-source). It lets a transfer whose journal was posted, but not
// recorded here before its period closed, record that journal instead of being refused or posting a second one.
// TR-05b2 (B50): read as treasury's workload for a tenant on it, as the posting is.
func (c *TransferClients) FindTreasuryTransferJournal(ctx context.Context, tenantID, principalID, correlationID, transferID string) (string, bool, error) {
	var out postingBySource
	err := c.serviceCall(ctx, "transfer journal lookup", AudienceLedger, http.MethodGet, "/v1/postings/by-source?source_event_id="+url.QueryEscape(transferID),
		tenantID, principalID, correlationID, nil, &out)
	var se *statusError
	if errors.As(err, &se) && se.status == http.StatusNotFound {
		return "", false, nil
	}
	if err != nil {
		workload := c.TransferPostingIdentity(tenantID) == domain.CorrectionIdentityWorkload
		if err := c.transferRefusal(workload, domain.ErrTransferLedgerRefused, "reading the transfer's journal", err); err != nil {
			return "", false, err
		}
		c.log.Error("general-ledger-svc GetPostingBySource failed", zap.Error(err))
		return "", false, domain.ErrGLServiceUnavailable
	}
	if out.Status != "COMMITTED" || out.JournalID == nil || *out.JournalID == "" {
		return "", false, nil
	}
	return *out.JournalID, true, nil
}
