// Package officersweep announces officer appointments whose scheduled end of term has passed, and, for an entity that
// has set a term-notice lead, those whose term is about to end. It publishes an event and records that it did; it never
// changes an appointment's status.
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
	store     Store
	publisher events.Publisher
	log       *zap.Logger
	interval  time.Duration
	now       func() time.Time
}

func New(st Store, pub events.Publisher, log *zap.Logger) *Sweeper {
	if log == nil {
		log = zap.NewNop()
	}
	return &Sweeper{store: st, publisher: pub, log: log, interval: Interval, now: time.Now}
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
	return s.sweepEnded(ctx) + s.sweepEnding(ctx)
}

// sweepEnding announces appointments whose scheduled end is within their entity's lead, once per end date. The event
// is published before the notice is recorded, for the same reason as sweepEnded.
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
			if err := s.publisher.Publish(ctx, events.PublishParams{
				EventType: EndingEventType, ActionID: a.AppointmentID, TenantID: a.TenantID, LegalEntityID: a.LegalEntityID,
				ActorID: store.OfficerSweepActor, Payload: map[string]interface{}{"appointment": a, "term_end": a.TermEnd,
					"basis": "SCHEDULED_TERM_END", "lead_days": lead, "lead_source": "PROFILE"},
			}); err != nil {
				s.log.Error("officer term-ending sweep: publish", zap.String("appointment_id", d.AppointmentID), zap.Error(err))
				return total + n
			}
			ok, err := s.store.RecordTermEndingNotice(ctx, d, s.now())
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
// The event is published before the notice is recorded: a failure in between repeats the event on the next pass
// instead of losing it. A failure stops this pass; the next one retries.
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
			if err := s.publisher.Publish(ctx, events.PublishParams{
				EventType: EventType, ActionID: a.AppointmentID, TenantID: a.TenantID, LegalEntityID: a.LegalEntityID,
				ActorID: store.OfficerSweepActor, Payload: map[string]interface{}{"appointment": a, "term_end": a.TermEnd, "basis": "SCHEDULED_TERM_END"},
			}); err != nil {
				s.log.Error("officer term sweep: publish", zap.String("appointment_id", d.AppointmentID), zap.Error(err))
				return total + n
			}
			ok, err := s.store.RecordTermNotice(ctx, d, s.now())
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
