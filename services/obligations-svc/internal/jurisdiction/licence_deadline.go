package jurisdiction

// Ports the LEG-12 licence deadline engine reads (CTO directive Q8): the certified rule resolution from jurisdiction-rules-svc
// and the REF-10 calendar version the rule names. The engine depends on these interfaces only.
//
// THE CONTRACT. The rule resolution is ONE call, POST /v1/obligation-rules:resolve (jurisdiction-rules-svc openapi.yaml,
// schemas RuleResolutionRequest / RuleResolution), answered with the PUBLISHED schema-v2 rule in force at as_of. This adapter
// maps that answer to domain.RuleResolution member for member and nothing else: it reads no optional guessed member, fills no
// default, and treats any member the service did not state as absent, which the engine then refuses to certify (NOT_CONFIGURED).
// The calendar is read separately (GET /v1/calendars/{code}/versions/{n}) and cross-checked against the digest the resolution
// pinned.
//
// ASSUMPTION (CTO directive Q8): the obligation_code sent is the applicability decision's source_rule_ref, exactly as recorded.
// The applicability decision and the rule pack are linked only by that string; this service does not translate or normalise it.
//
// Vocabulary: the rule service states units CALENDAR_DAY|BUSINESS_DAY|MONTH|YEAR, adjustments NONE|NEXT_BUSINESS_DAY|
// PREVIOUS_BUSINESS_DAY and anchor kind EXPIRY_DATE; this engine's are DAYS|WEEKS|MONTHS|YEARS, NONE|NEXT|PREVIOUS and
// PERMIT_EXPIRY. The adapter translates exactly the pairs that mean the same thing. Anything else (BUSINESS_DAY, INCLUSIVE,
// ROLL_TO_FIRST_OF_NEXT_MONTH, ISSUE_DATE, ...) is passed through verbatim so the engine refuses it by name.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"go.uber.org/zap"
	idenv "zoiko.io/identity-envelope"

	"zoiko.io/obligations-svc/internal/circuitbreaker"
	"zoiko.io/obligations-svc/internal/domain"
	svcenvelope "zoiko.io/obligations-svc/internal/envelope"
)

// RuleResolutionSchema is the response contract this adapter understands; any other value is refused (fail closed).
const RuleResolutionSchema = "obligation-rule-resolution/1"

// DeadlineRuleRequest asks which certified rule resolution governs a licence deadline. None of it is tenant-supplied:
// the jurisdiction comes from the LEG-10 permit, the rule code (source_rule_ref) from the applicability decision, and AsOf
// from the evaluation clock of this service.
type DeadlineRuleRequest struct {
	Jurisdiction   string
	ObligationCode string // the applicability decision's source_rule_ref, verbatim
	AsOf           time.Time
}

// DeadlineRuleResolver resolves the certified rule for a licence deadline.
type DeadlineRuleResolver interface {
	// ResolveDeadlineRule returns a resolution for any answered status (including NO_RULE, UNSUPPORTED_JURISDICTION and
	// NOT_CONFIGURED, which are not errors). It returns domain.ErrJurisdictionServiceUnavailable when the service cannot
	// answer, domain.ErrAuthorizationDenied when the caller may not ask, and domain.ErrRuleResolverNotConfigured when no
	// connection is configured.
	ResolveDeadlineRule(ctx context.Context, req DeadlineRuleRequest) (*domain.RuleResolution, error)
}

// CalendarSource reads a REF-10 calendar version.
type CalendarSource interface {
	// GetCalendarVersion returns domain.ErrCalendarNotFound, domain.ErrJurisdictionServiceUnavailable or
	// domain.ErrRuleResolverNotConfigured when it cannot answer.
	GetCalendarVersion(ctx context.Context, code string, version int) (*domain.CalendarVersion, error)
}

// UnconfiguredDeadlineRules is the connector when no URL is set: NOT_CONFIGURED.
type UnconfiguredDeadlineRules struct{}

