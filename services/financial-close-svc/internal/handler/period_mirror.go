package handler

// REF-05 cutover, phase 1: the workflow-ref provenance endpoint REF-05 calls
// back, the best-effort dual-write mirror hooks, and the admin replay endpoint.
// financial-close-svc stays authoritative; see internal/periodmirror.

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/domain"
	"zoiko.io/financial-close-svc/internal/periodmirror"
)

// WorkflowRefReader is the read side of close_workflow_refs. It is a separate
// interface (not part of Store) so adding it does not widen the contract every
// Store implementation must satisfy.
type WorkflowRefReader interface {
	GetWorkflowRef(ctx context.Context, refID string) (*domain.WorkflowRef, error)
}

// PeriodMirror is the REF-05 dual-write. Implemented by *periodmirror.Mirror.
// Every method is best-effort: it never returns an error and never panics the
// caller's operation; failures are logged and counted inside.
type PeriodMirror interface {
	Enabled() bool
	Authoritative() bool
	ReopenLimit() time.Duration
	MirrorLock(ctx context.Context, req periodmirror.Request) []domain.MirrorActionResult
	MirrorSoftClose(ctx context.Context, req periodmirror.Request) []domain.MirrorActionResult
	MirrorReopen(ctx context.Context, req periodmirror.Request) []domain.MirrorActionResult
	Fail(command, reason string) domain.MirrorActionResult
}

// SetWorkflowRefs wires the provenance endpoint: refs is where rows are read
// from, callers are the X-Workload-Id values allowed to read them. With no
// callers every request is refused (fail closed).
func (h *Handler) SetWorkflowRefs(refs WorkflowRefReader, callers []string) *Handler {
	h.workflowRefs = refs
	h.workflowRefCallers = make(map[string]struct{}, len(callers))
	for _, c := range callers {
		if c != "" {
			h.workflowRefCallers[c] = struct{}{}
		}
	}
	return h
}

// SetPeriodMirror wires the REF-05 mirror. nil (the default) means no mirroring.
func (h *Handler) SetPeriodMirror(m PeriodMirror) *Handler {
	h.mirror = m
	return h
}

func (h *Handler) mirrorOn() bool { return h.mirror != nil && h.mirror.Enabled() }

// ── GET /v1/close/workflow-refs/{ref} ───────────────────────────────────────────
//
// The contract accounting-period-svc codes against. Read-only; no side effects.
//
//	tenant:  X-Tenant-Id (401 if absent)
//	caller:  X-Workload-Id must be in WORKFLOW_REF_CALLERS (403 otherwise)
//	200:     {"workflow_ref","period_key","legal_entity_id","command","status","control_snapshot_ref"}
//	404:     unknown ref, malformed ref, or another tenant ref -- indistinguishable
//
// Only a row whose status is APPROVED is ever reported as "APPROVED".
func (h *Handler) GetWorkflowRef(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	caller := r.Header.Get("X-Workload-Id")
	if _, allowed := h.workflowRefCallers[caller]; caller == "" || !allowed {
		writeError(w, http.StatusForbidden, "caller_not_allowed", "this workload may not read workflow refs")
		return
	}
	if h.workflowRefs == nil {
		writeError(w, http.StatusServiceUnavailable, "workflow_refs_unavailable", "")
		return
	}
	wr, err := h.workflowRefs.GetWorkflowRef(r.Context(), chi.URLParam(r, "ref"))
	switch {
	case err == nil && wr.TenantID == tenantID:
		writeJSON(w, http.StatusOK, domain.WorkflowRefResponse{
			WorkflowRef:        wr.RefID,
			PeriodKey:          wr.PeriodKey,
			LegalEntityID:      wr.LegalEntityID,
			Command:            wr.Command,
			Status:             wr.Status,
			ControlSnapshotRef: wr.ControlSnapshotRef,
		})
	case err == nil, errors.Is(err, domain.ErrWorkflowRefNotFound):
		writeError(w, http.StatusNotFound, "workflow_ref_not_found", "")
	default:
		h.writeStoreErr(w, err, "workflow_ref_not_found")
	}
}

// ── mirror hooks ────────────────────────────────────────────────────────────────

// periodAuthority reports REF-05 phase 3: REF-05 decides, and the local transition follows it.
func (h *Handler) periodAuthority() bool { return h.mirror != nil && h.mirror.Authoritative() }

// commandAuthority runs one REF-05 operation in authoritative mode and returns its verdict. A panic
// is a refusal to decide, never an acceptance.
func (h *Handler) commandAuthority(op func() []domain.MirrorActionResult) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			h.log.Error("REF-05 period authority call panicked; the period command is refused", zap.Any("panic", rec))
			err = &periodmirror.AuthorityError{Command: "period command", Reason: "internal_error", Unavailable: true}
		}
	}()
	return periodmirror.Verdict(op())
}

