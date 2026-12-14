package workforcehandoff

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"zoiko.io/payroll-run-svc/internal/domain"
	"zoiko.io/payroll-run-svc/internal/workerctx"
)

// value reads one sample from reg: the counter for an outcome, or a gauge.
func value(t *testing.T, reg *prometheus.Registry, name, outcome string) float64 {
	t.Helper()
	fams, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fams {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			if outcome == "" {
				return m.GetGauge().GetValue()
			}
			for _, l := range m.GetLabel() {
				if l.GetName() == "outcome" && l.GetValue() == outcome {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	t.Fatalf("metric %s{%s} not found", name, outcome)
	return 0
}

func withMetrics(p *Processor) (*Processor, *prometheus.Registry) {
	reg := prometheus.NewRegistry()
	p.Metrics = NewMetrics(reg)
	return p, reg
}

func TestEveryOutcomeIsCountedAndStartsAtZero(t *testing.T) {
	_, reg := withMetrics(&Processor{})
	for _, o := range []string{OutcomeAccepted, OutcomeRejected, OutcomeStale, OutcomeRefused,
		OutcomeRetryCheck, OutcomeRetryAnswer, OutcomeSkipped} {
		if v := value(t, reg, "workforce_handoff_messages_total", o); v != 0 {
			t.Fatalf("%s should exist and start at 0, got %v", o, v)
		}
	}
}

func TestProcessCountsEachOutcome(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		workers *fakeWorkers
		acker   *fakeAcker
		msg     []byte
		outcome string
	}{
		{"accepted", &fakeWorkers{wc: domain.WorkerContext{Valid: true}}, &fakeAcker{out: Recorded}, requested(1, 1), OutcomeAccepted},
		{"rejected", &fakeWorkers{wc: domain.WorkerContext{Valid: false, Reason: "WORKER_NOT_FOUND"}}, &fakeAcker{out: Recorded}, requested(1, 1), OutcomeRejected},
		{"stale", &fakeWorkers{wc: domain.WorkerContext{Valid: true}}, &fakeAcker{out: Stale}, requested(1, 1), OutcomeStale},
		{"refused", &fakeWorkers{wc: domain.WorkerContext{Valid: true}}, &fakeAcker{out: Refused}, requested(1, 1), OutcomeRefused},
		{"retry_answer", &fakeWorkers{wc: domain.WorkerContext{Valid: true}}, &fakeAcker{out: Retry}, requested(1, 1), OutcomeRetryAnswer},
		{"retry_check", &fakeWorkers{err: domain.ErrSourceUnavailable}, &fakeAcker{}, requested(1, 1), OutcomeRetryCheck},
		{"skipped_unreadable", &fakeWorkers{}, &fakeAcker{}, []byte("not json"), OutcomeSkipped},
		{"skipped_other_event", &fakeWorkers{}, &fakeAcker{}, []byte(`{"event_type":"workforce.action.registered"}`), OutcomeSkipped},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, reg := withMetrics(proc(tc.workers, tc.acker))
			p.Process(ctx, tc.msg)
			if got := value(t, reg, "workforce_handoff_messages_total", tc.outcome); got != 1 {
				t.Fatalf("%s should be counted once, got %v", tc.outcome, got)
			}
		})
	}
}

// gaugeWorkers reads the stuck gauge at the moment each check is made.
type gaugeWorkers struct {
	reg       *prometheus.Registry
	t         *testing.T
	failFirst int
	calls     int
	stuckSeen []float64
}

func (g *gaugeWorkers) Validate(context.Context, workerctx.Caller, string, string, string) (domain.WorkerContext, error) {
	g.calls++
	g.stuckSeen = append(g.stuckSeen, value(g.t, g.reg, "workforce_handoff_stuck", ""))
	if g.calls <= g.failFirst {
		return domain.WorkerContext{}, domain.ErrSourceUnavailable
	}
	return domain.WorkerContext{Valid: true}, nil
}

func TestStuckIsRaisedWhileRetryingAndClearedOnceAnswered(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	src := &fakeSource{msgs: [][]byte{requested(1, 1)}, cancel: cancel}
	p := &Processor{Acker: &fakeAcker{out: Recorded}, Principal: "p", Log: zap.NewNop()}
	p, reg := withMetrics(p)
	g := &gaugeWorkers{reg: reg, t: t, failFirst: 2}
	p.Workers = g
	Run(ctx, src, p, time.Millisecond, 2*time.Millisecond)

	// Check 1: nothing stuck yet. Checks 2 and 3 follow a failed attempt.
	if len(g.stuckSeen) != 3 || g.stuckSeen[0] != 0 || g.stuckSeen[1] != 1 || g.stuckSeen[2] != 1 {
		t.Fatalf("the gauge should read 0, then 1 while retrying: %v", g.stuckSeen)
	}
	if v := value(t, reg, "workforce_handoff_stuck", ""); v != 0 {
		t.Fatalf("answering the message must clear the stuck gauge, got %v", v)
	}
	if v := value(t, reg, "workforce_handoff_stuck_seconds", ""); v != 0 {
		t.Fatalf("stuck seconds must clear too, got %v", v)
	}
	if v := value(t, reg, "workforce_handoff_messages_total", OutcomeRetryCheck); v != 2 {
		t.Fatalf("two retries should be counted, got %v", v)
	}
	if v := value(t, reg, "workforce_handoff_messages_total", OutcomeAccepted); v != 1 {
		t.Fatalf("one acceptance should be counted, got %v", v)
	}
}

func TestNilMetricsIsHarmless(t *testing.T) {
	var m *Metrics
	m.count(OutcomeAccepted)
	m.setStuck(time.Now(), time.Now())
}