// ResolveDeadlineRule always answers domain.ErrRuleResolverNotConfigured.
func (UnconfiguredDeadlineRules) ResolveDeadlineRule(context.Context, DeadlineRuleRequest) (*domain.RuleResolution, error) {
	return nil, domain.ErrRuleResolverNotConfigured
}

// GetCalendarVersion always answers domain.ErrRuleResolverNotConfigured.
func (UnconfiguredDeadlineRules) GetCalendarVersion(context.Context, string, int) (*domain.CalendarVersion, error) {
	return nil, domain.ErrRuleResolverNotConfigured
}

// HTTPDeadlineRules calls jurisdiction-rules-svc.
type HTTPDeadlineRules struct {
	baseURL string
	client  *http.Client
	log     *zap.Logger
	breaker *circuitbreaker.CircuitBreaker
}

// NewHTTPDeadlineRules binds the adapter to baseURL (no trailing slash). An empty baseURL yields UnconfiguredDeadlineRules.
func NewHTTPDeadlineRules(baseURL string, log *zap.Logger) interface {
	DeadlineRuleResolver
	CalendarSource
} {
	if baseURL == "" {
		return UnconfiguredDeadlineRules{}
	}
	return &HTTPDeadlineRules{baseURL: baseURL, log: log, client: &http.Client{Timeout: 5 * time.Second},
		breaker: circuitbreaker.NewCircuitBreaker("jurisdiction-rules-svc-deadline", circuitbreaker.DefaultConfig())}
}

// ruleResolveRequest and ruleResolveWire mirror jurisdiction-rules-svc's RuleResolutionRequest and RuleResolution schemas.
type ruleResolveRequest struct {
	Jurisdiction   string `json:"jurisdiction"`
	ObligationCode string `json:"obligation_code"`
	AsOf           string `json:"as_of"`
}

type ruleResolveWire struct {
	Schema         string   `json:"schema"`
	Status         string   `json:"status"`
	Reason         string   `json:"reason"`
	Detail         string   `json:"detail"`
	AsOf           string   `json:"as_of"`
	Jurisdiction   string   `json:"jurisdiction"`
	ObligationCode string   `json:"obligation_code"`
	MissingFields  []string `json:"missing_fields"`
	Rule           *struct {
		RuleID                   string `json:"rule_id"`
		RuleVersion              int    `json:"rule_version"`
		SchemaVersion            int    `json:"schema_version"`
		ContentHash              string `json:"content_hash"`
		Regime                   string `json:"regime"`
		AnchorKind               string `json:"anchor_kind"`
		AnchorLabel              string `json:"anchor_label"`
		AnchorPrecision          string `json:"anchor_precision"`
		Direction                string `json:"direction"`
		Magnitude                *int   `json:"magnitude"`
		Unit                     string `json:"unit"`
		Inclusion                string `json:"inclusion"`
		MonthEndBehaviour        string `json:"month_end_behaviour"`
		CalendarID               string `json:"calendar_id"`
		CalendarVersion          int    `json:"calendar_version"`
		CalendarDigest           string `json:"calendar_digest"`
		AdjustmentDirection      string `json:"adjustment_direction"`
		Timezone                 string `json:"timezone"`
		CutoffTime               string `json:"cutoff_time"`
		EffectiveFrom            string `json:"effective_from"`
		EffectiveTo              string `json:"effective_to"`
		SourceCitation           string `json:"source_citation"`
		Approver                 string `json:"approver"`
		ApprovedAt               string `json:"approved_at"`
		InterpretationApprover   string `json:"interpretation_approver"`
		InterpretationApprovedAt string `json:"interpretation_approved_at"`
	} `json:"rule"`
	Pack *struct {
		PackRef       string `json:"pack_ref"`
		Version       string `json:"version"`
		PackVersionID string `json:"pack_version_id"`
	} `json:"pack"`
}

