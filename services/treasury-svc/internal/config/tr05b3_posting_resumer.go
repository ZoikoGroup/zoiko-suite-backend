package config

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// PostingResumerConfig is the posting resumer (tracker TR-05b3; SPEC_DEVIATIONS B51): it posts settled cross-entity
// transfers and retries return corrections pending on an outage, as treasury's workload, and alerts overdue transfers.
//
//   - TREASURY_POSTING_RESUMER: "on" (default) or "off". Off stops the automatic attempts only; the overdue alert keeps
//     running (an operator who stops the resumer still learns what is left). Parsed strictly: a typo must not read as
//     either. The resumer acts only for tenants on treasury's workload (TREASURY_WORKLOAD_IDENTITY); with that off it
//     attempts nothing anywhere.
//   - TREASURY_POSTING_RESUMER_INTERVAL: how often it looks for due work (default 30s; the bound on how late, after a
//     settlement or a leg's evidence, the journal is attempted).
//   - TREASURY_POSTING_OVERDUE_AFTER: how long after settlement a transfer not yet COMPLETED is alerted overdue
//     (default 24h; interim, decision user 2026-12-26, until Finance Controls sets it).
//   - TREASURY_POSTING_RETRY_BASE / TREASURY_POSTING_RETRY_MAX: an outage is retried after base, doubling up to max
//     (defaults 1m and 1h); work held on something a person or another service must fix is looked at again every max.
type PostingResumerConfig struct {
	Enabled      bool
	Interval     time.Duration
	OverdueAfter time.Duration
	RetryBase    time.Duration
	RetryMax     time.Duration
}

func loadPostingResumer(c *Config) error {
	raw := os.Getenv("TREASURY_POSTING_RESUMER")
	switch strings.TrimSpace(raw) {
	case "", "on":
		c.PostingResumer.Enabled = true
	case "off":
	default:
		return fmt.Errorf("TREASURY_POSTING_RESUMER must be \"on\" or \"off\", got %q", raw)
	}
	for _, d := range []struct {
		name string
		into *time.Duration
		def  time.Duration
	}{
		{"TREASURY_POSTING_RESUMER_INTERVAL", &c.PostingResumer.Interval, 30 * time.Second},
		{"TREASURY_POSTING_OVERDUE_AFTER", &c.PostingResumer.OverdueAfter, 24 * time.Hour},
		{"TREASURY_POSTING_RETRY_BASE", &c.PostingResumer.RetryBase, time.Minute},
		{"TREASURY_POSTING_RETRY_MAX", &c.PostingResumer.RetryMax, time.Hour},
	} {
		*d.into = d.def
		v := strings.TrimSpace(os.Getenv(d.name))
		if v == "" {
			continue
		}
		parsed, err := time.ParseDuration(v)
		if err != nil || parsed < time.Second {
			return fmt.Errorf("%s %q must be a duration of at least 1s, such as 30s or 24h", d.name, v)
		}
		*d.into = parsed
	}
	if c.PostingResumer.RetryMax < c.PostingResumer.RetryBase {
		return fmt.Errorf("TREASURY_POSTING_RETRY_MAX (%s) must not be shorter than TREASURY_POSTING_RETRY_BASE (%s)",
			c.PostingResumer.RetryMax, c.PostingResumer.RetryBase)
	}
	return nil
}
