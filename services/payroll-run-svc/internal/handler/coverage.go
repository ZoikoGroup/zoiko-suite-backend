package handler

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/payroll-run-svc/internal/domain"
	"zoiko.io/payroll-run-svc/internal/store"
)

// CoverageStore is the read-only surface the coverage register needs.
type CoverageStore interface {
	ListCoverage(ctx context.Context, asOf string) ([]store.CoverageRow, error)
}

type CoverageHandler struct {
	store CoverageStore
	authz AuthZClient
	log   *zap.Logger
	now   func() time.Time
}

func NewCoverage(st CoverageStore, authz AuthZClient, log *zap.Logger) *CoverageHandler {
	return &CoverageHandler{store: st, authz: authz, log: log, now: time.Now}
}

func RegisterCoverageRoutes(r chi.Router, h *CoverageHandler) {
	r.Get("/v1/payroll/coverage", h.Get)
}

// CoverageEntry adds the verdict. Covered means a rule manifest is in force today;
// it does not claim the manifest is complete or that filings are supported.
type CoverageEntry struct {
	store.CoverageRow
	Covered bool   `json:"covered"`
	Status  string `json:"status"`
}

type Coverage struct {
	AsOf    string          `json:"as_of"`
	Entries []CoverageEntry `json:"entries"`
	Note    string          `json:"note"`
}

func (h *CoverageHandler) Get(w http.ResponseWriter, r *http.Request) {
	principal := strings.TrimSpace(r.Header.Get("X-Principal-Id"))
	if principal == "" {
		writeError(w, http.StatusUnauthorized, "identity_missing", string(domain.ErrIdentityMissing))
		return
	}
	entity := strings.TrimSpace(r.Header.Get("X-Legal-Entity-Id"))
	if entity == "" {
		writeError(w, http.StatusBadRequest, "validation_failed", "X-Legal-Entity-Id is required")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principal, entity, actionRunView); err != nil {
		if errors.Is(err, domain.ErrAuthorizationDenied) {
			writeError(w, http.StatusForbidden, "forbidden", err.Error())
		} else {
			writeError(w, http.StatusServiceUnavailable, "authz_unavailable", err.Error())
		}
		return
	}
	asOf := h.now().UTC().Format("2006-01-02")
	rows, err := h.store.ListCoverage(r.Context(), asOf)
	if err != nil {
		if errors.Is(err, domain.ErrIdentityMissing) {
			writeError(w, http.StatusUnauthorized, "identity_missing", string(domain.ErrIdentityMissing))
			return
		}
		h.log.Error("coverage: list", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "payroll store unavailable")
		return
	}
	entries := make([]CoverageEntry, 0, len(rows))
	for _, row := range rows {
		e := CoverageEntry{CoverageRow: row}
		switch {
		case row.EffectiveManifests > 0:
			e.Covered, e.Status = true, "A rule manifest is in force."
		case row.ManifestCount > 0:
			e.Status = "Manifests are registered but none is in force today."
		default:
			e.Status = "Runs exist but no rule manifest is registered."
		}
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].JurisdictionID < entries[j].JurisdictionID })
	writeJSON(w, http.StatusOK, Coverage{
		AsOf: asOf, Entries: entries,
		Note: "Derived from registered rule manifests and existing runs. It does not list countries that have neither, and covered does not mean statutory filings are supported.",
	})
}
