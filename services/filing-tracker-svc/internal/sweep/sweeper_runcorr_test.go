package sweep

import (
	"context"
	"strings"
	"testing"
	"time"

	"zoiko.io/filing-tracker-svc/internal/events"
)

type idStore struct{ ids []string }

func (s *idStore) SweepPermitDates(ctx context.Context, _ time.Time, _ int) (int, error) {
	_, id := events.EnsureRunCorrelation(ctx)
	s.ids = append(s.ids, id)
	return 0, nil
}

func TestSweepOnce_OneSystemRunIdPerRun(t *testing.T) {
	st := &idStore{}
	sw := New(st, nil)
	sw.SweepOnce(context.Background())
	sw.SweepOnce(context.Background())
	if len(st.ids) != 2 || st.ids[0] == st.ids[1] {
		t.Fatalf("ids %v: each run needs its own", st.ids)
	}
	for _, id := range st.ids {
		if !strings.HasPrefix(id, events.SystemRunPrefix) {
			t.Fatalf("%q is not marked system", id)
		}
	}
}
