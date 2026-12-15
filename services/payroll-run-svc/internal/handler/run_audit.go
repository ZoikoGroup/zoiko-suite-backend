package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/payroll-run-svc/internal/domain"
	"zoiko.io/payroll-run-svc/internal/store"
)

// RunAuditStore is the read-only surface the run audit trail needs.
type RunAuditStore interface {
	GetPayrollRun(ctx context.Context, id string) (*domain.PayrollRun, error)
	ListPayrollRunRefs(ctx context.Context, f store.RunRefFilter) ([]domain.PayrollRunRef, error)
	GetPayrollResultByRef(ctx context.Context, runRefID string) (*domain.PayrollResult, error)
	ListRunAuditTrail(ctx context.Context, objectIDs []string, limit int) ([]store.RunAuditEntry, error)
}

type RunAuditHandler struct {
	store RunAuditStore
	authz AuthZClient
	log   *zap.Logger
}

func NewRunAudit(st RunAuditStore, authz AuthZClient, log *zap.Logger) *RunAuditHandler {
	return &RunAuditHandler{store: st, authz: authz, log: log}
}

func RegisterRunAuditRoutes(r chi.Router, h *RunAuditHandler) {
	r.Get("/v1/payroll/runs/{run_id}/audit-trail", h.Get)
}

// RunAuditTrail is the recorded history of one run. It lists what was recorded
// and says what it does not cover; it never fills a gap.
type RunAuditTrail struct {
	PayrollRunID string                `json:"payroll_run_id"`
	Entries      []store.RunAuditEntry `json:"entries"`
	// Truncated is true when more entries exist than were returned.
	Truncated bool   `json:"truncated"`
	Note      string `json:"note"`
}

const runAuditLimit = 500

func (h *RunAuditHandler) Get(w http.ResponseWriter, r *http.Request) {
	principal := strings.TrimSpace(r.Header.Get("X-Principal-Id"))
	if principal == "" {
		writeError(w, http.StatusUnauthorized, "identity_missing", string(domain.ErrIdentityMissing))
		return
	}
	runID := chi.URLParam(r, "run_id")
	if _, err := uuid.Parse(runID); err != nil {
		writeError(w, http.StatusBadRequest, "validation_failed", "run_id must be a UUID")
		return
	}
	run, err := h.store.GetPayrollRun(r.Context(), runID)
	if errors.Is(err, domain.ErrPayrollRunNotFound) {
		writeError(w, http.StatusNotFound, "run_not_found", "")
		return
	}
	if err != nil {
		h.log.Error("run audit: load run", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "payroll store unavailable")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principal, run.LegalEntityID, actionRunView); err != nil {
		if errors.Is(err, domain.ErrAuthorizationDenied) {
			writeError(w, http.StatusForbidden, "forbidden", err.Error())
		} else {
			writeError(w, http.StatusServiceUnavailable, "authz_unavailable", err.Error())
		}
		return
	}

	ids := []string{run.RunID}
	refs, err := h.store.ListPayrollRunRefs(r.Context(), store.RunRefFilter{PayrollRunID: run.RunID})
	if err != nil {
		h.log.Error("run audit: list run refs", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "payroll store unavailable")
		return
	}
	// The outbox keys each record by its own object: the run, the run reference, the
	// source run ("<source>|<run>", for the result received/accepted events) and the
	// payroll result (accounting, liabilities, payments, reconciliation).
	seen := map[string]bool{run.RunID: true}
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, ref := range refs {
		add(ref.RunRefID)
		if ref.SourceSystemID != "" && ref.SourceRunID != "" {
			add(ref.SourceSystemID + "|" + ref.SourceRunID)
		}
		res, rerr := h.store.GetPayrollResultByRef(r.Context(), ref.RunRefID)
		if rerr == nil && res != nil {
			add(res.ResultID)
		} else if rerr != nil && !errors.Is(rerr, domain.ErrResultNotFound) {
			h.log.Error("run audit: load result", zap.Error(rerr))
			writeError(w, http.StatusServiceUnavailable, "store_unavailable", "payroll store unavailable")
			return
		}
	}

	entries, err := h.store.ListRunAuditTrail(r.Context(), ids, runAuditLimit+1)
	if err != nil {
		h.log.Error("run audit: list trail", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "payroll audit store unavailable")
		return
	}
	truncated := len(entries) > runAuditLimit
	if truncated {
		entries = entries[:runAuditLimit]
	}
	writeJSON(w, http.StatusOK, RunAuditTrail{
		PayrollRunID: run.RunID, Entries: entries, Truncated: truncated,
		Note: "Events recorded for the run and its payroll result, in the order recorded. It covers the run, its payroll result and everything recorded against that result (accounting, liabilities, payments, reconciliation). Records of shared setup (trust profiles, rule manifests) are not included.",
	})
}
