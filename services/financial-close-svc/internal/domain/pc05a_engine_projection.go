package domain

// Tracker PC-05a (CTO directive ZS-FIN-CTO-002 D1/D2): ACC-06's AP and AR controls are projections of the ZS-CONTROL
// engine's runs (financial-control-svc FIN-CTRL-001 AR to GL, FIN-CTRL-002 AP to GL).
//
// D1: "financial-control-svc owns FIN-CTRL-001 AR and FIN-CTRL-002 AP, matching, frozen population and certified exception
// decisions ... ACC-06 records run ID, snapshot references, counts, totals, watermark, hashes and result; never stores a
// parallel population or computes a competing result."
// D2: "Engine is the only lifecycle authority for AP/AR ... ACC-06 mirrors MATCH as MATCHED only when population asserted;
// VARIANCE/PARTIAL/INDETERMINATE as EXCEPTION with reasons; certification is a read-only reliance on the current certified
// engine run (no second certification). Show stale, superseded, invalidated, unavailable distinctly ... projection lag
// cannot grant close. Hard close must validate live authoritative certificate/version and watermarks ... A timeout or
// incompatible contract denies close."

import (
	"fmt"
	"math/big"
	"sort"
	"strings"
)

// Engine control codes ACC-06 projects.
const (
	EngineControlAR = "FIN-CTRL-001"
	EngineControlAP = "FIN-CTRL-002"
)

// EngineControlCode is the engine control an ACC-06 subledger is projected from; ok is false for subledgers the engine
// does not run (ACC-06 keeps measuring those, as POPULATION_NOT_ASSERTED diagnostics, ZS-FIN-CTO-002 D3).
func EngineControlCode(subledger string) (string, bool) {
	switch subledger {
	case "AR":
		return EngineControlAR, true
	case "AP":
		return EngineControlAP, true
	}
	return "", false
}

// The engine's states, as financial-control-svc names them (ZS-CONTROL-001 §7).
const (
	EngineLifecycleCertified  = "CERTIFIED"
	EngineLifecycleSuperseded = "SUPERSEDED"
	EngineLifecycleFailed     = "FAILED"
	EngineLifecycleExpired    = "EXPIRED"
	EngineResultPass          = "PASS"
	EngineResultPassApprovedX = "PASS_WITH_APPROVED_EXCEPTIONS"
	EngineResultFail          = "FAIL"
	EngineResultIndeterminate = "INDETERMINATE"
	EngineResultNotEvaluated  = "NOT_EVALUATED"
	EngineCertCertified       = "CERTIFIED"
)

// EngineRun is the part of a financial-control-svc run ACC-06 reads.
type EngineRun struct {
	RunID               string  `json:"run_id"`
	LegalEntityID       string  `json:"legal_entity_id"`
	ControlDefinitionID string  `json:"control_definition_id"`
	RuleVersion         int     `json:"rule_version"`
	RuleDigest          string  `json:"rule_digest"`
	PeriodID            string  `json:"period_id"`
	PriorRunID          *string `json:"prior_run_id,omitempty"`
	SupersededByRunID   *string `json:"superseded_by_run_id,omitempty"`
	LifecycleState      string  `json:"lifecycle_state"`
	ResultState         string  `json:"result_state"`
	CertificationState  string  `json:"certification_state"`
	Version             int     `json:"version"`
}

// EngineCurrencyTotal is one currency's control total of a frozen population.
type EngineCurrencyTotal struct {
	Currency string `json:"currency"`
	Count    int    `json:"count"`
	Total    string `json:"total"`
}

// EnginePopulation is the reference to one side of an engine run's frozen population: never the records themselves.
type EnginePopulation struct {
	PopulationID   string                `json:"population_id"`
	Side           string                `json:"side"`
	SourceSystem   string                `json:"source_system,omitempty"`
	RowCount       int                   `json:"row_count"`
	Totals         []EngineCurrencyTotal `json:"control_totals"`
	PopulationHash string                `json:"population_hash"`
	Watermark      string                `json:"source_watermark"`
}