// ResolveDeadlineRule implements DeadlineRuleResolver.
func (c *HTTPDeadlineRules) ResolveDeadlineRule(ctx context.Context, in DeadlineRuleRequest) (*domain.RuleResolution, error) {
	if in.AsOf.IsZero() {
		// the rule service reads no clock: an evaluation without an instant cannot ask
		return nil, domain.ErrJurisdictionServiceUnavailable
	}
	asOf := in.AsOf.UTC().Format(time.RFC3339Nano)
	body, err := json.Marshal(ruleResolveRequest{Jurisdiction: in.Jurisdiction, ObligationCode: in.ObligationCode, AsOf: asOf})
	if err != nil {
		return nil, err
	}
	var out *domain.RuleResolution
	err = c.breaker.Execute(ctx, func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/obligation-rules:resolve", bytes.NewReader(body))
		if err != nil {
			return domain.ErrJurisdictionServiceUnavailable
		}
		req.Header.Set("Content-Type", "application/json")
		svcenvelope.ForwardTo(ctx, req)
		idenv.Forward(ctx, req)
		resp, err := c.client.Do(req)
		if err != nil {
			c.log.Error("jurisdiction-rules-svc unreachable for a licence deadline rule; failing closed", zap.Error(err))
			return domain.ErrJurisdictionServiceUnavailable
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		switch resp.StatusCode {
		case http.StatusOK:
		case http.StatusForbidden, http.StatusUnauthorized:
			return domain.ErrAuthorizationDenied
		case http.StatusBadRequest:
			out = &domain.RuleResolution{Status: domain.ResolutionInvalidFacts, Detail: truncate(raw)}
			return nil
		default:
			c.log.Error("unexpected answer from jurisdiction-rules-svc for a licence deadline rule; failing closed", zap.Int("status", resp.StatusCode))
			return domain.ErrJurisdictionServiceUnavailable
		}
		var w ruleResolveWire
		if err := json.Unmarshal(raw, &w); err != nil || w.Schema != RuleResolutionSchema {
			c.log.Error("jurisdiction-rules-svc answered a rule resolution this service does not understand; failing closed", zap.String("schema", w.Schema))
			return domain.ErrJurisdictionServiceUnavailable
		}
		res, ok := toDeadlineResolution(w)
		if !ok {
			c.log.Error("jurisdiction-rules-svc answered an unknown rule resolution status; failing closed", zap.String("status", w.Status), zap.String("reason", w.Reason))
			return domain.ErrJurisdictionServiceUnavailable
		}
		out = res
		return nil
	})
	if errors.Is(err, circuitbreaker.ErrCircuitOpen) {
		return nil, domain.ErrJurisdictionServiceUnavailable
	}
	return out, err
}

// toDeadlineResolution maps the answer member for member. It reports false for a status this contract does not define.
func toDeadlineResolution(w ruleResolveWire) (*domain.RuleResolution, bool) {
	r := &domain.RuleResolution{Detail: w.Detail}
	switch w.Status {
	case "RESOLVED":
		r.Status = domain.ResolutionResolved
	case "NOT_CONFIGURED":
		r.Status = domain.ResolutionNotConfigured
		r.MissingFields = w.MissingFields
	case "AMBIGUOUS":
		r.Status = domain.ResolutionAmbiguous
	case "NOT_CHECKED":
		switch w.Reason {
		case "UNSUPPORTED_JURISDICTION":
			r.Status = domain.ResolutionUnsupported
		case "UNSUPPORTED_SCHEMA":
			r.Status = domain.ResolutionUnsupportedSchema
		default: // NO_RULE, and any reason a later contract version adds: nothing certified was found to check against
			r.Status = domain.ResolutionNoRule
			if w.Reason != "" && w.Reason != "NO_RULE" {
				r.Detail = "rule service reason " + w.Reason + ": " + w.Detail
			}
		}
	default:
		return nil, false
	}
	if r.Status != domain.ResolutionResolved && r.Status != domain.ResolutionNotConfigured || w.Rule == nil {
		return r, true
	}
	x := w.Rule
	r.Jurisdiction = w.Jurisdiction
	r.Regime, r.RuleID, r.RuleHash = x.Regime, x.RuleID, x.ContentHash
	if x.RuleVersion > 0 {
		r.RuleVersion = strconv.Itoa(x.RuleVersion)
	}
	if w.Pack != nil {
		r.PackRef, r.PackVersion = w.Pack.PackRef, w.Pack.Version
	}
	r.AnchorKind, r.AnchorPrecision = anchorKind(x.AnchorKind), x.AnchorPrecision
	r.Direction, r.Magnitude, r.Unit = x.Direction, x.Magnitude, unit(x.Unit)
	r.Inclusion, r.MonthEnd = x.Inclusion, x.MonthEndBehaviour
	r.Convention = convention(x.AdjustmentDirection)
	r.CalendarCode, r.CalendarVersion, r.CalendarDigest = x.CalendarID, x.CalendarVersion, x.CalendarDigest
	r.Timezone, r.CutoffTime = x.Timezone, x.CutoffTime
	r.EffectiveDate, r.SourceCitation, r.Approver, r.ApprovedAt = x.EffectiveFrom, x.SourceCitation, x.Approver, x.ApprovedAt
	return r, true
}

