package handler

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"zoiko.io/jurisdiction-rules-svc/internal/domain"
)

// DeadlineEvaluationRequest carries the facts of one evaluation. The rule, its
// pinned calendar version and every convention come from the stored rule.
type DeadlineEvaluationRequest struct {
	AnchorDate string `json:"anchor_date"`
}

// EvaluateDeadline evaluates a stored schema-v2 deadline rule (ADR-0001).
//
//	200 CALCULATED            statutory date, adjusted date, cutoff instant, receipt
//	409 NOT_CONFIGURED        calendar missing/unpublished, ambiguous time zone or cutoff, rule unpublished: no date
//	422 NOT_CHECKED           anchor_date missing or malformed: no date
//	422 unsupported_schema    a legacy (v1) rule: use /v1/obligation-calculations:calculate
//
// The response always carries the calculation receipt. Nothing is persisted.
func (h *Handler) EvaluateDeadline(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.admin(w, r, "obligation_rule", "evaluate_deadline"); !ok {
		return
	}
	var req DeadlineEvaluationRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	rec, err := h.registry.GetObligationRule(r.Context(), chi.URLParam(r, "obligation_rule_id"))
	if err != nil {
		h.writeCalendarError(w, r, err, r.Header.Get("X-Correlation-ID"))
		return
	}
	if rec.SchemaVersion < domain.DeadlineSchemaV2 || len(rec.DeadlineSpec) == 0 {
		writeError(w, r, http.StatusUnprocessableEntity, "unsupported_schema",
			"this is a legacy (schema v1) rule; evaluate it with /v1/obligation-calculations:calculate")
		return
	}
	var spec domain.DeadlineSpec
	if err := json.Unmarshal(rec.DeadlineSpec, &spec); err != nil {
		writeError(w, r, http.StatusInternalServerError, "corrupt_rule", "the stored deadline spec cannot be read")
		return
	}
	var cal *domain.CalendarVersion
	cv, err := h.registry.GetCalendarVersion(r.Context(), spec.CalendarID, spec.CalendarVersion)
	switch {
	case err == nil && cv.Status == "PUBLISHED":
		cal = &domain.CalendarVersion{CalendarVersionID: cv.CalendarVersionID, CalendarCode: cv.CalendarCode, Version: cv.Version,
			Timezone: cv.Timezone, WeekendDays: cv.WeekendDays, CutoffTime: cv.CutoffTime, Holidays: cv.Holidays, ContentDigest: cv.ContentDigest}
	case err == nil, errors.Is(err, domain.ErrCalendarNotFound):
		// unpublished or absent: evaluated as "not available", never guessed
	default:
		h.writeCalendarError(w, r, err, r.Header.Get("X-Correlation-ID"))
		return
	}
	res := domain.EvaluateDeadline(domain.DeadlineRuleRef{RuleID: rec.ObligationRuleID, Version: rec.RuleVersion, Published: rec.Status == "PUBLISHED"},
		spec, domain.DeadlineInputs{AnchorDate: req.AnchorDate}, cal)
	status := http.StatusOK
	switch res.Status {
	case domain.DeadlineNotConfigured:
		status = http.StatusConflict
	case domain.DeadlineNotChecked:
		status = http.StatusUnprocessableEntity
	}
	writeJSON(w, status, res)
}