// EngineProjection is what an ACC-06 run records of the engine run it mirrors.
type EngineProjection struct {
	EngineRunID        string             `json:"engine_run_id"`
	ControlCode        string             `json:"engine_control_code"`
	RuleVersion        int                `json:"engine_rule_version"`
	RuleDigest         string             `json:"engine_rule_digest"`
	LifecycleState     string             `json:"engine_lifecycle_state"`
	ResultState        string             `json:"engine_result_state"`
	CertificationState string             `json:"engine_certification_state"`
	RunVersion         int                `json:"engine_run_version"`
	PriorRunID         string             `json:"engine_prior_run_id,omitempty"`
	Populations        []EnginePopulation `json:"engine_populations"`
}

// EngineProjectionResult is the ACC-06 run a projection becomes.
type EngineProjectionResult struct {
	Projection          EngineProjection
	Status              string // MATCHED | EXCEPTION
	PopulationAssertion string
	SubledgerTotal      float64 // the engine's side A total when both sides are one and the same currency, else 0
	GLBalance           float64
	Difference          float64
	Reasons             []string // why it is not MATCHED, or why its population is not asserted
}

var (
	// ErrEngineRunMismatch: the engine run is not the requested control, entity or period.
	ErrEngineRunMismatch = errorString("the engine run is not this control, legal entity or period")
	// ErrEngineRunNotFound: the engine has no such run, or no current run of the control for the entity and period.
	ErrEngineRunNotFound = errorString("financial-control-svc has no run of this control for the legal entity and period")
)

// populationsAsserted: both sides frozen, each with a hash and a source watermark.
func populationsAsserted(pops []EnginePopulation) (bool, string) {
	sides := map[string]EnginePopulation{}
	for _, p := range pops {
		sides[strings.ToUpper(p.Side)] = p
	}
	for _, s := range []string{"A", "B"} {
		p, ok := sides[s]
		switch {
		case !ok:
			return false, "side " + s + " has no frozen population"
		case strings.TrimSpace(p.PopulationHash) == "":
			return false, "side " + s + " population has no hash"
		case strings.TrimSpace(p.Watermark) == "":
			return false, "side " + s + " population has no source watermark"
		}
	}
	return true, ""
}

// ProjectEngineRun turns an engine run into the ACC-06 run that mirrors it. MATCHED only for an engine PASS (or PASS
// with approved exceptions) whose two populations are frozen with hashes and watermarks; everything else is EXCEPTION
// with its reasons. The engine's certification is carried as a fact, never as ACC-06's own.
func ProjectEngineRun(run EngineRun, pops []EnginePopulation, controlCode, legalEntityID, period string) (*EngineProjectionResult, error) {
	if run.RunID == "" || run.LegalEntityID != legalEntityID || run.PeriodID != period {
		return nil, fmt.Errorf("%w: run %q is for entity %q, period %q", ErrEngineRunMismatch, run.RunID, run.LegalEntityID, run.PeriodID)
	}
	sorted := append([]EnginePopulation(nil), pops...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Side < sorted[j].Side })
	prior := ""
	if run.PriorRunID != nil {
		prior = *run.PriorRunID
	}
	out := &EngineProjectionResult{Projection: EngineProjection{EngineRunID: run.RunID, ControlCode: controlCode, RuleVersion: run.RuleVersion,
		RuleDigest: run.RuleDigest, LifecycleState: run.LifecycleState, ResultState: run.ResultState, CertificationState: run.CertificationState,
		RunVersion: run.Version, PriorRunID: prior, Populations: sorted}, Status: "EXCEPTION", PopulationAssertion: PopulationNotAsserted}

	asserted, why := populationsAsserted(sorted)
	evaluated := run.ResultState == EngineResultPass || run.ResultState == EngineResultPassApprovedX || run.ResultState == EngineResultFail
	switch {
	case !asserted:
		out.Reasons = append(out.Reasons, "population not asserted: "+why)
	case !evaluated:
		out.Reasons = append(out.Reasons, "the engine could not establish the result ("+run.ResultState+")")
	default:
		out.PopulationAssertion = PopulationAsserted
	}
	switch run.ResultState {
	case EngineResultPass, EngineResultPassApprovedX:
		if out.PopulationAssertion == PopulationAsserted {
			out.Status = "MATCHED"
		}
	case EngineResultFail:
		out.Reasons = append(out.Reasons, "the engine found a variance (FAIL)")
	}
	switch run.LifecycleState {
	case EngineLifecycleSuperseded, EngineLifecycleFailed, EngineLifecycleExpired:
		out.Status = "EXCEPTION"
		out.Reasons = append(out.Reasons, "the engine run is "+run.LifecycleState)
	}
	out.SubledgerTotal, out.GLBalance, out.Difference = sideTotals(sorted)
	return out, nil
}

