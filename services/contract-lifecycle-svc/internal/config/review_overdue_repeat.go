package config

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// Q7: repeat the containment review-overdue alert.
//
// CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL (a Go duration, for example 24h) makes the review-overdue alert repeat, once per
// elapsed interval, while a switch stays ENGAGED past its review deadline. UNSET (the only default) keeps the original
// behaviour: one announcement per switch. The alert never releases, restores or changes a switch. A value that is set but is
// not a duration from 1h to 30 days refuses startup; there is no fallback.
const (
	MinReviewOverdueRepeat = time.Hour
	MaxReviewOverdueRepeat = 30 * 24 * time.Hour
)

// ReviewOverdueRepeatFromEnv returns the interval, or zero when the variable is unset.
func ReviewOverdueRepeatFromEnv(getenv func(string) string) (time.Duration, error) {
	raw := strings.TrimSpace(getenv("CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL"))
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < MinReviewOverdueRepeat || d > MaxReviewOverdueRepeat {
		return 0, fmt.Errorf("CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL must be a duration from %s to %s (for example 24h), got %q", MinReviewOverdueRepeat, MaxReviewOverdueRepeat, raw)
	}
	return d, nil
}

func loadReviewOverdueRepeat() (time.Duration, error) { return ReviewOverdueRepeatFromEnv(os.Getenv) }
