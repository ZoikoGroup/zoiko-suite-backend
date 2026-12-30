package handler

import (
	"context"
	"errors"
	"net/http"

	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/domain"
)

// Recognition of a re-spread schedule (tracker PC-06a, CTO directive ZS-FIN-CTO-003 Q13).
//
// Once an approved amendment preserved recognized periods, a period's amount is no longer total_amount / period_count: it is
// the approved amendment's remaining balance spread over its eligible periods (domain.SpreadBasis). A period it preserved is
// a replay and is answered with the amount recorded when it was recognized; a period that is neither (a closed period the
// re-spread skipped) is out of range.

// errPeriodNotEligible: the period is inside the schedule's horizon but carries nothing under its re-spread.
var errPeriodNotEligible = errors.New("period not eligible under the schedule's re-spread")

// recognitionAmount returns the amount to recognize for period and the number of recognition instances that complete the
// schedule. even is the pre-PC-06a even spread; recorded finds the amount of a period already recognized.
func (h *Handler) recognitionAmount(ctx context.Context, kind, scheduleID string, scheduleVersion, periodCount int, period string,
	even func() float64, recorded func() (float64, bool, error)) (float64, int, error) {
	basis, err := h.store.ScheduleSpreadBasis(ctx, kind, scheduleID, scheduleVersion)
	if err != nil {
		return 0, 0, err
	}
	if basis == nil {
		return even(), periodCount, nil
	}
	state, cents := basis.PeriodState(period)
	switch state {
	case domain.SpreadPeriodEligible:
		return float64(cents) / 100, basis.PeriodsToComplete(), nil
	case domain.SpreadPeriodRecognizedBefore:
		amount, found, err := recorded()
		if err != nil {
			return 0, 0, err
		}
		if !found {
			return 0, 0, errors.New("a period the re-spread preserved has no recognition instance")
		}
		return amount, basis.PeriodsToComplete(), nil
	}
	return 0, 0, errPeriodNotEligible
}

// writeRecognitionAmountErr answers a recognitionAmount failure; outOfRange is the kind's period_out_of_range message.
func (h *Handler) writeRecognitionAmountErr(w http.ResponseWriter, err error, outOfRange string) {
	if errors.Is(err, errPeriodNotEligible) {
		writeError(w, http.StatusUnprocessableEntity, "period_out_of_range", outOfRange)
		return
	}
	h.log.Error("recognition amount could not be determined", zap.Error(err))
	writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
}

func (h *Handler) recordedAccrualAmount(ctx context.Context, scheduleID, period string) func() (float64, bool, error) {
	return func() (float64, bool, error) {
		list, err := h.store.ListRecognitionInstances(ctx, scheduleID)
		if err != nil {
			return 0, false, err
		}
		for _, i := range list {
			if i.FiscalPeriod == period {
				return i.RecognizedAmount, true, nil
			}
		}
		return 0, false, nil
	}
}

func (h *Handler) recordedPrepaymentAmount(ctx context.Context, scheduleID, period string) func() (float64, bool, error) {
	return func() (float64, bool, error) {
		list, err := h.store.ListPrepaymentRecognitions(ctx, scheduleID)
		if err != nil {
			return 0, false, err
		}
		for _, i := range list {
			if i.FiscalPeriod == period {
				return i.RecognizedAmount, true, nil
			}
		}
		return 0, false, nil
	}
}
