package store

// Tracker PC-05a (CTO directive ZS-FIN-CTO-002 D1/D2; migration 000037): the columns an ACC-06 run records of the engine
// run it mirrors. See domain/pc05a_engine_projection.go.

import (
	"encoding/json"

	"zoiko.io/financial-close-svc/internal/domain"
)

// engineColumns are an engine projection's column values; all nil for a run ACC-06 measured itself.
type engineColumns struct {
	runID, code, ruleDigest, lifecycle, result, cert, prior any
	ruleVersion, version                                    any
	populations                                             any
}

func engineColumnValues(e *domain.EngineProjection) (engineColumns, error) {
	pops := e.Populations
	if pops == nil {
		pops = []domain.EnginePopulation{}
	}
	raw, err := json.Marshal(pops)
	if err != nil {
		return engineColumns{}, err
	}
	var prior any
	if e.PriorRunID != "" {
		prior = e.PriorRunID
	}
	return engineColumns{runID: e.EngineRunID, code: e.ControlCode, ruleVersion: e.RuleVersion, ruleDigest: e.RuleDigest,
		lifecycle: e.LifecycleState, result: e.ResultState, cert: e.CertificationState, version: e.RunVersion, prior: prior,
		populations: raw}, nil
}
