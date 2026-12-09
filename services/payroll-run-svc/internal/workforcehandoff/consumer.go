// Package workforcehandoff is Payroll's side of the HR to Payroll handoff
// (ZS-PP-HR-020-R V2.0 journey J06, AT-14; owner decision D01, 5 Dec 2026).
//
// workforce-console-svc publishes "workforce.handoff.requested" when HR hands a
// completed employment or leave change to Payroll. This consumer checks that
// Payroll can actually use the worker (the same WFP-01 worker-context check a
// payroll run makes) and ANSWERS the handoff: accepted, or rejected with a fixed
// reason code. The answer is the "authoritative acknowledgement" the spec waits
// for; HR's own completion is a separate fact and is never touched.
//
// It changes no payroll data and no HR record: acknowledging means "received,
// and this worker is payable here", nothing more. It is at-least-once: a message
// is committed only after its answer is recorded (or it is provably stale), so
// a crash or an unreachable dependency redelivers it, and the answer is
// idempotent on (handoff, attempt).
package workforcehandoff

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"go.uber.org/zap"

	"zoiko.io/payroll-run-svc/internal/domain"
	"zoiko.io/payroll-run-svc/internal/workerctx"
)

const (
	EventHandoffRequested = "workforce.handoff.requested"
	DestinationPayroll    = "PAYROLL"
	// AckRefValid is the fixed reference stored with an acceptance; it names the
	// check that passed and carries nothing about the worker.
	AckRefValid = "payroll-worker-context-valid"
)

// Workers is the worker-context check payroll already uses.
type Workers interface {
	Validate(ctx context.Context, caller workerctx.Caller, workerID, legalEntityID, asOf string) (domain.WorkerContext, error)
}

// Answer is what is sent back to workforce-console-svc.
type Answer struct {
	TenantID, LegalEntityID, HandoffID string
	ExpectedVersion                    int
	Accepted                           bool
	AckRef, ReasonCode                 string
	IdempotencyKey, CorrelationID      string
}

// Outcome of sending an answer, so the consumer knows whether to commit.
type Outcome int

const (
	// Recorded: the service stored the answer (or had already stored this one).
	Recorded Outcome = iota
	// Stale: the handoff has moved on (answered already, retried, or gone). The
	// message is obsolete and committing it is correct.
	Stale
	// Refused: the service will never accept this answer as sent (malformed). It
	// is logged loudly and skipped; the handoff stays PENDING, which is truthful.
	Refused
	// Retry: a dependency or a grant is missing; try again later.
	Retry
)

type Acker interface {
	Acknowledge(ctx context.Context, a Answer) (Outcome, error)
}

type event struct {
	EventType     string `json:"event_type"`
	TenantID      string `json:"tenant_id"`
	LegalEntityID string `json:"legal_entity_id"`
	CorrelationID string `json:"correlation_id"`
	Payload       struct {
		HandoffID        string    `json:"handoff_id"`
		EmployeeID       string    `json:"employee_id"`
		Destination      string    `json:"destination"`
		Attempt          int       `json:"attempt"`
		ResultingVersion int       `json:"resulting_version"`
		OccurredAt       time.Time `json:"occurred_at"`
	} `json:"payload"`
}

// Disposition tells the loop what to do with a message.
type Disposition int

const (
	Commit Disposition = iota // done, or not ours, or provably stale
	Again                     // do not commit; try the same message again
)

type Processor struct {
	Workers   Workers
	Acker     Acker
	Principal string
	Log       *zap.Logger
	// Metrics is optional; nil records nothing.
	Metrics *Metrics

	// current is the handoff id of the message being processed, for the stuck
	// report. Process runs on one goroutine, so it needs no lock.
	current string
}

var reasonPattern = regexp.MustCompile(`^[A-Z0-9_]{1,64}$`)

// reasonFrom turns the worker-context refusal into the fixed vocabulary the
// register accepts. The source text is never forwarded unless it already is a
// code: a free-text reason could carry a name or a finding.
func reasonFrom(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	if reasonPattern.MatchString(s) {
		return s
	}
	return domain.InReasonWorkerContext
}

