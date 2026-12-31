package config

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// F6 review-due-soon alert for containment switches.
//
// CONTAINMENT_REVIEW_DUE_SOON_ENABLED (default false) turns the alert on. CONTAINMENT_REVIEW_DUE_SOON_WINDOW is how far
// before a switch's review deadline the alert fires.
//
// DefaultReviewDueSoonWindow is a PROPOSAL (24h), NOT an approved value: the legal owners have not set the lead time. It only
// applies once the alert is enabled and the window is unset; set the variable explicitly once the lead time is decided.
const DefaultReviewDueSoonWindow = 24 * time.Hour

// MaxReviewDueSoonWindow is the longest a switch can live (switches are engaged for at most 30 days), so a longer window
// would alert at engagement.
const MaxReviewDueSoonWindow = 30 * 24 * time.Hour

// ReviewDueSoon is the parsed alert setting.
type ReviewDueSoon struct {
	Enabled bool
	Window  time.Duration
	// WindowIsProposal is true when the window is the proposed default, not a value the operator set.
	WindowIsProposal bool
}

// ReviewDueSoonFromEnv reads the two variables. Anything other than true/false for the flag, or a window that is not a
// positive Go duration up to 30 days, refuses startup.
func ReviewDueSoonFromEnv(getenv func(string) string) (ReviewDueSoon, error) {
	enabled, err := parseBoolFlag("CONTAINMENT_REVIEW_DUE_SOON_ENABLED", getenv("CONTAINMENT_REVIEW_DUE_SOON_ENABLED"))
	if err != nil {
		return ReviewDueSoon{}, err
	}
	out := ReviewDueSoon{Enabled: enabled, Window: DefaultReviewDueSoonWindow, WindowIsProposal: true}
	raw := strings.TrimSpace(getenv("CONTAINMENT_REVIEW_DUE_SOON_WINDOW"))
	if raw == "" {
		return out, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 || d > MaxReviewDueSoonWindow {
		return ReviewDueSoon{}, fmt.Errorf("CONTAINMENT_REVIEW_DUE_SOON_WINDOW must be a positive duration of at most %s (for example 24h), got %q", MaxReviewDueSoonWindow, raw)
	}
	out.Window, out.WindowIsProposal = d, false
	return out, nil
}

func loadReviewDueSoon() (ReviewDueSoon, error) { return ReviewDueSoonFromEnv(os.Getenv) }