// writeAuthorityErr answers 409 when REF-05 refused the command and 503 when it could not be asked.
func writeAuthorityErr(w http.ResponseWriter, err error) {
	var ae *periodmirror.AuthorityError
	if errors.As(err, &ae) && !ae.Unavailable {
		writeError(w, http.StatusConflict, "period_authority_refused", ae.Error())
		return
	}
	writeError(w, http.StatusServiceUnavailable, "period_authority_unavailable", err.Error())
}

// authoritySoftClose commands REF-05's SOFT_CLOSE before the local soft close, as the soft-closer.
func (h *Handler) authoritySoftClose(ctx context.Context, tenantID, correlationID, principalID string, fp *domain.FiscalPeriod) error {
	return h.commandAuthority(func() []domain.MirrorActionResult {
		return h.mirror.MirrorSoftClose(ctx, periodmirror.Request{
			TenantID: tenantID, CorrelationID: correlationID, Principal: principalID, Period: *fp,
			SoftClosePrincipal: principalID, EvidenceDocumentID: derefString(fp.EvidenceDocumentID),
		})
	})
}

// authorityLock commands REF-05's HARD_CLOSE (or RECLOSE) before the local close. Any SOFT_CLOSE still
// missing there is sent as the recorded soft-closer.
func (h *Handler) authorityLock(ctx context.Context, tenantID, correlationID, principalID string, fp *domain.FiscalPeriod, evidenceDocID string, blockingIssues []string) error {
	return h.commandAuthority(func() []domain.MirrorActionResult {
		return h.mirror.MirrorLock(ctx, periodmirror.Request{
			TenantID: tenantID, CorrelationID: correlationID, Principal: principalID, Period: *fp,
			SoftClosePrincipal: h.recordedPrincipal(ctx, fp.FiscalPeriodID, domain.PeriodSoftClose),
			EvidenceDocumentID: evidenceDocID,
			Readiness:          &periodmirror.ReadinessSnapshot{IsReady: len(blockingIssues) == 0, BlockingIssues: blockingIssues},
		})
	})
}

// authorityReopen commands REF-05's AUTHORIZE_REOPEN before the local approval, expiring when the
// approved local reopen does.
func (h *Handler) authorityReopen(ctx context.Context, tenantID, correlationID, principalID string, fp domain.FiscalPeriod, reason string, until time.Time) error {
	return h.commandAuthority(func() []domain.MirrorActionResult {
		return h.mirror.MirrorReopen(ctx, periodmirror.Request{
			TenantID: tenantID, CorrelationID: correlationID, Principal: principalID, Period: fp,
			EvidenceDocumentID: derefString(fp.EvidenceDocumentID), Reason: reason, ReopenUntil: &until,
		})
	})
}

// mirrorLock runs after a successful local lock. It cannot fail the lock.
func (h *Handler) mirrorLock(ctx context.Context, tenantID, correlationID, principalID string, fp *domain.FiscalPeriod, evidenceDocID string, blockingIssues []string) {
	if !h.mirrorOn() || h.periodAuthority() {
		return
	}
	defer h.recoverMirror()
	h.mirror.MirrorLock(ctx, periodmirror.Request{
		TenantID: tenantID, CorrelationID: correlationID, Principal: principalID, Period: *fp,
		SoftClosePrincipal: h.recordedPrincipal(ctx, fp.FiscalPeriodID, domain.PeriodSoftClose),
		EvidenceDocumentID: evidenceDocID,
		Readiness:          &periodmirror.ReadinessSnapshot{IsReady: len(blockingIssues) == 0, BlockingIssues: blockingIssues},
	})
}

// mirrorSoftClose runs after a successful local soft close, as the human who soft-closed.
// It cannot fail the soft close.
func (h *Handler) mirrorSoftClose(ctx context.Context, tenantID, correlationID, principalID string, fp *domain.FiscalPeriod) {
	if !h.mirrorOn() || h.periodAuthority() || fp == nil {
		return
	}
	defer h.recoverMirror()
	h.mirror.MirrorSoftClose(ctx, periodmirror.Request{
		TenantID: tenantID, CorrelationID: correlationID, Principal: principalID, Period: *fp,
		SoftClosePrincipal: principalID, EvidenceDocumentID: derefString(fp.EvidenceDocumentID),
		Readiness: nil, // soft close evaluates no readiness; the snapshot records null rather than a claim
	})
}

// recordedPrincipal is who last moved the period into toState, or "" when unknown.
func (h *Handler) recordedPrincipal(ctx context.Context, fiscalPeriodID, toState string) string {
	p, err := h.store.GetLatestTransitionPrincipal(ctx, fiscalPeriodID, toState)
	if err != nil {
		h.log.Warn("REF-05 mirror: could not read the recorded transition principal", zap.String("to_state", toState), zap.Error(err))
		return ""
	}
	return p
}

// mirrorReopen runs after a successful local reopen approval, expiring with the approved window.
// It cannot fail the reopen.
func (h *Handler) mirrorReopen(ctx context.Context, tenantID, correlationID, principalID string, fp domain.FiscalPeriod, evidenceDocID, reason string, until time.Time) {
	if !h.mirrorOn() || h.periodAuthority() {
		return
	}
	defer h.recoverMirror()
	h.mirror.MirrorReopen(ctx, periodmirror.Request{
		TenantID: tenantID, CorrelationID: correlationID, Principal: principalID, Period: fp,
		EvidenceDocumentID: evidenceDocID, Reason: reason, ReopenUntil: &until,
	})
}

