package jurisdiction

// Ports the LEG-12 licence deadline engine reads (CTO directive Q8): the certified rule resolution from the rule pack
// and the REF-10 calendar version the rule names. The engine depends on these interfaces only. The HTTP adapters below
// use what jurisdiction-rules-svc exposes today (POST /v1/obligation-calculations:calculate and GET
// /v1/calendars/{code}/versions/{n}); every member of domain.RuleResolution the current answer does not carry (direction,
// magnitude, unit, regime, anchor kind/precision, cutoff, effective date, citation, approver) is read from OPTIONAL
// members of the same answer, so the Q7 BEFORE/AFTER extension plugs in without changing the engine. Until the pack
// states them, the evaluation stays NOT_CONFIGURED: this adapter never fills a missing member in.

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

// DeadlineRuleRequest asks which certified rule resolution governs a licence deadline. None of it is tenant-supplied:
// the jurisdiction and anchor date come from the LEG-10 permit and the rule code from the applicability decision.
type DeadlineRuleRequest struct {
	Jurisdiction   string
	ObligationCode string
	AnchorDate     string // the permit's expiry date, YYYY-MM-DD
	PermitType     string
}

// DeadlineRuleResolver resolves the certified rule for a licence deadline.
type DeadlineRuleResolver interface {
	// ResolveDeadlineRule returns a resolution for any answered status (including NO_RULE, UNSUPPORTED_JURISDICTION and
	// PACK_NOT_CERTIFIED, which are not errors). It returns domain.ErrJurisdictionServiceUnavailable when the service
	// cannot answer, domain.ErrAuthorizationDenied when the caller may not ask, and domain.ErrRuleResolverNotConfigured
	// when no connection is configured.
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

type deadlineWire struct {
	DecisionID  string `json:"decision_id"`
	Calculation struct {
		Outcome string `json:"outcome"`
		Pack    *struct {
			PackRef       string `json:"pack_ref"`
			Version       string `json:"version"`
			PackVersionID string `json:"pack_version_id"`
		} `json:"pack"`
		Explanation []string `json:"explanation"`
		Calculation *struct {
			Outcome          string `json:"outcome"`
			Message          string `json:"message"`
			ObligationRuleID string `json:"obligation_rule_id"`
			RuleVersion      int    `json:"rule_version"`
			ContentDigest    string `json:"content_digest"`
			DueDate          string `json:"due_date"`
			Timezone         string `json:"timezone"`
			CalendarCode     string `json:"calendar_code"`
			CalendarVersion  int    `json:"calendar_version"`
			BusinessDayAdj   string `json:"business_day_adjustment"`
			// Optional members of the BEFORE/AFTER extension (Q7). Names are an assumption of this adapter and are
			// read only when present; absence leaves the member empty, and the engine then refuses to certify.
			Regime          string `json:"regime"`
			RuleHash        string `json:"rule_hash"`
			Direction       string `json:"direction"`
			OffsetMagnitude *int   `json:"offset_magnitude"`
			OffsetUnit      string `json:"offset_unit"`
			AnchorKind      string `json:"anchor_kind"`
			AnchorPrecision string `json:"anchor_precision"`
			CutoffTime      string `json:"cutoff_time"`
			EffectiveDate   string `json:"effective_date"`
			SourceCitation  string `json:"source_citation"`
			Approver        string `json:"approver"`
		} `json:"calculation"`
	} `json:"calculation"`
}

func statusOf(outcome string) string {
	switch outcome {
	case "DUE_DATE_CALCULATED":
		return domain.ResolutionResolved
	case "NO_OBLIGATION_RULE":
		return domain.ResolutionNoRule
	case "UNSUPPORTED_JURISDICTION":
		return domain.ResolutionUnsupported
	case "NO_CALENDAR":
		return domain.ResolutionNoCalendar
	case "INVALID_FACTS", "EXTENSION_NOT_PERMITTED":
		return domain.ResolutionInvalidFacts
	}
	return domain.ResolutionAmbiguous
}

// ResolveDeadlineRule implements DeadlineRuleResolver.
func (c *HTTPDeadlineRules) ResolveDeadlineRule(ctx context.Context, in DeadlineRuleRequest) (*domain.RuleResolution, error) {
	body, err := json.Marshal(CalculationRequest{Jurisdiction: in.Jurisdiction, ObligationCode: in.ObligationCode,
		DueFacts: domain.DueFacts{EventDate: in.AnchorDate}})
	if err != nil {
		return nil, err
	}
	var out *domain.RuleResolution
	err = c.breaker.Execute(ctx, func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/obligation-calculations:calculate", bytes.NewReader(body))
		if err != nil {
			return domain.ErrJurisdictionServiceUnavailable
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "licdl:"+domain.HashJSON(string(body)))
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
		case http.StatusOK, http.StatusUnprocessableEntity, http.StatusConflict:
		case http.StatusForbidden, http.StatusUnauthorized:
			return domain.ErrAuthorizationDenied
		case http.StatusBadRequest:
			out = &domain.RuleResolution{Status: domain.ResolutionInvalidFacts, Detail: truncate(raw)}
			return nil
		default:
			if resp.StatusCode == http.StatusServiceUnavailable && bytes.Contains(raw, []byte("pack_unverified")) {
				out = &domain.RuleResolution{Status: domain.ResolutionPackNotCertfied, Detail: "jurisdiction-rules-svc could not verify the released pack"}
				return nil
			}
			c.log.Error("unexpected answer from jurisdiction-rules-svc for a licence deadline rule; failing closed", zap.Int("status", resp.StatusCode))
			return domain.ErrJurisdictionServiceUnavailable
		}
		var w deadlineWire
		if err := json.Unmarshal(raw, &w); err != nil || w.Calculation.Outcome == "" && w.Calculation.Calculation == nil {
			return domain.ErrJurisdictionServiceUnavailable
		}
		out = toDeadlineResolution(w, in)
		return nil
	})
	if errors.Is(err, circuitbreaker.ErrCircuitOpen) {
		return nil, domain.ErrJurisdictionServiceUnavailable
	}
	return out, err
}

