package domain

import (
	"fmt"
	"time"
)

// Close gate modes by tenant, legal entity, book and gate (tracker PC-05b; CTO directive ZS-FIN-CTO-002 D4 option B;
// migration 000039; SPEC_DEVIATIONS B47).
//
// D4: "tenant/entity/book scoped versioned control mode OFF / OBSERVE / ENFORCE ... OFF/OBSERVE are non-production or
// provisional diagnostic only for affected mandatory close; enforce before production hard close. Default deny on missing
// mode/invalid policy or inaccessible gate. Never use deployment-wide toggle to weaken an already enforced entity."

// Gates a mode can be set for.
const (
	// GateFinancialControl is financial-control-svc's close gate (ZS-CONTROL-001 §22), formerly FINCTRL_CLOSE_GATE_MODE.
	GateFinancialControl = "FINANCIAL_CONTROL"
	// GateSubledgerControl is ACC-06's required subledger controls, including PC-05a's engine reliance check, formerly
	// SUBLEDGER_CONTROL_GATE_MODE.
	GateSubledgerControl = "SUBLEDGER_CONTROL"
)

// GateTreasuryTransfer is treasury-svc's close blockers: settled cross-entity transfers whose journal is held, whose legs
// settled on different bank value dates, or whose credit Banking reversed (tracker TR-05c4; ZS-FIN-CTO-002 T8 "block
// affected close"; SPEC_DEVIATIONS B48).
const GateTreasuryTransfer = "TREASURY_TRANSFER"

// Modes, weakest first.
const (
	GateModeOff     = "OFF"
	GateModeObserve = "OBSERVE"
	GateModeEnforce = "ENFORCE"
)

// GateModeSetting is one close_gate_modes row: a requested mode for a scope, and its decision.
type GateModeSetting struct {
	ModeID                 string     `json:"mode_id"`
	TenantID               string     `json:"tenant_id"`
	LegalEntityID          string     `json:"legal_entity_id"`
	BookID                 string     `json:"book_id"`
	Gate                   string     `json:"gate"`
	Mode                   string     `json:"mode"`
	Version                int        `json:"version"`
	Status                 string     `json:"status"`
	Reason                 string     `json:"reason"`
	ProvisionalUntil       *time.Time `json:"provisional_until,omitempty"`
	ChangeControlRef       *string    `json:"change_control_ref,omitempty"`
	RequestedByPrincipalID string     `json:"requested_by_principal_id"`
	RequestedAt            time.Time  `json:"requested_at"`
	DecidedByPrincipalID   *string    `json:"decided_by_principal_id,omitempty"`
	DecidedAt              *time.Time `json:"decided_at,omitempty"`
	DecisionReason         *string    `json:"decision_reason,omitempty"`
}

// RequestGateModeRequest is the body of POST /v1/close/gate-modes.
type RequestGateModeRequest struct {
	LegalEntityID    string     `json:"legal_entity_id"`
	BookID           string     `json:"book_id"`
	Gate             string     `json:"gate"`
	Mode             string     `json:"mode"`
	Reason           string     `json:"reason"`
	ProvisionalUntil *time.Time `json:"provisional_until,omitempty"`
	ChangeControlRef string     `json:"change_control_ref,omitempty"`
}

// ValidGate and ValidGateMode check caller input.
func ValidGate(g string) bool {
	return g == GateFinancialControl || g == GateSubledgerControl || g == GateTreasuryTransfer
}

func ValidGateMode(m string) bool {
	return m == GateModeOff || m == GateModeObserve || m == GateModeEnforce
}

// GateModeStrength orders the modes: OFF 0, OBSERVE 1, ENFORCE 2. An unknown mode is ENFORCE (fail closed).
func GateModeStrength(m string) int {
	switch m {
	case GateModeOff:
		return 0
	case GateModeObserve:
		return 1
	}
	return 2
}

const (
	ErrGateModeInvalid              = errorString("gate must be FINANCIAL_CONTROL, SUBLEDGER_CONTROL or TREASURY_TRANSFER and mode OFF, OBSERVE or ENFORCE")
	ErrGateModeNotFound             = errorString("close gate mode not found")
	ErrGateModeNotPending           = errorString("the close gate mode request is already decided")
	ErrGateModePending              = errorString("another close gate mode request for this scope awaits a decision")
	ErrGateModeStale                = errorString("another mode was approved for this scope after this request; reject it and request again")
	ErrGateModeNeedsChangeControl   = errorString("weakening an enforced close gate (or setting OFF/OBSERVE where none is recorded, which is ENFORCE) needs change_control_ref: formal change control, never an emergency bypass")
	ErrGateModeProvisionalNeeded    = errorString("outside ENV=local an OFF or OBSERVE close gate must be provisional: set provisional_until in the future")
	ErrGateModeProvisionalOnEnforce = errorString("provisional_until applies only to OFF or OBSERVE; ENFORCE does not expire")
)

// GateModePolicy is what the deployment still decides about one gate.
//   - Enforce: the deployment-wide setting was set to enforce by name (or to an unreadable value, read as enforce). It
//     raises every scope to ENFORCE and never lowers one.
//   - Local: ENV=local, the only non-production environment (the same rule as BANK_RECON_GATE_MODE).
//   - LocalDefault: in ENV=local, the mode of an entity with no entity-wide row (the deployment-wide setting as before),
//     so a developer machine runs without seeded rows. Outside ENV=local such an entity is ENFORCE.
type GateModePolicy struct {
	Enforce      bool
	Local        bool
	LocalDefault string
}

// EffectiveGateMode resolves the mode a close of a legal entity applies to one gate. rows are the latest approved mode of
// each book of the entity for that gate ("" is the entity-wide row). The strictest applies:
//   - no entity-wide row is ENFORCE outside ENV=local (default deny), and the deployment setting in ENV=local;
//   - an OFF or OBSERVE row outside ENV=local counts only while provisional_until is in the future, then ENFORCE;
//   - a book row stricter than the entity-wide row makes the entity's close that strict;
//   - an unknown mode is ENFORCE;
//   - an enforce deployment setting raises the result to ENFORCE.
//
// source names what decided, for the close's evidence.
func EffectiveGateMode(rows []GateModeSetting, p GateModePolicy, now time.Time) (mode, source string) {
	strictest := -1
	consider := func(m, src string) {
		if s := GateModeStrength(m); s > strictest {
			strictest, mode, source = s, m, src
		}
	}
	entityWide := false
	for _, r := range rows {
		m, src := r.Mode, fmt.Sprintf("mode %s v%d", r.ModeID, r.Version)
		if !ValidGateMode(m) {
			m = GateModeEnforce
		}
		if m != GateModeEnforce && !p.Local && (r.ProvisionalUntil == nil || !now.Before(*r.ProvisionalUntil)) {
			m, src = GateModeEnforce, src+" (provisional period over)"
		}
		if r.BookID == "" {
			entityWide = true
		}
		consider(m, src)
	}
	if !entityWide {
		if p.Local {
			d := p.LocalDefault
			if !ValidGateMode(d) {
				d = GateModeEnforce
			}
			consider(d, "deployment_setting")
		} else {
			consider(GateModeEnforce, "default_deny")
		}
	}
	if p.Enforce && mode != GateModeEnforce {
		mode, source = GateModeEnforce, "deployment_setting"
	}
	return mode, source
}
