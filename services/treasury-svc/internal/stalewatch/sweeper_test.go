package stalewatch_test

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/stalewatch"
)

func value(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

type stubStore struct {
	passes []domain.StaleSweepResult
	errAt  int // the pass (1-based) that fails; 0 for none
	calls  int
}

func (s *stubStore) SweepCashPositionStaleTimers(_ context.Context, limit int) (domain.StaleSweepResult, error) {
	s.calls++
	if limit != 200 {
		return domain.StaleSweepResult{}, errors.New("unexpected batch size")
	}
	var res domain.StaleSweepResult
	if s.calls <= len(s.passes) {
		res = s.passes[s.calls-1]
	}
	if s.calls == s.errAt {
		return res, errors.New("database unavailable")
	}
	return res, nil
}

// A full batch runs again at once; a short one ends the sweep. Totals and counters add up every pass.
func TestTR04_SweepOnceDrainsFullBatches(t *testing.T) {
	st := &stubStore{passes: []domain.StaleSweepResult{{Fired: 150, Cancelled: 50}, {Rearmed: 200}, {Fired: 3, Rearmed: 1}}}
	m := stalewatch.NewMetrics(prometheus.NewRegistry())
	got := stalewatch.New(st, m, zap.NewNop()).SweepOnce(context.Background())
	if st.calls != 3 || got.Fired != 153 || got.Cancelled != 50 || got.Rearmed != 201 {
		t.Fatalf("calls %d totals %+v", st.calls, got)
	}
	if value(t, m.Fired) != 153 || value(t, m.Cancelled) != 50 || value(t, m.Rearmed) != 201 || value(t, m.Failures) != 0 {
		t.Fatal("counters do not match the totals")
	}
}

// A failing pass stops the sweep, counts the work done before it and one failure; the next tick tries again.
func TestTR04_SweepOnceStopsOnAFailure(t *testing.T) {
	st := &stubStore{passes: []domain.StaleSweepResult{{Fired: 200}, {Fired: 7}}, errAt: 2}
	m := stalewatch.NewMetrics(prometheus.NewRegistry())
	sw := stalewatch.New(st, m, zap.NewNop())
	if got := sw.SweepOnce(context.Background()); got.Fired != 207 || st.calls != 2 {
		t.Fatalf("calls %d totals %+v", st.calls, got)
	}
	if value(t, m.Failures) != 1 || value(t, m.Fired) != 207 {
		t.Fatal("a failed pass must be counted, with the work it did")
	}
	st.errAt = 0
	if got := sw.SweepOnce(context.Background()); st.calls != 3 || got.Fired != 0 {
		t.Fatalf("next tick: calls %d %+v", st.calls, got)
	}
}

// Nil metrics are allowed (tests, tools).
func TestTR04_SweepWithoutMetrics(t *testing.T) {
	st := &stubStore{passes: []domain.StaleSweepResult{{Fired: 1}}}
	if got := stalewatch.New(st, nil, zap.NewNop()).SweepOnce(context.Background()); got.Fired != 1 {
		t.Fatalf("%+v", got)
	}
}
