package handler

import (
	"context"
	"time"

	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/domain"
)

// Treasury transfer close gate (tracker TR-05c4; CTO directive ZS-FIN-CTO-002 T8 "Without approved in-transit policy,
// hold accounting exception and block affected close"; SPEC_DEVIATIONS B48). treasury-svc lists the settled cross-entity
// transfers that keep a legal entity's books from closing (treasury B49): a journal still held, legs settled on different
// bank value dates, or a posted journal whose credit Banking reversed. The close asks for them through the period's last
// day under the gate's mode for the entity (PC-05b's register, gate TREASURY_TRANSFER): ENFORCE blocks on any blocker and
// refuses the close when treasury cannot answer; OBSERVE records them; OFF does not ask.

// TreasuryCloseBlockerSource is treasury-svc's close-blocker query (clients.GetTreasuryCloseBlockers).
type TreasuryCloseBlockerSource interface {
	GetTreasuryCloseBlockers(ctx context.Context, tenantID, principalID, legalEntityID string, through time.Time) ([]domain.TreasuryCloseBlocker, error)
}

// treasuryGateSettings is the deployment's part of the treasury gate: where to ask, the mode of an entity with no recorded
// mode in ENV=local (localOn: ENFORCE, else OFF), and the deployment-wide raise to ENFORCE (ceiling).
type treasuryGateSettings struct {
	source           TreasuryCloseBlockerSource
	localOn, ceiling bool
}

// SetTreasuryTransferGate makes the close consult treasury's close blockers (tracker TR-05c4). The mode is read from
// close_gate_modes, default deny outside ENV=local; without SetCloseGateModes nothing marks the deployment as ENV=local,
// so an entity with no recorded mode is ENFORCE (fail closed, never silently unwired). Until this is called (tests of
// earlier behaviour) the gate does not exist: the close does not ask treasury and its evidence does not name the gate.
func (h *Handler) SetTreasuryTransferGate(source TreasuryCloseBlockerSource, localOn, ceiling bool) *Handler {
	h.treasuryGate = &treasuryGateSettings{source: source, localOn: localOn, ceiling: ceiling}
	return h
}

// treasuryGateModeFor resolves the treasury gate's mode for a legal entity, as gateModesFor does for the other gates.
// wired is false when the gate is not set up (SetTreasuryTransferGate not called).
func (h *Handler) treasuryGateModeFor(ctx context.Context, legalEntityID string) (d gateDecision, wired bool, err error) {
	if h.treasuryGate == nil {
		return gateDecision{}, false, nil
	}
	rows, err := h.store.ApprovedCloseGateModes(ctx, legalEntityID, domain.GateTreasuryTransfer)
	if err != nil {
		return gateDecision{}, true, err
	}
	localDefault := domain.GateModeOff
	if h.treasuryGate.localOn {
		localDefault = domain.GateModeEnforce
	}
	local := h.gateModes != nil && h.gateModes.local
	m, src := domain.EffectiveGateMode(rows, domain.GateModePolicy{Enforce: h.treasuryGate.ceiling, Local: local,
		LocalDefault: localDefault}, time.Now().UTC())
	return gateDecision{m, src}, true, nil
}

// treasuryTransferIssues asks treasury which transfers block the entity's close through the period's last day (UTC).
func (h *Handler) treasuryTransferIssues(ctx context.Context, tenantID, principalID string, fp *domain.FiscalPeriod) ([]string, error) {
	if h.treasuryGate.source == nil {
		return nil, domain.ErrTreasuryUnavailable
	}
	blockers, err := h.treasuryGate.source.GetTreasuryCloseBlockers(ctx, tenantID, principalID, fp.LegalEntityID, periodLastDay(fp))
	if err != nil {
		h.log.Error("failed to read treasury's close blockers", zap.Error(err))
		return nil, err
	}
	return domain.TreasuryCloseBlockerIssues(blockers), nil
}

// periodLastDay is the period's last calendar day in UTC.
func periodLastDay(fp *domain.FiscalPeriod) time.Time {
	end := fp.PeriodEnd.UTC()
	return time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, time.UTC)
}
