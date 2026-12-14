// Package escalation raises a notice for leave requests that are still
// undecided shortly before they start (spec F07/F11; owner decisions of 7 Dec 2026:
// escalate 2 working days before the start, to one configured HR contact).
//
// "Undecided" is read from leave-absence-svc, the system of record, not from the
// register's action state. A request whose status cannot be read is skipped and
// looked at again on the next sweep: unknown is never escalated and never
// dismissed. One escalation per request: the notice's key is the action, so a
// repeated sweep adds nothing.
package escalation

import (
	"context"
	"time"

	"go.uber.org/zap"

	"zoiko.io/workforce-console-svc/internal/domain"
	"zoiko.io/workforce-console-svc/internal/leavesource"
)

type Store interface {
	EscalationCandidates(ctx context.Context, tenantID string, horizonDays, limit int) ([]domain.Action, error)
	EnqueueNotification(ctx context.Context, n domain.Notification) (bool, error)
}

type Leave interface {
	Status(ctx context.Context, tenantID, legalEntityID, requestID string) (string, error)
}

type Sweeper struct {
	Store       Store
	Leave       Leave
	TenantID    string
	Recipient   string // the configured HR contact (a principal id)
	WorkingDays int    // escalate when this many working days or fewer remain
	Log         *zap.Logger
	Now         func() time.Time
}

// Result says what one sweep did.
type Result struct {
	Considered, Escalated, Decided, Unreadable int
}

// maxCandidates bounds one sweep; the next one picks up the rest.
const maxCandidates = 200

// Sweep runs one pass.
func (s *Sweeper) Sweep(ctx context.Context) (Result, error) {
	var res Result
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	// A generous calendar bound; the working-day rule below is the exact one.
	cands, err := s.Store.EscalationCandidates(ctx, s.TenantID, s.WorkingDays*2+3, maxCandidates)
	if err != nil {
		return res, err
	}
	for _, a := range cands {
		if a.DueAt == nil || domain.WorkingDaysUntil(now, *a.DueAt, a.Timezone) > s.WorkingDays {
			continue
		}
		res.Considered++
		st, err := s.Leave.Status(ctx, a.TenantID, a.LegalEntityID, a.SourceRef)
		if err != nil {
			res.Unreadable++
			s.Log.Warn("leave status unreadable; not escalated this sweep",
				zap.String("action_id", a.ActionID), zap.Error(err))
			continue
		}
		if st != leavesource.StatusSubmitted {
			res.Decided++ // decided, cancelled or unknown to the leave service: nobody is waiting
			continue
		}
		added, err := s.Store.EnqueueNotification(ctx, domain.LeaveEscalationNotice(a, s.Recipient, *a.DueAt, s.WorkingDays))
		if err != nil {
			return res, err
		}
		if added {
			res.Escalated++
			s.Log.Info("leave request escalated", zap.String("action_id", a.ActionID))
		}
	}
	return res, nil
}

// Run sweeps every interval until ctx ends.
func (s *Sweeper) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 10 * time.Minute
	}
	s.Log.Info("leave escalation sweeper started", zap.Int("working_days", s.WorkingDays))
	for {
		if r, err := s.Sweep(ctx); err != nil && ctx.Err() == nil {
			s.Log.Error("leave escalation sweep failed", zap.Error(err))
		} else if r.Escalated > 0 || r.Unreadable > 0 {
			s.Log.Info("leave escalation sweep", zap.Int("escalated", r.Escalated), zap.Int("unreadable", r.Unreadable))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}
