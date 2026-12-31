package containment

import (
	"testing"
	"time"
)

func TestParseOverdueRepeatInterval(t *testing.T) {
	for raw, want := range map[string]time.Duration{"": 0, "  ": 0, "1h": time.Hour, "24h": 24 * time.Hour, "720h": 30 * 24 * time.Hour, "90m": 90 * time.Minute} {
		if got, err := ParseOverdueRepeatInterval(raw); err != nil || got != want {
			t.Fatalf("%q: %v %v, want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{"59m", "1s", "0", "0s", "-2h", "721h", "31d", "abc", "24"} {
		if _, err := ParseOverdueRepeatInterval(raw); err == nil {
			t.Fatalf("%q was accepted: startup must refuse", raw)
		}
	}
}

func TestOverdueBucketAndKey(t *testing.T) {
	e := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h := time.Hour
	for _, c := range []struct {
		now   time.Time
		every time.Duration
		want  int64
	}{
		{e.Add(time.Minute), 0, 0}, {e.Add(99 * h), 0, 0}, // off: always the legacy bucket
		{e.Add(time.Minute), h, 0}, {e.Add(h), h, 1}, {e.Add(h + time.Minute), h, 1}, {e.Add(5*h + time.Second), h, 5},
		{e.Add(-time.Minute), h, 0},
	} {
		if got := overdueBucket(e, c.now, c.every); got != c.want {
			t.Fatalf("now=%v every=%v: bucket %d, want %d", c.now, c.every, got, c.want)
		}
	}
	if overdueDedupeKey("sw", 0) != "review-overdue:sw" || overdueDedupeKey("sw", 3) != "review-overdue:sw:3" {
		t.Fatal("dedupe keys")
	}
}
