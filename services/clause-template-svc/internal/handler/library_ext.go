package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"zoiko.io/clause-template-svc/internal/domain"
	"zoiko.io/clause-template-svc/internal/store"
)

// LEG-06 completion routes. Permissions are per the clause's (or rule's, template's) legal entity and reuse the
// existing actions, so nothing new needs granting:
//
//	reads                                  any authenticated principal
//	POST /v1/clauses/{id}/new-version      CLAUSE_CREATE
//	PUT  /v1/clauses/{id}/metadata         CLAUSE_UPDATE
//	POST /v1/deviation-rules/{id}/reject   DEVIATION_RULE_APPROVE
//	POST /v1/deviation-rules/{id}/retire   DEVIATION_RULE_APPROVE
//	POST /v1/templates/{id}/archive        TEMPLATE_UPDATE

// WithLibraryExt wires the LEG-06 completion routes.
func (h *Handler) WithLibraryExt(s store.LibraryExtStore) *Handler {
	h.ext = s
	return h
}

// RegisterLibraryExtRoutes mounts the completion routes. The static paths are registered ahead of the {id} routes
// in the same prefixes, which chi resolves in favour of the static path.
func RegisterLibraryExtRoutes(r chi.Router, h *Handler) {
	if h.ext == nil {
		return
	}
	r.Get("/v1/clauses/approved", h.FindApprovedClause)
	r.Get("/v1/clauses/{id}/as-of", h.GetClauseAsOf)
	r.Get("/v1/clauses/{id}/versions/compare", h.CompareClauseVersions)
	r.Get("/v1/clauses/{id}/evidence", h.GetClauseEvidence)
	r.With(expectedVersion).Post("/v1/clauses/{id}/new-version", h.NewClauseVersion)
	r.With(expectedVersion).Put("/v1/clauses/{id}/metadata", h.UpdateClauseMetadata)
	r.Get("/v1/playbooks", h.GetPlaybook)
	r.With(expectedVersion).Post("/v1/deviation-rules/{id}/reject", h.RejectDeviationRule)
	r.With(expectedVersion).Post("/v1/deviation-rules/{id}/retire", h.RetireDeviationRule)
	r.With(expectedVersion).Post("/v1/templates/{id}/archive", h.ArchiveTemplate)
}

func writeExtErr(w http.ResponseWriter, err error) bool {
	var bad domain.InvalidFact
	var vc *domain.VersionConflict
	switch {
	case errors.As(err, &vc):
		writeVersionConflict(w, vc)
	case errors.As(err, &bad):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, domain.ErrNoApplicableClause):
		writeCoded(w, http.StatusNotFound, "no_applicable_clause", err.Error())
	case errors.Is(err, domain.ErrConflictingClauses):
		writeCoded(w, http.StatusConflict, "conflicting_clauses", err.Error())
	case errors.Is(err, domain.ErrClauseVersionMissing):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrNewVersionStatus):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrHumanReviewRequired):
		writeCoded(w, http.StatusUnprocessableEntity, "human_review_required", err.Error())
	default:
		return false
	}
	return true
}

func today() string { return time.Now().UTC().Format("2006-01-02") }

func (h *Handler) extFail(w http.ResponseWriter, what string, err error) {
	if writeExtErr(w, err) {
		return
	}
	h.writeLifecycleErr(w, what, err)
}

// FindApprovedClause answers "which clause do I use?" for a category and jurisdiction on a date. No clause in
// force, or more than one, blocks auto-assembly: it is never resolved by picking one.
func (h *Handler) FindApprovedClause(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	q := r.URL.Query()
	f := store.FindClauseFilter{Category: q.Get("category"), JurisdictionID: q.Get("jurisdiction_id"),
		LegalEntityID: q.Get("legal_entity_id"), ContractType: q.Get("contract_type"), AsOf: q.Get("as_of")}
	if f.Category == "" || f.JurisdictionID == "" {
		writeError(w, http.StatusBadRequest, "category and jurisdiction_id are required")
		return
	}
	if f.AsOf == "" {
		f.AsOf = today()
	}
	cs, err := h.ext.FindApprovedClauses(r.Context(), f)
	if err != nil {
		h.extFail(w, "failed to find the clause", err)
		return
	}
	switch len(cs) {
	case 0:
		writeCoded(w, http.StatusNotFound, "no_applicable_clause", domain.ErrNoApplicableClause.Error())
	case 1:
		writeJSON(w, http.StatusOK, map[string]any{"clause": cs[0], "as_of": f.AsOf})
	default:
		writeJSON(w, http.StatusConflict, map[string]any{"error": domain.ErrConflictingClauses.Error(), "code": "conflicting_clauses",
			"candidates": cs, "as_of": f.AsOf})
	}
}

