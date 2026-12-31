// Package officersweep announces officer appointments whose scheduled end of term has passed, and, for an entity that
// has set a term-notice lead, those whose term is about to end. It records that it did and the event it raises is written
// to the transactional outbox in the same transaction as that record; it never changes an appointment's status.
package officersweep

import (
	"context"
	"time"

	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/events"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// EventType is the event published when an appointment's term has ended.
const EventType = "office_appointment.term_expired"

// EndingEventType is the event published when an appointment's scheduled end of term is within its entity's lead.
const EndingEventType = "office_appointment.term_ending"

// Store is what the sweep needs.
type Store interface {
	ListTermsDue(ctx context.Context, now time.Time, limit int) ([]store.TermDue, error)
	TermDueAppointment(ctx context.Context, d store.TermDue, now time.Time) (*domain.OfficerAppointment, error)
	RecordTermNotice(ctx context.Context, d store.TermDue, now time.Time) (bool, error)
	ListTermsEnding(ctx context.Context, now time.Time, limit int) ([]store.TermDue, error)
	TermEndingAppointment(ctx context.Context, d store.TermDue, now time.Time) (*domain.OfficerAppointment, int, error)
	RecordTermEndingNotice(ctx context.Context, d store.TermDue, now time.Time) (bool, error)
}

// Interval is how often the sweep runs. Dates are calendar days, so a coarse interval is enough.
const Interval = time.Hour

const batch = 200

type Sweeper struct {
	store    Store
	log      *zap.Logger
	interval time.Duration
	now      func() time.Time
}

func New(st Store, log *zap.Logger) *Sweeper {
	if log == nil {
		log = zap.NewNop()
	}
	return &Sweeper{store: st, log: log, interval: Interval, now: time.Now}
}

// Run sweeps until ctx is cancelled.
func (s *Sweeper) Run(ctx context.Context) {
	t := time.NewTicker(s.interval)
	defer t.Stop()
	for {
		s.SweepOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// SweepOnce announces every appointment whose term has ended or is about to end, and returns how many it announced.
func (s *Sweeper) SweepOnce(ctx context.Context) int {
	ctx = withRunID(ctx)
	return s.sweepEnded(ctx) + s.sweepEnding(ctx)
}

// sweepEnding announces appointments whose scheduled end is within their entity's lead, once per end date. The event
// is written to the outbox with the notice, in one transaction.
func (s *Sweeper) sweepEnding(ctx context.Context) int {
	total := 0
	for {
		due, err := s.store.ListTermsEnding(ctx, s.now(), batch)
		if err != nil {
			if ctx.Err() == nil {
				s.log.Error("officer term-ending sweep failed", zap.Error(err))
			}
			return total
		}
		n := 0
		for _, d := range due {
			a, lead, err := s.store.TermEndingAppointment(ctx, d, s.now())
			if err != nil {
				s.log.Error("officer term-ending sweep: load appointment", zap.String("appointment_id", d.AppointmentID), zap.Error(err))
				return total + n
			}
			if a == nil {
				continue
			}
			evCtx := store.WithDrafts(ctx, store.EventDraft{
				EventType: EndingEventType, AggregateType: "office_appointment", AggregateID: a.AppointmentID, LegalEntityID: a.LegalEntityID,
				ActorID: store.OfficerSweepActor, CorrelationID: runID(ctx), Payload: map[string]interface{}{"appointment": a, "term_end": a.TermEnd,
					"basis": "SCHEDULED_TERM_END", "lead_days": lead, "lead_source": "PROFILE"},
			})
			ok, err := s.store.RecordTermEndingNotice(evCtx, d, s.now())
			if err != nil {
				s.log.Error("officer term-ending sweep: record notice", zap.String("appointment_id", d.AppointmentID), zap.Error(err))
				return total + n
			}
			if ok {
				n++
			}
		}
		total += n
		if len(due) < batch || n == 0 {
			return total
		}
	}
}

// sweepEnded announces every appointment whose term has ended, a batch at a time, and returns how many it announced.
// The event is written to the outbox in the same transaction as the notice, so it is neither lost nor repeated. A
// failure stops this pass; the next one retries.
func (s *Sweeper) sweepEnded(ctx context.Context) int {
	total := 0
	for {
		due, err := s.store.ListTermsDue(ctx, s.now(), batch)
		if err != nil {
			if ctx.Err() == nil {
				s.log.Error("officer term sweep failed", zap.Error(err))
			}
			return total
		}
		n := 0
		for _, d := range due {
			a, err := s.store.TermDueAppointment(ctx, d, s.now())
			if err != nil {
				s.log.Error("officer term sweep: load appointment", zap.String("appointment_id", d.AppointmentID), zap.Error(err))
				return total + n
			}
			if a == nil {
				continue
			}
			evCtx := store.WithDrafts(ctx, store.EventDraft{
				EventType: EventType, AggregateType: "office_appointment", AggregateID: a.AppointmentID, LegalEntityID: a.LegalEntityID,
				ActorID: store.OfficerSweepActor, CorrelationID: runID(ctx), Payload: map[string]interface{}{"appointment": a, "term_end": a.TermEnd, "basis": "SCHEDULED_TERM_END"},
			})
			ok, err := s.store.RecordTermNotice(evCtx, d, s.now())
			if err != nil {
				s.log.Error("officer term sweep: record notice", zap.String("appointment_id", d.AppointmentID), zap.Error(err))
				return total + n
			}
			if ok {
				n++
			}
		}
		total += n
		if n > 0 {
			s.log.Info("officer term notices written", zap.Int("count", n))
		}
		if len(due) < batch || n == 0 {
			return total
		}
	}
}

type runKey struct{}

// withRunID gives one SweepOnce run its own system correlation id; every event of the run carries it.
func withRunID(ctx context.Context) context.Context {
	return context.WithValue(ctx, runKey{}, events.NewSystemRunID())
}

func runID(ctx context.Context) string {
	v, _ := ctx.Value(runKey{}).(string)
	return v
}