// authorityReopenLimit is the longest reopen the period authority will grant, or 0 when this service decides.
func (h *Handler) authorityReopenLimit() time.Duration {
	if !h.periodAuthority() {
		return 0
	}
	return h.mirror.ReopenLimit()
}

// recoverMirror is the last line of the "never fails the local operation" rule.
func (h *Handler) recoverMirror() {
	if rec := recover(); rec != nil {
		h.log.Error("REF-05 period mirror panicked; the local operation is unaffected", zap.Any("panic", rec))
	}
}

// ── POST /v1/close/periods/{id}:mirror-to-period-service ───────────────────────
//
// Admin replay: re-drives the REF-05 mirror for the CURRENT legacy state of one
// fiscal period (OPEN => no-op, CLOSED => soft-close step, LOCKED => soft + hard).
// Used by the backfill tool. Idempotent: REF-05 own state decides each step, so
// a step already applied is reported "skipped". The caller is the human principal
// of the hard-close step. Authorised like LockPeriod (PERIOD_CLOSE_INITIATE).
//
// 200 always carries per-action outcomes (applied|skipped|failed); a "failed"
// action does NOT change the HTTP status -- the caller must inspect the actions.
func (h *Handler) MirrorPeriodToPeriodService(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	correlationID := r.Header.Get("X-Correlation-ID")
	if correlationID == "" {
		correlationID = uuid.NewString()
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if r.Header.Get("Idempotency-Key") == "" {
		writeError(w, http.StatusBadRequest, "idempotency_key_required", "Idempotency-Key is required")
		return
	}
	if !h.mirrorOn() {
		writeError(w, http.StatusConflict, "period_mirror_disabled", "PERIOD_SERVICE_MIRROR is off")
		return
	}
	fp, err := h.store.GetFiscalPeriod(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, err, "period_not_found")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, fp.LegalEntityID, actionCloseInitiate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	resp := domain.MirrorReplayResponse{FiscalPeriodID: fp.FiscalPeriodID, LegacyState: fp.CloseStatus, Actions: []domain.MirrorActionResult{}}
	// close_status holds the ACC-14 state; CLOSED/LOCKED are rows written before the state machine.
	hard := false
	switch fp.CloseStatus {
	case domain.PeriodOpen:
		writeJSON(w, http.StatusOK, resp)
		return
	case domain.PeriodSoftClose, domain.PeriodCloseReview, "CLOSED": // legacy CLOSED was a soft close
	case domain.PeriodHardClosed, domain.PeriodReclosed, "LOCKED":
		hard = true
	case domain.PeriodAuthorizedReopen:
		writeError(w, http.StatusUnprocessableEntity, "replay_unsupported_state",
			"an authorized reopen is not replayed; reclose the period, then replay")
		return
	default:
		writeError(w, http.StatusUnprocessableEntity, "unknown_period_state", fp.CloseStatus)
		return
	}

	// The readiness snapshot of a replay is computed now, as of the replay.
	issues, _, err := h.checkReadiness(r.Context(), tenantID, principalID, fp, nil)
	if err != nil {
		h.log.Error("mirror replay: readiness could not be computed", zap.String("period_id", id), zap.Error(err))
		resp.Actions = append(resp.Actions, h.mirror.Fail(domain.WorkflowCmdSoftClose, periodmirror.ReasonReadinessUnavail))
		writeJSON(w, http.StatusOK, resp)
		return
	}
	// Each step is attributed to whoever performed it in ACC-14, not to the operator replaying it;
	// the replaying principal stands in only for pre-state-machine rows with no recorded certifier.
	certifier := h.recordedPrincipal(r.Context(), fp.FiscalPeriodID, domain.PeriodHardClosed)
	if fp.CloseStatus == domain.PeriodReclosed {
		certifier = h.recordedPrincipal(r.Context(), fp.FiscalPeriodID, domain.PeriodReclosed)
	}
	if certifier == "" {
		certifier = principalID
	}
	req := periodmirror.Request{
		TenantID: tenantID, CorrelationID: correlationID, Principal: certifier, Period: *fp,
		SoftClosePrincipal: h.recordedPrincipal(r.Context(), fp.FiscalPeriodID, domain.PeriodSoftClose),
		EvidenceDocumentID: derefString(fp.EvidenceDocumentID), Replay: true,
		Readiness: &periodmirror.ReadinessSnapshot{IsReady: len(issues) == 0, BlockingIssues: issues},
	}
	if hard {
		resp.Actions = h.mirror.MirrorLock(r.Context(), req)
	} else {
		resp.Actions = h.mirror.MirrorSoftClose(r.Context(), req)
	}
	if resp.Actions == nil {
		resp.Actions = []domain.MirrorActionResult{}
	}
	writeJSON(w, http.StatusOK, resp)
}