func (h *Handler) GetClauseAsOf(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	date := r.URL.Query().Get("date")
	if date == "" {
		date = today()
	}
	out, err := h.ext.GetClauseAsOf(r.Context(), chi.URLParam(r, "id"), date)
	if err != nil {
		h.extFail(w, "failed to read the clause as of that date", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) CompareClauseVersions(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	from, e1 := strconv.Atoi(r.URL.Query().Get("from"))
	to, e2 := strconv.Atoi(r.URL.Query().Get("to"))
	if e1 != nil || e2 != nil || from < 1 || to < 1 {
		writeError(w, http.StatusBadRequest, "from and to are required: the two version numbers to compare")
		return
	}
	out, err := h.ext.CompareClauseVersions(r.Context(), chi.URLParam(r, "id"), from, to)
	if err != nil {
		h.extFail(w, "failed to compare clause versions", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) GetClauseEvidence(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	out, err := h.ext.GetClauseEvidence(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.extFail(w, "failed to read clause evidence", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) NewClauseVersion(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	existing, err := h.store.GetClause(r.Context(), id)
	if err != nil {
		h.extFail(w, "failed to fetch clause", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionClauseCreate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	c, err := h.ext.NewClauseVersion(auditCtx(r, principalID), id)
	if err != nil {
		h.extFail(w, "failed to create the clause version", err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (h *Handler) UpdateClauseMetadata(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	var m domain.ClauseMetadata
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := m.Validate(); err != nil {
		writeExtErr(w, err)
		return
	}
	existing, err := h.store.GetClause(r.Context(), id)
	if err != nil {
		h.extFail(w, "failed to fetch clause", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionClauseUpdate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	out, err := h.ext.UpdateClauseMetadata(auditCtx(r, principalID), id, m)
	if err != nil {
		h.extFail(w, "failed to update clause metadata", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) GetPlaybook(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	q := r.URL.Query()
	if q.Get("jurisdiction_id") == "" {
		writeError(w, http.StatusBadRequest, "jurisdiction_id is required")
		return
	}
	date := q.Get("as_of")
	if date == "" {
		date = today()
	}
	out, err := h.ext.GetPlaybook(r.Context(), q.Get("jurisdiction_id"), q.Get("legal_entity_id"), date)
	if err != nil {
		h.extFail(w, "failed to read the playbook", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) decideDeviation(w http.ResponseWriter, r *http.Request,
	do func(ctx *http.Request, principalID, id, note string) (*domain.DeviationRule, error)) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	var req domain.DecideDeviationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := req.Validate(); err != nil {
		writeExtErr(w, err)
		return
	}
	existing, err := h.store.GetDeviationRule(r.Context(), id)
	if err != nil {
		h.extFail(w, "failed to fetch deviation rule", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionDeviationApprove); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	d, err := do(r, principalID, id, req.Note)
	if err != nil {
		h.extFail(w, "failed to decide the deviation rule", err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (h *Handler) RejectDeviationRule(w http.ResponseWriter, r *http.Request) {
	h.decideDeviation(w, r, func(rq *http.Request, p, id, note string) (*domain.DeviationRule, error) {
		return h.ext.RejectDeviationRule(auditCtx(rq, p), id, note)
	})
}

func (h *Handler) RetireDeviationRule(w http.ResponseWriter, r *http.Request) {
	h.decideDeviation(w, r, func(rq *http.Request, p, id, note string) (*domain.DeviationRule, error) {
		return h.ext.RetireDeviationRule(auditCtx(rq, p), id, note)
	})
}

func (h *Handler) ArchiveTemplate(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	existing, err := h.store.GetTemplate(r.Context(), id)
	if err != nil {
		h.extFail(w, "failed to fetch template", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionTemplateUpdate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	t, err := h.ext.ArchiveTemplate(auditCtx(r, principalID), id)
	if err != nil {
		h.extFail(w, "failed to archive the template", err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}
