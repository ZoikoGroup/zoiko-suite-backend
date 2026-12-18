package handler

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// IPBackfillHandler serves the backfill of IP assets that predate the newer register model. It reuses the IP
// handler's guard, authorisation and error mapping.
//
// Permissions (existing LEG-11 actions, per the legal entity):
//   - IP_ASSET_UPDATE  both backfill commands: they add derived territory rows and a mark, never title or status
//   - IP_ASSET_READ    both GETs
type IPBackfillHandler struct {
	*IPHandler
	backfill store.IPBackfillStore
}

func NewIPBackfillHandler(base *IPHandler, b store.IPBackfillStore) *IPBackfillHandler {
	return &IPBackfillHandler{IPHandler: base, backfill: b}
}

func RegisterIPBackfillRoutes(r chi.Router, b *IPBackfillHandler) {
	r.Post("/v1/ip-backfill", b.BackfillEntity)
	r.Get("/v1/ip-backfill", b.Status)
	r.Post("/v1/ip-assets/{id}/backfill", withExpectedVersion(b.BackfillAsset))
	r.Get("/v1/ip-assets/{id}/backfill", b.GetMark)
}

// BackfillAsset backfills one asset. A repeat answers 200 with the existing mark and already_backfilled=true.
func (b *IPBackfillHandler) BackfillAsset(w http.ResponseWriter, r *http.Request) {
	var req domain.BackfillIPAssetRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	a, who, ok := b.guard(w, r, actionIPUpdate)
	if !ok {
		return
	}
	mark, created, err := b.backfill.BackfillIPAsset(r.Context(), a.AssetID, req.Reason, b.today(), auditOf(r, who))
	if err != nil {
		b.writeIPErr(w, "failed to backfill the IP asset", err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, map[string]interface{}{"mark": mark, "already_backfilled": !created})
}

// BackfillEntity backfills a batch of the entity's unmarked assets in the caller's tenant.
func (b *IPBackfillHandler) BackfillEntity(w http.ResponseWriter, r *http.Request) {
	var req domain.BackfillIPAssetsRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	who, ok := b.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := b.authz.CheckAllowed(r.Context(), who, req.LegalEntityID, actionIPUpdate); err != nil {
		b.writeAuthzErr(w, err)
		return
	}
	res, err := b.backfill.BackfillIPAssets(r.Context(), req, b.today(), auditOf(r, who))
	if err != nil {
		b.writeIPErr(w, "failed to backfill IP assets", err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// GetMark returns what the backfill did to the asset, or 404 when it has not been backfilled.
func (b *IPBackfillHandler) GetMark(w http.ResponseWriter, r *http.Request) {
	a, _, ok := b.guard(w, r, actionIPRead)
	if !ok {
		return
	}
	m, err := b.backfill.GetIPBackfillMark(r.Context(), a.AssetID)
	if err != nil {
		b.writeIPErr(w, "failed to read the backfill mark", err)
		return
	}
	if m == nil {
		writeCoded(w, http.StatusNotFound, "not_backfilled", "this asset has not been backfilled")
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// Status reports how many of the entity's assets are backfilled.
func (b *IPBackfillHandler) Status(w http.ResponseWriter, r *http.Request) {
	who, ok := b.requirePrincipal(w, r)
	if !ok {
		return
	}
	entity := r.URL.Query().Get("legal_entity_id")
	if entity == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if err := b.authz.CheckAllowed(r.Context(), who, entity, actionIPRead); err != nil {
		b.writeAuthzErr(w, err)
		return
	}
	st, err := b.backfill.IPBackfillStatus(r.Context(), entity)
	if err != nil {
		b.writeIPErr(w, "failed to read the backfill status", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}
