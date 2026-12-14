package workforcehandoff

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Fixed outcome vocabulary for workforce_handoff_messages_total. Labels never
// carry a handoff id, worker or entity: those are unbounded and identify people.
const (
	OutcomeAccepted    = "accepted"     // Payroll can pay the worker; answer recorded
	OutcomeRejected    = "rejected"     // the worker check refused; answer recorded
	OutcomeStale       = "stale"        // the handoff moved on; message skipped
	OutcomeRefused     = "refused"      // the register refused the answer; skipped
	OutcomeRetryCheck  = "retry_check"  // the worker check was unavailable; waiting
	OutcomeRetryAnswer = "retry_answer" // the answer could not be recorded; waiting
	OutcomeSkipped     = "skipped"      // not for Payroll, unreadable or incomplete
)

// StuckAfter is how long one message may be retried before it is logged at
// error level and counted as needing attention.
const StuckAfter = 5 * time.Minute

// Metrics makes the consumer observable. A nil *Metrics is valid and records
// nothing, so tests and a disabled consumer need no registry.
type Metrics struct {
	messages     *prometheus.CounterVec
	stuck        prometheus.Gauge
	stuckSeconds prometheus.Gauge
}

// NewMetrics registers the consumer's metrics on reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		messages: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "workforce_handoff_messages_total",
			Help: "Workforce handoff requests handled by payroll-run-svc, by outcome.",
		}, []string{"outcome"}),
		stuck: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "workforce_handoff_stuck",
			Help: "1 while the consumer is retrying one handoff request that has not been answered, else 0.",
		}),
		stuckSeconds: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "workforce_handoff_stuck_seconds",
			Help: "How long the current handoff request has been retried; 0 when none is.",
		}),
	}
	if reg != nil {
		reg.MustRegister(m.messages, m.stuck, m.stuckSeconds)
	}
	// Every outcome exists from the start, so "none yet" reads as 0, not absent.
	for _, o := range []string{OutcomeAccepted, OutcomeRejected, OutcomeStale, OutcomeRefused,
		OutcomeRetryCheck, OutcomeRetryAnswer, OutcomeSkipped} {
		m.messages.WithLabelValues(o)
	}
	return m
}

func (m *Metrics) count(outcome string) {
	if m != nil {
		m.messages.WithLabelValues(outcome).Inc()
	}
}

// setStuck records the current retry streak; a zero since clears it.
func (m *Metrics) setStuck(since time.Time, now time.Time) {
	if m == nil {
		return
	}
	if since.IsZero() {
		m.stuck.Set(0)
		m.stuckSeconds.Set(0)
		return
	}
	m.stuck.Set(1)
	m.stuckSeconds.Set(now.Sub(since).Seconds())
}
