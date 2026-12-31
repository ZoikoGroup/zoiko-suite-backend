package handler

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

const (
	actionBeneficialOwnerDeclare = "BENEFICIAL_OWNER_DECLARE"
	actionBeneficialOwnerConfirm = "BENEFICIAL_OWNER_CONFIRM"
	actionBeneficialOwnerCease   = "BENEFICIAL_OWNER_CEASE"
	actionBeneficialOwnerRead    = "BENEFICIAL_OWNER_READ"
)

// BeneficialOwnerHandler serves the beneficial-owner declarations of LEG-03. It reuses the share register
// handler's authorisation and events, and the share register store for the cap table it reviews against.
type BeneficialOwnerHandler struct {
	*ShareRegisterHandler
	owners store.BeneficialOwnerStore
}

func NewBeneficialOwner(base *ShareRegisterHandler, owners store.BeneficialOwnerStore) *BeneficialOwnerHandler {
	return &BeneficialOwnerHandler{ShareRegisterHandler: base, owners: owners}
}

func RegisterBeneficialOwnerRoutes(r chi.Router, h *BeneficialOwnerHandler) {
	r.Route("/v1/beneficial-owners", func(r chi.Router) {
		r.Post("/", h.Declare)
		r.Get("/", h.List)
		r.Get("/review", h.Review)
		r.Get("/{id}", h.Get)
		r.With(expectVersion).Post("/{id}/confirm", h.Confirm)
		r.With(expectVersion).Post("/{id}/cease", h.Cease)
	})
}

func (h *BeneficialOwnerHandler) boErr(w http.ResponseWriter, err error, what string) {
	switch {
	case errors.Is(err, domain.ErrBeneficialOwnerNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrBeneficialOwnerStatus):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrBeneficialOwnerEvidence):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		h.shareErr(w, err, what)
	}
}

func (h *BeneficialOwnerHandler) Declare(w http.ResponseWriter, r *http.Request) {
	var req domain.DeclareBeneficialOwnerRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	principalID, ok := h.authorize(w, r, req.LegalEntityID, actionBeneficialOwnerDeclare)
	if !ok {
		return
	}
	b := &domain.BeneficialOwner{LegalEntityID: req.LegalEntityID, OwnerType: req.OwnerType, OwnerName: strings.TrimSpace(req.OwnerName),
		SourceHolderID: req.SourceHolderID, OwnershipPercentage: req.OwnershipPercentage, ControlType: req.ControlType,
		Basis: req.Basis, DeclaredBy: principalID}
	ctx := announce(r.Context(), r, principalID, "beneficial_owner.declared", pickBeneficialOwner)
	if err := h.owners.DeclareBeneficialOwner(ctx, b); err != nil {
		h.boErr(w, err, "failed to declare beneficial owner")
		return
	}
	writeJSON(w, http.StatusCreated, b)
}

func (h *BeneficialOwnerHandler) Get(w http.ResponseWriter, r *http.Request) {
	b, err := h.owners.GetBeneficialOwner(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.boErr(w, err, "failed to get beneficial owner")
		return
	}
	if _, ok := h.authorize(w, r, b.LegalEntityID, actionBeneficialOwnerRead); !ok {
		return
	}
	writeJSON(w, http.StatusOK, b)
}

func (h *BeneficialOwnerHandler) List(w http.ResponseWriter, r *http.Request) {
	entityID := r.URL.Query().Get("legal_entity_id")
	if entityID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if _, ok := h.authorize(w, r, entityID, actionBeneficialOwnerRead); !ok {
		return
	}
	list, err := h.owners.ListBeneficialOwners(r.Context(), entityID, r.URL.Query().Get("status"))
	if err != nil {
		h.boErr(w, err, "failed to list beneficial owners")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"beneficial_owners": list, "total": len(list),
		"sanctions_screening": "NOT_CONNECTED"})
}

func (h *BeneficialOwnerHandler) Confirm(w http.ResponseWriter, r *http.Request) {
	var req struct {
		EvidenceRef string `json:"evidence_ref"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	cur, err := h.owners.GetBeneficialOwner(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.boErr(w, err, "failed to get beneficial owner")
		return
	}
	principalID, ok := h.authorize(w, r, cur.LegalEntityID, actionBeneficialOwnerConfirm)
	if !ok {
		return
	}
	ctx := announce(r.Context(), r, principalID, "beneficial_owner.confirmed", pickBeneficialOwner)
	b, err := h.owners.ConfirmBeneficialOwner(ctx, cur.UboID, principalID, strings.TrimSpace(req.EvidenceRef))
	if err != nil {
		h.boErr(w, err, "failed to confirm beneficial owner")
		return
	}
	writeJSON(w, http.StatusOK, b)
}

func (h *BeneficialOwnerHandler) Cease(w http.ResponseWriter, r *http.Request) {
	var req struct {
		CeasedOn string `json:"ceased_on"`
		Reason   string `json:"reason"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if _, err := time.Parse("2006-01-02", req.CeasedOn); err != nil || strings.TrimSpace(req.Reason) == "" {
		writeError(w, http.StatusBadRequest, "ceased_on (YYYY-MM-DD) and reason are required")
		return
	}
	cur, err := h.owners.GetBeneficialOwner(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.boErr(w, err, "failed to get beneficial owner")
		return
	}
	principalID, ok := h.authorize(w, r, cur.LegalEntityID, actionBeneficialOwnerCease)
	if !ok {
		return
	}
	ctx := announce(r.Context(), r, principalID, "beneficial_owner.ceased", pickBeneficialOwner)
	b, err := h.owners.CeaseBeneficialOwner(ctx, cur.UboID, principalID, req.CeasedOn, strings.TrimSpace(req.Reason))
	if err != nil {
		h.boErr(w, err, "failed to cease beneficial owner")
		return
	}
	writeJSON(w, http.StatusOK, b)
}

// Review compares the declarations with the cap table. threshold_percent defaults to 25 and is a parameter, not a
// legal conclusion: the applicable threshold depends on the jurisdiction.
func (h *BeneficialOwnerHandler) Review(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	entityID := q.Get("legal_entity_id")
	if entityID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	asOf := q.Get("as_of")
	if asOf == "" {
		asOf = time.Now().UTC().Format("2006-01-02")
	} else if _, err := time.Parse("2006-01-02", asOf); err != nil {
		writeError(w, http.StatusBadRequest, "as_of must be YYYY-MM-DD")
		return
	}
	threshold := 25.0
	if v := q.Get("threshold_percent"); v != "" {
		t, err := strconv.ParseFloat(v, 64)
		if err != nil || t <= 0 || t > 100 {
			writeError(w, http.StatusBadRequest, "threshold_percent must be greater than 0 and at most 100")
			return
		}
		threshold = t
	}
	if _, ok := h.authorize(w, r, entityID, actionBeneficialOwnerRead); !ok {
		return
	}
	rev, err := h.owners.ReviewBeneficialOwners(r.Context(), entityID, asOf, threshold)
	if err != nil {
		h.boErr(w, err, "failed to review beneficial owners")
		return
	}
	writeJSON(w, http.StatusOK, rev)
}