// sideTotals are the A (subledger) and B (ledger) totals when each side has exactly one currency and it is the same one;
// otherwise all zero (the populations' own totals are recorded).
func sideTotals(pops []EnginePopulation) (a, b, diff float64) {
	var ta, tb *EngineCurrencyTotal
	for i := range pops {
		if len(pops[i].Totals) != 1 {
			return 0, 0, 0
		}
		switch strings.ToUpper(pops[i].Side) {
		case "A":
			ta = &pops[i].Totals[0]
		case "B":
			tb = &pops[i].Totals[0]
		}
	}
	if ta == nil || tb == nil || ta.Currency != tb.Currency {
		return 0, 0, 0
	}
	ra, okA := new(big.Rat).SetString(ta.Total)
	rb, okB := new(big.Rat).SetString(tb.Total)
	if !okA || !okB {
		return 0, 0, 0
	}
	fa, _ := ra.Float64()
	fb, _ := rb.Float64()
	fd, _ := new(big.Rat).Sub(ra, rb).Float64()
	return fa, fb, fd
}

// EngineRelianceIssue is why the close cannot rely, now, on the engine run a projection recorded: "" when it can. It
// compares the projection with the engine's live answer: the run must still be the certified, passing, current run, at
// the version the projection recorded, with the same frozen populations.
func EngineRelianceIssue(stored EngineProjection, live EngineRun, livePops []EnginePopulation) string {
	switch {
	case live.RunID != stored.EngineRunID:
		return "the engine returned another run"
	case live.LifecycleState == EngineLifecycleSuperseded || (live.SupersededByRunID != nil && *live.SupersededByRunID != ""):
		return "the engine run was superseded; refresh the control"
	case live.CertificationState != EngineCertCertified || live.LifecycleState != EngineLifecycleCertified:
		return fmt.Sprintf("the engine run is not certified (lifecycle %s, certification %s)", live.LifecycleState, live.CertificationState)
	case live.ResultState != EngineResultPass && live.ResultState != EngineResultPassApprovedX:
		return "the engine run did not pass (" + live.ResultState + ")"
	case live.Version != stored.RunVersion:
		return fmt.Sprintf("the engine run changed since it was recorded (version %d, recorded %d); refresh the control", live.Version, stored.RunVersion)
	case live.RuleVersion != stored.RuleVersion || live.RuleDigest != stored.RuleDigest:
		return "the engine run's rule version differs from the one recorded"
	}
	if ok, why := populationsAsserted(livePops); !ok {
		return "the engine population is not asserted: " + why
	}
	recorded := map[string]EnginePopulation{}
	for _, p := range stored.Populations {
		recorded[strings.ToUpper(p.Side)] = p
	}
	for _, p := range livePops {
		r, ok := recorded[strings.ToUpper(p.Side)]
		if !ok || r.PopulationID != p.PopulationID || r.PopulationHash != p.PopulationHash || r.Watermark != p.Watermark || r.RowCount != p.RowCount {
			return "the engine's frozen population for side " + strings.ToUpper(p.Side) + " differs from the one recorded"
		}
	}
	if len(livePops) != len(stored.Populations) {
		return "the engine's frozen populations differ from the ones recorded"
	}
	return ""
}
