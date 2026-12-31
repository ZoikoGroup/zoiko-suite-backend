package config

import (
	"testing"
	"time"
)

func TestReviewOverdueRepeat_UnsetIsOnce(t *testing.T) {
	for _, v := range []string{"", "  "} {
		d, err := ReviewOverdueRepeatFromEnv(env(map[string]string{"CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL": v}))
		if err != nil || d != 0 {
			t.Fatalf("%q: %v %v", v, d, err)
		}
	}
}

func TestReviewOverdueRepeat_BoundsAndRefusals(t *testing.T) {
	for raw, want := range map[string]time.Duration{"1h": time.Hour, "24h": 24 * time.Hour, "720h": 720 * time.Hour} {
		d, err := ReviewOverdueRepeatFromEnv(env(map[string]string{"CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL": raw}))
		if err != nil || d != want {
			t.Fatalf("%s: %v %v", raw, d, err)
		}
	}
	for _, bad := range []string{"59m", "0s", "-24h", "721h", "soon", "24", "1d"} {
		if _, err := ReviewOverdueRepeatFromEnv(env(map[string]string{"CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL": bad})); err == nil {
			t.Fatalf("%q must refuse startup", bad)
		}
	}
}
