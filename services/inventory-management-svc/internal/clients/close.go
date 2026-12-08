// Package clients holds inventory-management-svc's outbound HTTP clients
// to other platform services.
package clients

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"time"

	"go.uber.org/zap"

	"zoiko.io/inventory-management-svc/internal/domain"
)

type Clients struct {
	closeURL  string
	ledgerURL string
	http      *http.Client
	log       *zap.Logger

	kernelBookID, kernelCurrency string
}

func New(closeURL, ledgerURL string, log *zap.Logger) *Clients {
	return &Clients{closeURL: closeURL, ledgerURL: ledgerURL, http: &http.Client{Timeout: 5 * time.Second}, log: log}
}

type periodStatusResp struct {
	CloseStatus string `json:"close_status"`
}

// CheckPeriodOpen is INV-03's own "hard-closed-period" dependency on
// financial-close-svc — the spec's own negative path, "Hard-closed
// movement backdated without correction path." Mirrors
// asset-management-svc's own internal/clients.Clients.CheckPeriodOpen
// exactly: a period financial-close-svc has never heard of defaults to
// open (this service does not own the calendar), and an unreachable
// financial-close-svc fails CLOSED, never silently open.
func (c *Clients) CheckPeriodOpen(ctx context.Context, tenantID, legalEntityID, periodName string) error {
	u, err := url.Parse(c.closeURL + "/v1/close/periods/status")
	if err != nil {
		return err
	}
	q := u.Query()
	q.Set("legal_entity_id", legalEntityID)
	q.Set("period_name", periodName)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return domain.ErrStoreUnavailable
	}
	req.Header.Set("X-Tenant-Id", tenantID)

	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("financial-close-svc unreachable — failing closed on movement commit", zap.Error(err))
		return domain.ErrPeriodCheckUnavailable
	}
	defer resp.Body.Close()

	// financial-close-svc answers an unregistered period 200 UNREGISTERED, so a 404 means the call was misrouted:
	// fail closed, never "assume open".
	if resp.StatusCode == http.StatusNotFound {
		c.log.Error("financial-close-svc answered 404 for the period status — misrouted; failing closed")
		return domain.ErrPeriodCheckUnavailable
	}
	if resp.StatusCode != http.StatusOK {
		c.log.Error("unexpected status from financial-close-svc — failing closed", zap.Int("status", resp.StatusCode))
		return domain.ErrPeriodCheckUnavailable
	}

	var statusResp periodStatusResp
	if err := json.NewDecoder(resp.Body).Decode(&statusResp); err != nil {
		return domain.ErrPeriodCheckUnavailable
	}
	// financial-close-svc serves the legacy close_status as OPEN (posting unrestricted) or LOCKED, and
	// UNREGISTERED for a period it has no record of. Anything else is refused, never read as open.
	switch statusResp.CloseStatus {
	case "OPEN":
		return nil
	case "LOCKED", "CLOSED":
		return domain.ErrPeriodLocked
	case "UNREGISTERED":
		return domain.ErrPeriodNotRegistered
	default:
		c.log.Error("unrecognized close_status from financial-close-svc — failing closed", zap.String("close_status", statusResp.CloseStatus))
		return domain.ErrPeriodCheckUnavailable
	}
}
