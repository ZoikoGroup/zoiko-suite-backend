package config

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// L20 cap-table certification gate configuration (design section 3.8).
//
//	REQUIRE_CERTIFIED_CAP_TABLE         unset/blank = false (shadow: the gate is evaluated and recorded, never refuses). Only
//	                                    "true" or "false" (any case) are accepted; any other value fails startup.
//	CAP_TABLE_GATED_ACTION_TYPES        comma list of action types the gate applies to. Default is the OQ-3 recommendation:
//	                                    SHARE_ISSUANCE, SHARE_BUYBACK, DIVIDEND_DECLARATION. Unknown types fail startup.
//	CAP_TABLE_CERTIFICATION_MAX_AGE     a positive Go duration, or the word NONE for an explicit decision that there is no age
//	                                    limit (staleness by ledger fingerprint only); NONE is refused in the protected tier (Q14). No default: with the flag true it must be set
//	                                    (design OQ-8: the flag must not start without an explicit answer).
//	                                    Directive ZS-LEG-DEC-083 C8 (PROPOSED, unsigned): 24h between certification and reliance is
//	                                    the directive's CONSERVATIVE TARGET for high-risk actions, configurable shorter by approved
//	                                    policy. It is documentation only: there is deliberately NO code default and no legal
//	                                    freshness rule is asserted; the flag stays OFF until a signed policy and a tested
//	                                    configuration exist. As-of date stays separate from age.


// DefaultCapTableGatedActionTypes is the OQ-3 recommended set.
var DefaultCapTableGatedActionTypes = []string{"SHARE_ISSUANCE", "SHARE_BUYBACK", "DIVIDEND_DECLARATION"}

var knownActionTypes = map[string]bool{
	"MERGER": true, "ACQUISITION": true, "SHARE_ISSUANCE": true, "SHARE_BUYBACK": true,
	"RESTRUCTURE": true, "DIVIDEND_DECLARATION": true, "NAME_CHANGE": true,
}

// CapTableGate is the parsed gate configuration.
type CapTableGate struct {
	Require     bool
	ActionTypes []string
	// MaxAge is zero for "no limit". MaxAgeDecided is true only when the variable was set explicitly (a duration or NONE).
	MaxAge        time.Duration
	MaxAgeDecided bool
}

// ParseStrictBool accepts only "true" and "false" (any case, trimmed); blank is false.
func ParseStrictBool(name, raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return false, nil
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, fmt.Errorf("%s: must be true or false, got %q", name, raw)
}

// ParseCapTableGate reads the three variables through lookup (os.Getenv in production).
func ParseCapTableGate(lookup func(string) string) (CapTableGate, error) {
	var g CapTableGate
	var err error
	if g.Require, err = ParseStrictBool("REQUIRE_CERTIFIED_CAP_TABLE", lookup("REQUIRE_CERTIFIED_CAP_TABLE")); err != nil {
		return g, err
	}
	types := DefaultCapTableGatedActionTypes
	if raw := lookup("CAP_TABLE_GATED_ACTION_TYPES"); strings.TrimSpace(raw) != "" {
		parsed, err := ParseWorkloadAllowList(raw)
		if err != nil {
			return g, fmt.Errorf("CAP_TABLE_GATED_ACTION_TYPES: %w", err)
		}
		for _, t := range parsed {
			if !knownActionTypes[t] {
				return g, fmt.Errorf("CAP_TABLE_GATED_ACTION_TYPES: unknown action type %q", t)
			}
		}
		types = parsed
	}
	g.ActionTypes = append([]string(nil), types...)
	if raw := strings.TrimSpace(lookup("CAP_TABLE_CERTIFICATION_MAX_AGE")); raw != "" {
		if strings.EqualFold(raw, "NONE") {
			g.MaxAgeDecided = true
		} else {
			d, err := time.ParseDuration(raw)
			if err != nil || d <= 0 {
				return g, fmt.Errorf("CAP_TABLE_CERTIFICATION_MAX_AGE: must be a positive duration such as 720h, or NONE for no age limit, got %q", raw)
			}
			g.MaxAge, g.MaxAgeDecided = d, true
		}
	}
	if g.Require && !g.MaxAgeDecided {
		return g, fmt.Errorf("REQUIRE_CERTIFIED_CAP_TABLE=true needs an explicit CAP_TABLE_CERTIFICATION_MAX_AGE decision (a duration, or NONE for no age limit): the gate does not start on an unanswered question (design OQ-8)")
	}
	return g, nil
}

// MaxAgeUnlimited reports whether the gate was explicitly told there is no maximum certification age (NONE). A blank
// variable is not this: it is an unanswered question, and a zero or negative duration is already refused by the parser.
func (g CapTableGate) MaxAgeUnlimited() bool { return g.MaxAgeDecided && g.MaxAge == 0 }

// CheckTier refuses an unlimited certification age in a protected (staging or production) tier, naming the variable and the
// tier. Q14 (28 Dec 2026): NONE is accepted only in the developer tier; the parser stays tier-blind so it can be tested alone.
func (g CapTableGate) CheckTier(tier Tier) error {
	if g.MaxAgeUnlimited() && tier != TierDeveloper {
		return fmt.Errorf("CAP_TABLE_CERTIFICATION_MAX_AGE=NONE is refused in the %s tier: set a positive duration such as 24h; NONE (no maximum certification age) is accepted only in the %s tier", tier, TierDeveloper)
	}
	return nil
}

func loadCapTableGate() (CapTableGate, error) { return ParseCapTableGate(os.Getenv) }
