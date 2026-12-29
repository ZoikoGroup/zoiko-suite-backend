package handler

// The certified bank and rail calendar at approval and release (tracker TR-15b4b; CTO directive ZS-FIN-CTO-003 Q4;
// SPEC_DEVIATIONS B54). banking-connector-svc decides (its B19); treasury asks about the paying bank, the transfer's
// currency and its value date, and binds the profile the answer came from.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"zoiko.io/treasury-svc/internal/domain"
)

// RailCalendar is banking-connector-svc's execution-date eligibility check (clients.RailCalendarHTTPClient).
type RailCalendar interface {
	RailEligibility(ctx context.Context, tenantID, correlationID, bankIdentifier, currencyCode, executionDate string) (*domain.RailEligibility, error)
}

// WithRailCalendar sets the calendar approvals are checked against. Without one nothing is approved (Q4: "allow drafts
// only"); the dispatch policy takes its own (NewTypeRegisterDispatchPolicy).
func (h *Handler) WithRailCalendar(c RailCalendar) *Handler {
	h.rails = c
	return h
}

// checkRailCalendar asks whether the transfer may execute on its value date through its paying account's bank: for an
// approval (dueNow=false) the date must be eligible and its value date guaranteed; for a release (dueNow=true) it must
// also be today in the rail's time zone. now is the instant the decision is made at (TR-15b4c: the rail's today in the
// answer must be today somewhere at now). It returns the certified profile the answer came from.
func checkRailCalendar(ctx context.Context, rails RailCalendar, t *domain.TreasuryTransfer, source *domain.BankAccount, correlationID string, dueNow bool, now time.Time) (domain.RailCalendarEvidence, error) {
	if rails == nil {
		return domain.RailCalendarEvidence{}, domain.ErrDispatchCutoffUnverified
	}
	if t.ValueDate == "" {
		return domain.RailCalendarEvidence{}, fmt.Errorf("%w: the transfer has no value date to check", domain.ErrDispatchCutoffUnverified)
	}
	bank := ""
	if source != nil {
		bank = strings.TrimSpace(source.BankIdentifier)
	}
	if bank == "" {
		return domain.RailCalendarEvidence{}, fmt.Errorf("%w: the paying account has no bank identifier to find its calendar by", domain.ErrDispatchCutoffUnverified)
	}
	d, err := rails.RailEligibility(ctx, t.TenantID, correlationID, bank, t.CurrencyCode, t.ValueDate)
	if err != nil {
		if errors.Is(err, domain.ErrRailCalendarUnavailable) {
			return domain.RailCalendarEvidence{}, err
		}
		return domain.RailCalendarEvidence{}, fmt.Errorf("%w: %v", domain.ErrRailCalendarUnavailable, err)
	}
	return domain.CheckRailEligibility(d, bank, t.CurrencyCode, t.ValueDate, dueNow, now)
}

// railEvidenceOrNil is the evidence for a read model: nil when none was recorded.
func railEvidenceOrNil(e domain.RailCalendarEvidence) *domain.RailCalendarEvidence {
	if !e.Bound() {
		return nil
	}
	return &e
}