func toDeadlineResolution(w deadlineWire, in DeadlineRuleRequest) *domain.RuleResolution {
	c := w.Calculation.Calculation
	outcome := w.Calculation.Outcome
	if c != nil && c.Outcome != "" {
		outcome = c.Outcome
	}
	r := &domain.RuleResolution{Status: statusOf(outcome), DecisionID: w.DecisionID}
	if c != nil {
		r.Detail = c.Message
	}
	if p := w.Calculation.Pack; p != nil {
		r.PackRef, r.PackVersion = p.PackRef, p.Version
	}
	if r.Status != domain.ResolutionResolved || c == nil {
		return r
	}
	r.Jurisdiction = in.Jurisdiction
	r.RuleID, r.RuleHash = c.ObligationRuleID, c.ContentDigest
	if c.RuleHash != "" {
		r.RuleHash = c.RuleHash
	}
	if c.RuleVersion > 0 {
		r.RuleVersion = strconv.Itoa(c.RuleVersion)
	}
	r.CalendarCode, r.CalendarVersion, r.Timezone, r.Convention = c.CalendarCode, c.CalendarVersion, c.Timezone, c.BusinessDayAdj
	r.Regime, r.Direction, r.Magnitude, r.Unit = c.Regime, c.Direction, c.OffsetMagnitude, c.OffsetUnit
	r.AnchorKind, r.AnchorPrecision, r.CutoffTime = c.AnchorKind, c.AnchorPrecision, c.CutoffTime
	r.EffectiveDate, r.SourceCitation, r.Approver = c.EffectiveDate, c.SourceCitation, c.Approver
	if r.Direction == domain.DirectionAfter {
		// a forward count is what the calculation always computed, so its due date is a valid cross-check
		r.UpstreamDueDate = c.DueDate
	}
	return r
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
