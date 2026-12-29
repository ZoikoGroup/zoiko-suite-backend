package store_test

import (
	"time"

	"github.com/google/uuid"

	"zoiko.io/financial-close-svc/internal/domain"
)

// pc06NewAmendment is a request to change a schedule's terms (tracker PC-06), as the handler builds it.
func pc06NewAmendment(kind, scheduleID string, total float64, periodCount int, by string) *domain.ScheduleAmendment {
	return &domain.ScheduleAmendment{
		AmendmentID: uuid.NewString(), ScheduleKind: kind, ScheduleID: scheduleID,
		TotalAmount: total, PeriodCount: periodCount, Reason: "estimate revised",
		ProposedByPrincipalID: by, ProposedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
}
