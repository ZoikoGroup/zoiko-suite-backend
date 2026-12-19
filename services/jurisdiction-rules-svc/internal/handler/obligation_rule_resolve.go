package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"zoiko.io/jurisdiction-rules-svc/internal/domain"
	"zoiko.io/jurisdiction-rules-svc/internal/store"
)

// ruleResolverStore is the registry's rule-resolution read capability. It is optional so a registry without it still
// satisfies RegistryStore; the route then answers 503.
type ruleResolverStore interface {
	ObligationRuleCandidates(ctx context.Context, jurisdictionCode, obligationCode string) (int, []domain.RuleCandidate, error)
	ObligationRulePack(ctx context.Context, ruleID string) (*domain.PackRelease, error)
}

// RuleResolutionRequest is the body of POST /v1/obligation-rules:resolve.
type RuleResolutionRequest struct {
	Jurisdiction   string `json:"jurisdiction"`
	ObligationCode string `json:"obligation_code"`
	Regime         string `json:"regime"`
	AsOf           string `json:"as_of"`
}

// ResolveObligationRule resolves the PUBLISHED schema-v2 deadline rule in force (CTO directive Q8). Read-only and
// deterministic: the same stored rules and the same as_of always give the same answer, nothing is persisted and no clock
// is read. Action OBLIGATION_CALCULATION_CALCULATE (the action obligations-svc already holds for the calculate call).
//
//	200 RESOLVED          the rule in force, every member stated
//	200 NOT_CONFIGURED    a rule is in force but a member (regime, anchor precision, citation, approver, calendar) is not stated:
//	                      the rule is returned without it and missing_fields names it
//	200 NOT_CHECKED       no rule (NO_RULE), no such jurisdiction (UNSUPPORTED_JURISDICTION), or the rule in force is legacy v1
//	                      (UNSUPPORTED_SCHEMA, identity only)
//	200 AMBIGUOUS         two published rules are in force from the same date
//
// Every answer carries a status; a caller never has to infer one from an absent member.
func (h *Handler) ResolveObligationRule(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.admin(w, r, "obligation_calculation", "calculate"); !ok {
		return
	}
	s, ok := h.registry.(ruleResolverStore)
	if !ok {
		writeError(w, r, http.StatusServiceUnavailable, "store_unavailable", "the registry does not support rule resolution")
		return
	}
	var req RuleResolutionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if field := firstBlank(requiredField{"jurisdiction", req.Jurisdiction}, requiredField{"obligation_code", req.ObligationCode}, requiredField{"as_of", req.AsOf}); field != "" {
		writeMissingField(w, r, field)
		return
	}
	asOf, err := time.Parse(time.RFC3339Nano, req.AsOf)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "invalid_as_of", "as_of must be an RFC3339 instant")
		return
	}
	rr := domain.RuleResolutionRequest{Jurisdiction: strings.TrimSpace(req.Jurisdiction), ObligationCode: strings.TrimSpace(req.ObligationCode),
		Regime: strings.TrimSpace(req.Regime), AsOf: asOf}
	jurisdictions, cands, err := s.ObligationRuleCandidates(r.Context(), rr.Jurisdiction, rr.ObligationCode)
	if err != nil {
		h.writeCalendarError(w, r, err, r.Header.Get("X-Correlation-ID"))
		return
	}
	chosen, done := domain.SelectRuleInForce(rr, jurisdictions, cands)
	if done != nil {
		writeJSON(w, http.StatusOK, done)
		return
	}
	var pin *domain.CalendarPin
	var spec domain.DeadlineSpec
	if chosen.SchemaVersion >= domain.DeadlineSchemaV2 && json.Unmarshal(chosen.DeadlineSpec, &spec) == nil {
		cv, err := h.registry.GetCalendarVersion(r.Context(), spec.CalendarID, spec.CalendarVersion)
		switch {
		case err == nil:
			pin = &domain.CalendarPin{Found: true, Status: cv.Status, Digest: cv.ContentDigest, Timezone: cv.Timezone}
			if cv.CutoffTime != nil {
				pin.CutoffTime = *cv.CutoffTime
			}
		case errors.Is(err, domain.ErrCalendarNotFound):
			pin = &domain.CalendarPin{}
		default:
			h.writeCalendarError(w, r, err, r.Header.Get("X-Correlation-ID"))
			return
		}
	}
	pack, err := s.ObligationRulePack(r.Context(), chosen.RuleID)
	if err != nil {
		h.writeCalendarError(w, r, err, r.Header.Get("X-Correlation-ID"))
		return
	}
	writeJSON(w, http.StatusOK, domain.BuildRuleResolution(rr, *chosen, pin, pack))
}

var _ ruleResolverStore = (*store.PgStore)(nil)
