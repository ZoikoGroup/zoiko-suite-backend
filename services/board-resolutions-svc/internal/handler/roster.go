package handler

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/go-chi/chi/v5"

	"zoiko.io/board-resolutions-svc/internal/domain"
	"zoiko.io/board-resolutions-svc/internal/registerclient"
)

// actionResolutionRosterSync gates reading the registers into a resolution's roster snapshots, and reading them back.
const actionResolutionRosterSync = "RESOLUTION_ROSTER_SYNC"

// RegisterClient reads the voter population from the director and shareholder registers (corporate-actions-svc).
// Implementations must fail closed and never fabricate a population. nil on the Handler means no register is
// configured (CORPORATE_ACTIONS_URL unset).
type RegisterClient interface {
	FetchRoster(ctx context.Context, tenantID, principalID, legalEntityID, correlationID, asOf string, include []string) (*registerclient.Result, error)
}

// WithRegister wires in the register client. Optional: without it roster-sync answers NOT_CONFIGURED and every roster
// stays caller-asserted (UNVERIFIED).
func (h *Handler) WithRegister(c RegisterClient) *Handler {
	h.register = c
	return h
}

func registerRosterRoutes(r chi.Router, h *Handler) {
	r.Post("/{id}/roster-sync", h.SyncRoster)
	r.Get("/{id}/roster-snapshots", h.ListRosterSnapshots)
}

// SyncRoster reads the entity's directors and/or voting holders from the registers as of a date and appends the
// result to the resolution's roster snapshots with its provenance. It changes nothing about the resolution itself:
// OpenVoting is what freezes a snapshot (roster_snapshot_id) as the voter population.
//
//	NOT_CONFIGURED  no register is wired in; 200, nothing recorded.
//	REGISTER        the register answered; 201, snapshot recorded and roster_synced emitted.
//	NOT_CHECKED     the register could not be read or trusted; 503, the failed attempt is recorded (no entries) and
//	                can never be used to open voting.
func (h *Handler) SyncRoster(w http.ResponseWriter, r *http.Request) {
	id, principalID, tenantID, existing, ok := h.loadAndAuthorize(w, r, actionResolutionRosterSync)
	if !ok {
		return
	}
	var req domain.RosterSyncRequest
	if r.ContentLength != 0 {
		if !decodeJSON(w, r, &req) {
			return
		}
	}
	include, err := domain.NormalizeInclude(req.Include)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	asOf := req.AsOf
	if asOf == "" {
		asOf = time.Now().UTC().Format("2006-01-02")
	} else if _, perr := time.Parse("2006-01-02", asOf); perr != nil {
		writeError(w, http.StatusBadRequest, "as_of must be YYYY-MM-DD")
		return
	}
	if existing.Status != domain.ResolutionStatusDraft && existing.Status != domain.ResolutionStatusProposed {
		writeError(w, http.StatusConflict, domain.ErrRosterSyncNotAllowed.Error())
		return
	}
	if h.register == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"status": domain.MarkerNotConfigured, "resolution_id": id, "roster_verification": domain.MarkerUnverified,
			"message": "no register is configured (CORPORATE_ACTIONS_URL unset); a roster supplied at open-voting stays UNVERIFIED",
		})
		return
	}

	corr := r.Header.Get("X-Correlation-ID")
	snap := &domain.RosterSnapshot{Include: include, AsOf: asOf, FetchedBy: principalID, Entries: []domain.RosterEntry{}}
	res, ferr := h.register.FetchRoster(r.Context(), tenantID, principalID, existing.LegalEntityID, corr, asOf, include)
	if ferr != nil {
		snap.Status = domain.RosterStatusNotChecked
		snap.FailureReason = "register could not be read"
		if errors.Is(ferr, registerclient.ErrRegisterUnavailable) {
			snap.FailureReason = ferr.Error()
		}
		if err := h.store.RecordRosterSnapshot(r.Context(), id, snap); err != nil {
			h.writeStoreErr(w, "failed to record roster snapshot", err)
			return
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{
			"error": "register unavailable: roster NOT_CHECKED", "status": domain.MarkerNotChecked, "snapshot": snap,
		})
		return
	}

	entries := res.Entries
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].VoterID != entries[j].VoterID {
			return entries[i].VoterID < entries[j].VoterID
		}
		if entries[i].Capacity != entries[j].Capacity {
			return entries[i].Capacity < entries[j].Capacity
		}
		return entries[i].SourceRef < entries[j].SourceRef
	})
	snap.Status = domain.RosterStatusRegister
	snap.Entries = entries
	snap.SourceHash = res.SourceHash
	snap.SourceVersion = res.SourceVersion
	snap.RosterHash = domain.HashEntries(entries)
	// The payload reads the snapshot the store has just written (its id is minted in the write).
	h.stage(r.Context(), "resolution.roster_synced", id, tenantID, existing.LegalEntityID, principalID, corr,
		func(any) (any, bool) {
			return map[string]interface{}{
				"resolution_id": id, "snapshot_id": snap.SnapshotID, "as_of": snap.AsOf, "include": snap.Include,
				"voter_count": len(snap.VoterIDs()), "roster_hash": snap.RosterHash, "source_hash": snap.SourceHash,
				"fetched_at": snap.FetchedAt, "identity_mapping": snap.IdentityMapping,
			}, true
		})
	if err := h.store.RecordRosterSnapshot(r.Context(), id, snap); err != nil {
		h.writeStoreErr(w, "failed to record roster snapshot", err)
		return
	}
	h.settle(r.Context(), snap)
	writeJSON(w, http.StatusCreated, map[string]interface{}{"status": domain.RosterStatusRegister, "snapshot": snap})
}

// ListRosterSnapshots returns every roster snapshot attempt for the resolution, oldest first.
func (h *Handler) ListRosterSnapshots(w http.ResponseWriter, r *http.Request) {
	id, _, _, _, ok := h.loadAndAuthorize(w, r, actionResolutionRosterSync)
	if !ok {
		return
	}
	snaps, err := h.store.ListRosterSnapshots(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to list roster snapshots", err)
		return
	}
	if snaps == nil {
		snaps = []domain.RosterSnapshot{}
	}
	status := domain.MarkerNotConfigured
	if h.register != nil {
		status = "CONFIGURED"
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"register": status, "snapshots": snaps})
}
