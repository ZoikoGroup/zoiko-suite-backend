package containment

import (
	"testing"
	"time"
)

func TestOverdueBucket_AndDedupeKey(t *testing.T) {
	exp := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h := 24 * time.Hour
	for _, c := range []struct {
		now    time.Time
		bucket int64
	}{
		{exp.Add(-time.Minute), 0},
		{exp, 0},
		{exp.Add(time.Second), 0},
		{exp.Add(h - time.Second), 0},
		{exp.Add(h), 1},
		{exp.Add(3*h + time.Minute), 3},
	} {
		if got := OverdueBucket(c.now, exp, h); got != c.bucket {
			t.Fatalf("now=%s: bucket %d, want %d", c.now, got, c.bucket)
		}
	}
	if OverdueBucket(exp.Add(1000*h), exp, 0) != 0 {
		t.Fatal("no interval must always be bucket 0 (announce once)")
	}
	if overdueDedupeKey("sw1", 0) != "review-overdue:sw1" {
		t.Fatalf("bucket 0 must keep the legacy key, got %s", overdueDedupeKey("sw1", 0))
	}
	if overdueDedupeKey("sw1", 2) != "review-overdue:sw1:2" {
		t.Fatalf("bucketed key: %s", overdueDedupeKey("sw1", 2))
	}
}