// Process handles one message value. It returns Again only for conditions that
// can clear by themselves.
func (p *Processor) Process(ctx context.Context, value []byte) Disposition {
	var e event
	if err := json.Unmarshal(value, &e); err != nil {
		p.Log.Warn("handoff consumer: unreadable message skipped", zap.Error(err))
		p.Metrics.count(OutcomeSkipped)
		return Commit
	}
	if e.EventType != EventHandoffRequested || !strings.EqualFold(e.Payload.Destination, DestinationPayroll) {
		p.Metrics.count(OutcomeSkipped)
		return Commit // not for Payroll
	}
	h := e.Payload
	if e.TenantID == "" || e.LegalEntityID == "" || h.HandoffID == "" || h.EmployeeID == "" || h.ResultingVersion < 1 {
		p.Log.Error("handoff consumer: request is missing identifiers and cannot be answered; skipped",
			zap.String("handoff_id", h.HandoffID))
		p.Metrics.count(OutcomeSkipped)
		return Commit
	}
	p.current = h.HandoffID
	corr := e.CorrelationID
	if corr == "" {
		corr = h.HandoffID
	}
	asOf := h.OccurredAt.UTC().Format("2006-01-02")
	wc, err := p.Workers.Validate(ctx, workerctx.Caller{
		TenantID: e.TenantID, PrincipalID: p.Principal, LegalEntityID: e.LegalEntityID, CorrelationID: corr,
	}, h.EmployeeID, e.LegalEntityID, asOf)
	if err != nil {
		// "Cannot answer" is never "valid" and never "invalid": wait.
		p.Log.Warn("handoff consumer: worker context unavailable; will retry",
			zap.String("handoff_id", h.HandoffID), zap.Error(err))
		p.Metrics.count(OutcomeRetryCheck)
		return Again
	}
	ans := Answer{
		TenantID: e.TenantID, LegalEntityID: e.LegalEntityID, HandoffID: h.HandoffID,
		ExpectedVersion: h.ResultingVersion, CorrelationID: corr,
		// One answer per handoff attempt: a redelivery replays, a retry is a new command.
		IdempotencyKey: fmt.Sprintf("payroll-handoff-ack:%s:%d", h.HandoffID, h.Attempt),
	}
	if wc.Valid {
		ans.Accepted, ans.AckRef = true, AckRefValid
	} else {
		ans.ReasonCode = reasonFrom(wc.Reason)
	}
	out, err := p.Acker.Acknowledge(ctx, ans)
	switch out {
	case Recorded:
		p.Log.Info("handoff answered", zap.String("handoff_id", h.HandoffID),
			zap.Bool("accepted", ans.Accepted), zap.Int("attempt", h.Attempt))
		if ans.Accepted {
			p.Metrics.count(OutcomeAccepted)
		} else {
			p.Metrics.count(OutcomeRejected)
		}
		return Commit
	case Stale:
		p.Log.Info("handoff request is stale; skipped", zap.String("handoff_id", h.HandoffID))
		p.Metrics.count(OutcomeStale)
		return Commit
	case Refused:
		p.Log.Error("handoff consumer: the register refused the answer; skipped, handoff stays pending",
			zap.String("handoff_id", h.HandoffID), zap.Error(err))
		p.Metrics.count(OutcomeRefused)
		return Commit
	default:
		p.Log.Warn("handoff consumer: could not record the answer; will retry",
			zap.String("handoff_id", h.HandoffID), zap.Error(err))
		p.Metrics.count(OutcomeRetryAnswer)
		return Again
	}
}

// Message is one record from the broker.
type Message struct {
	Value []byte
	Raw   any // the transport's own message, handed back to Commit
}

// Source is the broker side, behind an interface so the loop is testable.
type Source interface {
	Fetch(ctx context.Context) (Message, error)
	Commit(ctx context.Context, m Message) error
	Close() error
}

// Run consumes until ctx ends. A message that cannot be answered yet blocks its
// partition and is retried with a growing delay: handoffs are answered in order,
// and none is dropped.
func Run(ctx context.Context, src Source, p *Processor, minBackoff, maxBackoff time.Duration) {
	defer src.Close()
	if minBackoff <= 0 {
		minBackoff = 2 * time.Second
	}
	if maxBackoff < minBackoff {
		maxBackoff = 60 * time.Second
	}
	p.Log.Info("workforce handoff consumer started")
	for ctx.Err() == nil {
		m, err := src.Fetch(ctx)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			p.Log.Warn("handoff consumer: fetch failed", zap.Error(err))
			sleep(ctx, minBackoff)
			continue
		}
		delay := minBackoff
		var stuckSince time.Time
		for p.Process(ctx, m.Value) == Again {
			now := time.Now()
			if stuckSince.IsZero() {
				stuckSince = now
			}
			p.Metrics.setStuck(stuckSince, now)
			if now.Sub(stuckSince) >= StuckAfter {
				// One line per retry at the longest delay: enough to alert on, not a flood.
				p.Log.Error("handoff consumer: a handoff request has been stuck and needs attention; it blocks the ones behind it",
					zap.String("handoff_id", p.current), zap.Duration("stuck_for", now.Sub(stuckSince)))
			}
			if !sleep(ctx, delay) {
				p.Log.Info("workforce handoff consumer stopped")
				return
			}
			if delay *= 2; delay > maxBackoff {
				delay = maxBackoff
			}
		}
		p.Metrics.setStuck(time.Time{}, time.Time{})
		if err := src.Commit(ctx, m); err != nil && ctx.Err() == nil {
			// An uncommitted message is redelivered; the answer is idempotent.
			p.Log.Warn("handoff consumer: commit failed; the message will be redelivered", zap.Error(err))
		}
	}
	p.Log.Info("workforce handoff consumer stopped")
}

// sleep waits for d or the context; false means the context ended.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
