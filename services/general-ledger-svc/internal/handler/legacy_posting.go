package handler

import (
	"net/http"
	"regexp"
	"strings"
)

// The legacy posting path (/v1/postings: events, journals, reversals) and the accounting kernel
// (/v1/accounting-events, /v1/accounting-postings) both post into the ledger. Their accounting guarantees are held
// where they converge, so they cannot drift: every ledger write goes through appendLedgerEntries inside a transaction
// that takes the period fence (assertPeriodOpen), the ledger refuses an unbalanced or one-sided journal at commit
// (migration 000038), and amounts are checked against the currency's minor units on both. What remains is to move the
// callers (tools/gak-rollout, one domain at a time). These routes say so on every response and are counted per caller
// so the migration can be driven to the last one; no sunset date is set here (that is the owning teams' commitment).

// LegacyPostingObserver counts a request to a legacy posting route by route and caller source channel.
type LegacyPostingObserver func(route, sourceChannel string)

// WithLegacyPostingObserver wires the counter (telemetry.LegacyPostings in cmd/server).
func (h *Handler) WithLegacyPostingObserver(o LegacyPostingObserver) *Handler {
	h.legacyPostings = o
	return h
}

var sourceChannelRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,47}$`)

// legacyPosting marks a legacy posting route deprecated (RFC 9745 Deprecation, RFC 8288 successor link) and counts
// the call. The source channel label is the caller's X-Source-Channel when it is a plain service-like name, else
// "other", so the label stays bounded.
func (h *Handler) legacyPosting(route string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Deprecation", "true")
			w.Header().Add("Link", `</v1/accounting-events>; rel="successor-version"`)
			if h.legacyPostings != nil {
				ch := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Source-Channel")))
				switch {
				case ch == "":
					ch = "unknown"
				case !sourceChannelRE.MatchString(ch):
					ch = "other"
				}
				h.legacyPostings(route, ch)
			}
			next.ServeHTTP(w, r)
		})
	}
}
