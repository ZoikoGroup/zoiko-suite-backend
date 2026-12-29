package handler_test

import (
	"context"

	"zoiko.io/financial-close-svc/internal/domain"
)

// engineStub is the ZS-CONTROL engine as the stub clients answer it (tracker PC-05a).
type engineStub struct {
	defs  map[string]string                    // control code -> definition id
	runs  map[string]*domain.EngineRun         // run id -> run
	pops  map[string][]domain.EnginePopulation // run id -> populations
	err   error                                // every engine call fails with err when set
	calls int
}

func (c *stubClients) EngineControlDefinitionID(_ context.Context, _, _, code string) (string, error) {
	c.eng.calls++
	if c.eng.err != nil {
		return "", c.eng.err
	}
	if id, ok := c.eng.defs[code]; ok {
		return id, nil
	}
	return "", domain.ErrEngineRunNotFound
}

func (c *stubClients) FindCurrentEngineRun(_ context.Context, _, _, defID, entity, period string) (*domain.EngineRun, error) {
	c.eng.calls++
	if c.eng.err != nil {
		return nil, c.eng.err
	}
	var best *domain.EngineRun
	for _, r := range c.eng.runs {
		if r.ControlDefinitionID == defID && r.LegalEntityID == entity && r.PeriodID == period && r.LifecycleState != domain.EngineLifecycleSuperseded {
			if best == nil || r.RunID > best.RunID {
				best = r
			}
		}
	}
	if best == nil {
		return nil, domain.ErrEngineRunNotFound
	}
	cp := *best
	return &cp, nil
}

func (c *stubClients) GetEngineRun(_ context.Context, _, _, runID string) (*domain.EngineRun, error) {
	c.eng.calls++
	if c.eng.err != nil {
		return nil, c.eng.err
	}
	r, ok := c.eng.runs[runID]
	if !ok {
		return nil, domain.ErrEngineRunNotFound
	}
	cp := *r
	return &cp, nil
}

func (c *stubClients) GetEnginePopulations(_ context.Context, _, _, runID string) ([]domain.EnginePopulation, error) {
	c.eng.calls++
	if c.eng.err != nil {
		return nil, c.eng.err
	}
	return append([]domain.EnginePopulation(nil), c.eng.pops[runID]...), nil
}