func anchorKind(k string) string {
	if k == "EXPIRY_DATE" {
		return domain.AnchorPermitExpiry
	}
	return k
}

func unit(u string) string {
	switch u {
	case "CALENDAR_DAY":
		return domain.UnitDays
	case "MONTH":
		return domain.UnitMonths
	case "YEAR":
		return domain.UnitYears
	}
	return u // BUSINESS_DAY and anything unknown: refused by name in the engine
}

func convention(a string) string {
	switch a {
	case "NONE":
		return domain.ConventionNone
	case "NEXT_BUSINESS_DAY":
		return domain.ConventionNext
	case "PREVIOUS_BUSINESS_DAY":
		return domain.ConventionPrevious
	}
	return a
}

// GetCalendarVersion implements CalendarSource.
func (c *HTTPDeadlineRules) GetCalendarVersion(ctx context.Context, code string, version int) (*domain.CalendarVersion, error) {
	var out *domain.CalendarVersion
	err := c.breaker.Execute(ctx, func() error {
		target := fmt.Sprintf("%s/v1/calendars/%s/versions/%d", c.baseURL, url.PathEscape(code), version)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return domain.ErrJurisdictionServiceUnavailable
		}
		svcenvelope.ForwardTo(ctx, req)
		idenv.Forward(ctx, req)
		resp, err := c.client.Do(req)
		if err != nil {
			c.log.Error("jurisdiction-rules-svc unreachable for a calendar version; failing closed", zap.Error(err))
			return domain.ErrJurisdictionServiceUnavailable
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		switch resp.StatusCode {
		case http.StatusOK:
		case http.StatusNotFound:
			return domain.ErrCalendarNotFound
		case http.StatusForbidden, http.StatusUnauthorized:
			return domain.ErrAuthorizationDenied
		default:
			return domain.ErrJurisdictionServiceUnavailable
		}
		var w struct {
			CalendarCode  string  `json:"calendar_code"`
			Version       int     `json:"version"`
			Timezone      string  `json:"timezone"`
			WeekendDays   []int   `json:"weekend_days"`
			CutoffTime    *string `json:"cutoff_time"`
			Status        string  `json:"status"`
			ContentDigest string  `json:"content_digest"`
			Holidays      []struct {
				Date         string `json:"date"`
				ObservedDate string `json:"observed_date"`
			} `json:"holidays"`
		}
		if err := json.Unmarshal(raw, &w); err != nil {
			return domain.ErrJurisdictionServiceUnavailable
		}
		cv := &domain.CalendarVersion{CalendarCode: w.CalendarCode, Version: w.Version, Status: w.Status, Timezone: w.Timezone,
			WeekendDays: w.WeekendDays, ContentDigest: w.ContentDigest, Holidays: []string{}}
		if w.CutoffTime != nil {
			cv.CutoffTime = *w.CutoffTime
		}
		for _, h := range w.Holidays {
			d := h.ObservedDate
			if d == "" {
				d = h.Date
			}
			cv.Holidays = append(cv.Holidays, d)
		}
		out = cv
		return nil
	})
	if errors.Is(err, circuitbreaker.ErrCircuitOpen) {
		return nil, domain.ErrJurisdictionServiceUnavailable
	}
	return out, err
}
