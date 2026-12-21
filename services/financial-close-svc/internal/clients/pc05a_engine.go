package clients

// Tracker PC-05a (CTO directive ZS-FIN-CTO-002 D1/D2): ACC-06 reads the ZS-CONTROL engine's AP and AR runs
// (financial-control-svc /controls/v1). Every failure to get an answer is ErrFinancialControlUnavailable: "could not ask"
// is never read as a result, and at hard close it denies.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/domain"
)

// ErrEngineRunNotFound: the engine has no such run (or none for the control, entity and period).
var ErrEngineRunNotFound = fmt.Errorf("%w: no engine run", domain.ErrEngineRunNotFound)

type engineDefinition struct {
	ControlDefinitionID string `json:"control_definition_id"`
	ControlCode         string `json:"control_code"`
}

type engineRunListItem struct {
	domain.EngineRun
	CreatedAt time.Time `json:"created_at"`
}

// engineGet GETs path from financial-control-svc into out. 404 is ErrEngineRunNotFound; anything else that is not 200
// with a decodable body is ErrFinancialControlUnavailable.
func (c *Clients) engineGet(ctx context.Context, tenantID, principalID, path string, q url.Values, out any) error {
	u := c.financialControlURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return domain.ErrFinancialControlUnavailable
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("financial-control-svc engine read failed", zap.String("path", path), zap.Error(err))
		return domain.ErrFinancialControlUnavailable
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return ErrEngineRunNotFound
	default:
		c.log.Error("financial-control-svc engine read returned non-200", zap.String("path", path), zap.Int("status", resp.StatusCode))
		return domain.ErrFinancialControlUnavailable
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out); err != nil {
		c.log.Error("financial-control-svc engine answer undecodable", zap.String("path", path), zap.Error(err))
		return domain.ErrFinancialControlUnavailable
	}
	return nil
}

// EngineControlDefinitionID is the engine's definition id of controlCode. ErrEngineRunNotFound when it is not defined.
func (c *Clients) EngineControlDefinitionID(ctx context.Context, tenantID, principalID, controlCode string) (string, error) {
	var defs struct {
		Items []engineDefinition `json:"items"`
	}
	if err := c.engineGet(ctx, tenantID, principalID, "/controls/v1/definitions", url.Values{"limit": {"500"}}, &defs); err != nil {
		return "", err
	}
	for _, d := range defs.Items {
		if d.ControlCode == controlCode && d.ControlDefinitionID != "" {
			return d.ControlDefinitionID, nil
		}
	}
	return "", fmt.Errorf("%w: control %s is not defined in the engine", ErrEngineRunNotFound, controlCode)
}

// FindCurrentEngineRun is the engine's current run of the definition for the entity and period: the latest one not
// superseded. ErrEngineRunNotFound when there is none.
func (c *Clients) FindCurrentEngineRun(ctx context.Context, tenantID, principalID, defID, legalEntityID, periodID string) (*domain.EngineRun, error) {
	var runs struct {
		Items []engineRunListItem `json:"items"`
	}
	if err := c.engineGet(ctx, tenantID, principalID, "/controls/v1/runs", url.Values{"control_definition_id": {defID},
		"legal_entity_id": {legalEntityID}, "period_id": {periodID}, "limit": {"200"}}, &runs); err != nil {
		return nil, err
	}
	var best *engineRunListItem
	for i := range runs.Items {
		r := &runs.Items[i]
		if r.LifecycleState == domain.EngineLifecycleSuperseded || (r.SupersededByRunID != nil && *r.SupersededByRunID != "") {
			continue
		}
		if r.LegalEntityID != legalEntityID || r.PeriodID != periodID {
			continue
		}
		if best == nil || r.CreatedAt.After(best.CreatedAt) || (r.CreatedAt.Equal(best.CreatedAt) && r.RunID > best.RunID) {
			best = r
		}
	}
	if best == nil {
		return nil, fmt.Errorf("%w: definition %s has no current run for %s %s", ErrEngineRunNotFound, defID, legalEntityID, periodID)
	}
	run := best.EngineRun
	return &run, nil
}

// GetEngineRun reads one engine run.
func (c *Clients) GetEngineRun(ctx context.Context, tenantID, principalID, runID string) (*domain.EngineRun, error) {
	var run domain.EngineRun
	if err := c.engineGet(ctx, tenantID, principalID, "/controls/v1/runs/"+url.PathEscape(runID), nil, &run); err != nil {
		return nil, err
	}
	if run.RunID != runID {
		return nil, domain.ErrFinancialControlUnavailable
	}
	return &run, nil
}

// GetEnginePopulations reads the references to an engine run's frozen populations (not their records).
func (c *Clients) GetEnginePopulations(ctx context.Context, tenantID, principalID, runID string) ([]domain.EnginePopulation, error) {
	var out struct {
		RunID       string                    `json:"run_id"`
		Populations []domain.EnginePopulation `json:"populations"`
	}
	if err := c.engineGet(ctx, tenantID, principalID, "/controls/v1/runs/"+url.PathEscape(runID)+"/population", nil, &out); err != nil {
		return nil, err
	}
	if out.RunID != runID {
		return nil, domain.ErrFinancialControlUnavailable
	}
	return out.Populations, nil
}
