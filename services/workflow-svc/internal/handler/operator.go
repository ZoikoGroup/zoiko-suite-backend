package handler

// Operator repair (WF-S24, R-001 §4.4) and emergency approval (WF-S25,
// R-001 §5.4), routed 28 Dec 2026. The store had both since 000026 with no
// route; see internal/store/operator_store.go for what each command does.
//
//	POST /v1/operator-actions                         ask for a repair (low-risk kinds run at once)
//	GET  /v1/operator-actions                         list (status, kind, workflow_instance_id, cursor)
//	GET  /v1/operator-actions/{id}                    read one
//	POST /v1/operator-actions/{id}/approve            second person approves and it runs
//	POST /v1/operator-actions/{id}/reject             turn it down (the requester withdraws)
//	GET  /v1/outbox/parked                            outbox rows whose delivery gave up
//	POST /v1/workflows/{id}/emergency-approve         decide the current stage under break-glass
//	GET  /v1/emergency-approvals[/{id}]               emergency approvals of the tenant
//
// Authorization: operator commands are administrative (WORKFLOW_ADMINISTER at
// the instance's legal entity; at the platform scope for an outbox event);
// lists are tenant-wide reads (WORKFLOW_READ, or WORKFLOW_ADMINISTER for the
// parked outbox). An emergency approval needs WORKFLOW_APPROVE granted THROUGH
// the named break-glass session: a standing grant alone is refused.

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/workflow-svc/internal/authz"
	"zoiko.io/workflow-svc/internal/domain"
)

const maxOperatorReason = 2000

type createOperatorActionRequest struct {
	Kind               string   `json:"kind"`
	WorkflowInstanceID *string  `json:"workflow_instance_id,omitempty"`
	OutboxEventID      *string  `json:"outbox_event_id,omitempty"`
	Reason             string   `json:"reason"`
	Scope              *string  `json:"scope,omitempty"`
	EvidenceRefs       []string `json:"evidence_refs,omitempty"`
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any, correlationID string) bool {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<16))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, r, http.StatusBadRequest, "invalid_body", "request body is not valid JSON for this command: "+err.Error(), correlationID, nil)
		return false
	}
	return true
}

func requireReason(w http.ResponseWriter, r *http.Request, reason, correlationID string) bool {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		writeError(w, r, http.StatusBadRequest, "reason_required", "an operator command needs a reason", correlationID, map[string]any{"field": "reason"})
		return false
	}
	if len(reason) > maxOperatorReason {
		writeError(w, r, http.StatusBadRequest, "reason_too_long", "reason is longer than 2000 characters", correlationID, map[string]any{"field": "reason"})
		return false
	}
	return true
}

// CreateOperatorAction handles POST /v1/operator-actions.
//
//	201 recorded (executed for a low-risk kind, PENDING for a high-risk one) · 200 replay
//	400 kind / target / reason · 401 · 403 not authorized · 404 workflow
//	409 nothing to repair (closed workflow, event not parked, no claimed item) · 503
func (h *Handler) CreateOperatorAction(w http.ResponseWriter, r *http.Request) {
	correlationID := r.Header.Get("X-Correlation-ID")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	var req createOperatorActionRequest
	if !decodeBody(w, r, &req, correlationID) {
		return
	}
	kind := domain.OperatorActionKind(strings.ToUpper(strings.TrimSpace(req.Kind)))
	if !kind.Valid() {
		writeError(w, r, http.StatusBadRequest, "invalid_kind", "kind must be one of RETRY_TIMER, RECOMPUTE_NEXT_ACTION, FORCE_ESCALATE, FORCE_EXPIRE, REQUEUE_PARKED_EVENT, RELEASE_CLAIM", correlationID, map[string]any{"field": "kind"})
		return
	}
	if !requireReason(w, r, req.Reason, correlationID) {
		return
	}

	var instance *domain.WorkflowInstance
	if kind.TargetsOutboxEvent() {
		if req.OutboxEventID == nil || !isValidUUID(*req.OutboxEventID) {
			writeError(w, r, http.StatusBadRequest, "outbox_event_id_required", "REQUEUE_PARKED_EVENT names the parked outbox event (UUID)", correlationID, map[string]any{"field": "outbox_event_id"})
			return
		}
		req.WorkflowInstanceID = nil
	} else {
		if req.WorkflowInstanceID == nil || !isValidUUID(*req.WorkflowInstanceID) {
			writeError(w, r, http.StatusBadRequest, "workflow_instance_id_required", string(kind)+" names the workflow instance (UUID)", correlationID, map[string]any{"field": "workflow_instance_id"})
			return
		}
		req.OutboxEventID = nil
		var err error
		if instance, err = h.store.FindWorkflowByID(r.Context(), *req.WorkflowInstanceID); err != nil {
			writeStoreErr(w, r, h.log, err, correlationID, "CreateOperatorAction")
			return
		}
	}
	authority, ok := h.authorizeLifecycleCommand(w, r, instance, principalID, actionWorkflowAdminister, correlationID, "CreateOperatorAction")
	if !ok {
		return
	}

	reason := strings.TrimSpace(req.Reason)
	meta := h.commandMeta(r, correlationID, "OPERATOR_ACTION", string(kind), derefString(req.WorkflowInstanceID), derefString(req.OutboxEventID),
		reason, derefString(req.Scope), strings.Join(req.EvidenceRefs, ","))
	oa, created, err := h.store.CreateOperatorAction(r.Context(), domain.CreateOperatorActionParams{
		WorkflowInstanceID: req.WorkflowInstanceID, OutboxEventID: req.OutboxEventID, Kind: kind, Reason: reason,
		Scope: req.Scope, EvidenceRefs: req.EvidenceRefs, ActorPrincipalID: principalID, Authority: authority, Meta: meta,
	})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "CreateOperatorAction")
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSONWithETag(w, r, status, oa, oa.RowVersion)
}

// ListOperatorActions handles GET /v1/operator-actions.
func (h *Handler) ListOperatorActions(w http.ResponseWriter, r *http.Request) {
	correlationID := r.Header.Get("X-Correlation-ID")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if !h.authorizeRead(w, r, nil, principalID, correlationID, "ListOperatorActions") {
		return
	}
	q := r.URL.Query()
	filter := domain.ListOperatorActionsFilter{TenantID: tenantScope, Limit: getIntQuery(r, "limit", 50)}
	if v := strings.TrimSpace(q.Get("workflow_instance_id")); v != "" {
		if !isValidUUID(v) {
			writeError(w, r, http.StatusBadRequest, "invalid_uuid", "workflow_instance_id must be a valid UUID", correlationID, nil)
			return
		}
		filter.WorkflowInstanceID = &v
	}
	if v := strings.ToUpper(strings.TrimSpace(q.Get("status"))); v != "" {
		switch domain.OperatorActionStatus(v) {
		case domain.OperatorActionStatusPending, domain.OperatorActionStatusApproved, domain.OperatorActionStatusRejected,
			domain.OperatorActionStatusExecuted, domain.OperatorActionStatusExpired:
			filter.Status = domain.OperatorActionStatus(v)
		default:
			writeError(w, r, http.StatusBadRequest, "invalid_status", "status is not an operator action status", correlationID, nil)
			return
		}
	}
	if v := strings.ToUpper(strings.TrimSpace(q.Get("kind"))); v != "" {
		if !domain.OperatorActionKind(v).Valid() {
			writeError(w, r, http.StatusBadRequest, "invalid_kind", "kind is not an operator action kind", correlationID, nil)
			return
		}
		filter.Kind = domain.OperatorActionKind(v)
	}
	if c := q.Get("cursor"); c != "" {
		cur, err := domain.DecodePaginationCursor(c)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, "invalid_cursor", "cursor is not valid", correlationID, nil)
			return
		}
		filter.Cursor = cur
	}
	items, next, err := h.store.ListOperatorActions(r.Context(), tenantScope, filter)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "ListOperatorActions")
		return
	}
	if items == nil {
		items = []*domain.OperatorAction{}
	}
	resp := map[string]any{"records": items}
	if next != nil {
		if s, err := domain.EncodePaginationCursor(next); err == nil {
			resp["next_cursor"] = s
		}
	}
	writeJSON(w, r, http.StatusOK, resp)
}

// GetOperatorAction handles GET /v1/operator-actions/{id}.
func (h *Handler) GetOperatorAction(w http.ResponseWriter, r *http.Request) {
	correlationID := r.Header.Get("X-Correlation-ID")
	id := chi.URLParam(r, "operator_action_id")
	if !isValidUUID(id) {
		writeError(w, r, http.StatusBadRequest, "invalid_uuid", "operator_action_id must be a valid UUID", correlationID, nil)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	if !h.authorizeRead(w, r, nil, principalID, correlationID, "GetOperatorAction") {
		return
	}
	oa, err := h.store.GetOperatorAction(r.Context(), id)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "GetOperatorAction")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, oa, oa.RowVersion)
}

// operatorDecisionTarget reads the action and its workflow (if any), so the
// decision is authorized at the right legal entity.
func (h *Handler) operatorDecisionTarget(w http.ResponseWriter, r *http.Request, correlationID, op string) (*domain.OperatorAction, *domain.WorkflowInstance, bool) {
	id := chi.URLParam(r, "operator_action_id")
	if !isValidUUID(id) {
		writeError(w, r, http.StatusBadRequest, "invalid_uuid", "operator_action_id must be a valid UUID", correlationID, nil)
		return nil, nil, false
	}
	oa, err := h.store.GetOperatorAction(r.Context(), id)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, op)
		return nil, nil, false
	}
	if r.Header.Get("If-Match") != "" && !requireIfMatch(w, r, oa.RowVersion) {
		return nil, nil, false
	}
	var instance *domain.WorkflowInstance
	if oa.WorkflowInstanceID != nil {
		if instance, err = h.store.FindWorkflowByID(r.Context(), *oa.WorkflowInstanceID); err != nil {
			writeStoreErr(w, r, h.log, err, correlationID, op)
			return nil, nil, false
		}
	}
	return oa, instance, true
}

// ApproveOperatorAction handles POST /v1/operator-actions/{id}/approve: the
// second person's approval of a high-risk action, which then runs.
//
//	200 executed (or this person's earlier approval replayed) · 403 requester / not authorized
//	409 not pending, or nothing left to repair · 412 stale If-Match
func (h *Handler) ApproveOperatorAction(w http.ResponseWriter, r *http.Request) {
	correlationID := r.Header.Get("X-Correlation-ID")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	oa, instance, ok := h.operatorDecisionTarget(w, r, correlationID, "ApproveOperatorAction")
	if !ok {
		return
	}
	if oa.RequestedBy == principalID {
		writeStoreErr(w, r, h.log, domain.ErrOperatorActionRequesterCannotApprove, correlationID, "ApproveOperatorAction")
		return
	}
	authority, ok := h.authorizeLifecycleCommand(w, r, instance, principalID, actionWorkflowAdminister, correlationID, "ApproveOperatorAction")
	if !ok {
		return
	}
	updated, _, err := h.store.ApproveOperatorAction(r.Context(), domain.ApproveOperatorActionParams{
		OperatorActionID: oa.OperatorActionID, ActorPrincipalID: principalID, Authority: authority,
		Meta: h.commandMeta(r, correlationID, "OPERATOR_APPROVE", oa.OperatorActionID),
	})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "ApproveOperatorAction")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, updated, updated.RowVersion)
}

type rejectOperatorActionRequest struct {
	Reason string `json:"reason"`
}

// RejectOperatorAction handles POST /v1/operator-actions/{id}/reject. The
// requester may withdraw their own request; anyone else needs the same
// authority approving it would need.
func (h *Handler) RejectOperatorAction(w http.ResponseWriter, r *http.Request) {
	correlationID := r.Header.Get("X-Correlation-ID")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	var req rejectOperatorActionRequest
	if !decodeBody(w, r, &req, correlationID) {
		return
	}
	if !requireReason(w, r, req.Reason, correlationID) {
		return
	}
	oa, instance, ok := h.operatorDecisionTarget(w, r, correlationID, "RejectOperatorAction")
	if !ok {
		return
	}
	if _, ok := h.authorizeLifecycleCommand(w, r, instance, principalID, actionWorkflowAdminister, correlationID, "RejectOperatorAction"); !ok {
		return
	}
	updated, _, err := h.store.RejectOperatorAction(r.Context(), domain.RejectOperatorActionParams{
		OperatorActionID: oa.OperatorActionID, ActorPrincipalID: principalID, Reason: strings.TrimSpace(req.Reason),
		Meta: h.commandMeta(r, correlationID, "OPERATOR_REJECT", oa.OperatorActionID, req.Reason),
	})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "RejectOperatorAction")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, updated, updated.RowVersion)
}

// ListParkedOutboxEvents handles GET /v1/outbox/parked.
func (h *Handler) ListParkedOutboxEvents(w http.ResponseWriter, r *http.Request) {
	correlationID := r.Header.Get("X-Correlation-ID")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	if _, ok := h.authorizeLifecycleCommand(w, r, nil, principalID, actionWorkflowAdminister, correlationID, "ListParkedOutboxEvents"); !ok {
		return
	}
	events, err := h.store.ListParkedOutboxEvents(r.Context(), getIntQuery(r, "limit", 50))
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "ListParkedOutboxEvents")
		return
	}
	if events == nil {
		events = []*domain.ParkedOutboxEvent{}
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"records": events})
}

type emergencyApproveRequest struct {
	BreakGlassSessionID string   `json:"break_glass_session_id"`
	ReasonCode          string   `json:"reason_code"`
	Rationale           string   `json:"rationale"`
	Conditions          []string `json:"conditions"`
	IncidentRef         *string  `json:"incident_ref,omitempty"`
	Scope               *string  `json:"scope,omitempty"`
	MaxImpact           *string  `json:"max_impact,omitempty"`
}

// EmergencyApprove handles POST /v1/workflows/{id}/emergency-approve.
//
// The break-glass session comes in the body or X-Break-Glass-Session-Id.
// authorization-svc must grant WORKFLOW_APPROVE through that session (basis
// "break_glass:session=<id>:…"); a standing grant alone is refused, and so is
// an ended or unapproved session. The initiator, a service account and a
// person who decided another stage are refused as for any approval.
//
//	200 stage decided (the response has the approval, the workflow, and the review work item id)
//	400 · 401 · 403 not human / initiator / no break-glass basis · 404
//	409 not open, definition does not allow it, nothing to bypass, already decided · 503
func (h *Handler) EmergencyApprove(w http.ResponseWriter, r *http.Request) {
	correlationID := r.Header.Get("X-Correlation-ID")
	id := chi.URLParam(r, "workflow_instance_id")
	if !isValidUUID(id) {
		writeError(w, r, http.StatusBadRequest, "invalid_uuid", "workflow_instance_id must be a valid UUID", correlationID, nil)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	var req emergencyApproveRequest
	if !decodeBody(w, r, &req, correlationID) {
		return
	}
	session := strings.TrimSpace(req.BreakGlassSessionID)
	if session == "" {
		session = strings.TrimSpace(r.Header.Get("X-Break-Glass-Session-Id"))
	}
	if session == "" || !isValidUUID(session) {
		writeError(w, r, http.StatusBadRequest, "break_glass_session_required", "an emergency approval is made under a live break-glass session: send its id", correlationID, map[string]any{"field": "break_glass_session_id"})
		return
	}
	reasonCode := strings.ToUpper(strings.TrimSpace(req.ReasonCode))
	if reasonCode == "" {
		writeError(w, r, http.StatusBadRequest, "reason_code_required", "reason_code is required", correlationID, map[string]any{"field": "reason_code"})
		return
	}
	if strings.TrimSpace(req.Rationale) == "" {
		writeError(w, r, http.StatusBadRequest, "rationale_required", domain.ErrRationaleRequired.Error(), correlationID, map[string]any{"field": "rationale"})
		return
	}
	var conditions []domain.EmergencyCondition
	seen := map[domain.EmergencyCondition]bool{}
	for _, c := range req.Conditions {
		cond := domain.EmergencyCondition(strings.ToUpper(strings.TrimSpace(c)))
		if cond != domain.EmergencyConditionQuorum && cond != domain.EmergencyConditionTiming {
			writeError(w, r, http.StatusBadRequest, "invalid_condition", "conditions may only name QUORUM and TIMING", correlationID, map[string]any{"field": "conditions"})
			return
		}
		if !seen[cond] {
			seen[cond] = true
			conditions = append(conditions, cond)
		}
	}
	if len(conditions) == 0 {
		writeError(w, r, http.StatusBadRequest, "conditions_required", "name what the emergency bypasses: QUORUM and/or TIMING", correlationID, map[string]any{"field": "conditions"})
		return
	}
	if h.refuseNonHumanApprover(w, r, principalID) {
		return
	}

	instance, err := h.store.FindWorkflowByID(r.Context(), id)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "EmergencyApprove")
		return
	}
	if r.Header.Get("If-Match") != "" && !requireIfMatch(w, r, instance.RowVersion) {
		return
	}
	if principalID == instance.InitiatedBy {
		writeStoreErr(w, r, h.log, domain.ErrSelfApprovalNotAllowed, correlationID, "EmergencyApprove")
		return
	}

	authority, err := h.authz.CheckEmergency(r.Context(), principalID, instance.LegalEntityID, authz.ApprovalAction, instance.InitiatedBy, session,
		map[string]string{authz.AttrWorkflowType: instance.WorkflowType, "emergency": "true"})
	switch {
	case err == nil:
	case errors.Is(err, domain.ErrAuthorizationDenied):
		writeError(w, r, http.StatusForbidden, "authorization_denied", "principal is not authorized to approve this workflow, with or without the break-glass session", correlationID, map[string]any{"action_type": authz.ApprovalAction})
		return
	default:
		h.log.Error("EmergencyApprove: authorization-svc unavailable — failing closed", zap.String("correlation_id", correlationID), zap.Error(err))
		writeError(w, r, http.StatusServiceUnavailable, "authorization_service_unavailable", "authorization service unavailable", correlationID, map[string]any{"retryable": true})
		return
	}
	if !authz.BreakGlassBasis(authority.Basis, session) {
		writeError(w, r, http.StatusForbidden, "break_glass_session_required",
			"the approval was not granted through that break-glass session: an emergency approval is honoured only under a live, approved session that covers WORKFLOW_APPROVE",
			correlationID, map[string]any{"action_type": authz.ApprovalAction})
		return
	}
	incident := req.IncidentRef
	if incident == nil || strings.TrimSpace(*incident) == "" {
		if ref := authz.BreakGlassIncident(authority.Basis); ref != "" {
			incident = &ref
		}
	}

	condStrings := make([]string, len(conditions))
	for i, c := range conditions {
		condStrings[i] = string(c)
	}
	meta := h.commandMeta(r, correlationID, "EMERGENCY_APPROVE", id, session, reasonCode, req.Rationale, strings.Join(condStrings, ","),
		derefString(req.Scope), derefString(req.MaxImpact))
	ea, updated, created, err := h.store.CreateEmergencyApproval(r.Context(), domain.CreateEmergencyApprovalParams{
		WorkflowInstanceID: id, BreakGlassSessionID: session, ReasonCode: reasonCode, Rationale: strings.TrimSpace(req.Rationale),
		IncidentRef: incident, Scope: req.Scope, MaxImpact: req.MaxImpact, Conditions: conditions,
		ActorPrincipalID: principalID, Authority: authority, Meta: meta,
	})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "EmergencyApprove")
		return
	}
	resp := map[string]any{"emergency_approval": ea, "workflow_instance": updated, "decision_id": decisionIDFor(meta, created)}
	version := 0
	if updated != nil {
		version = updated.RowVersion
	}
	writeJSONWithETag(w, r, http.StatusOK, resp, version)
}

// ListEmergencyApprovals handles GET /v1/emergency-approvals.
func (h *Handler) ListEmergencyApprovals(w http.ResponseWriter, r *http.Request) {
	correlationID := r.Header.Get("X-Correlation-ID")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if !h.authorizeRead(w, r, nil, principalID, correlationID, "ListEmergencyApprovals") {
		return
	}
	q := r.URL.Query()
	filter := domain.ListEmergencyApprovalsFilter{TenantID: tenantScope, Limit: getIntQuery(r, "limit", 50)}
	for _, f := range []struct {
		key string
		dst **string
	}{{"workflow_instance_id", &filter.WorkflowInstanceID}, {"break_glass_session_id", &filter.BreakGlassSessionID}} {
		if v := strings.TrimSpace(q.Get(f.key)); v != "" {
			if !isValidUUID(v) {
				writeError(w, r, http.StatusBadRequest, "invalid_uuid", f.key+" must be a valid UUID", correlationID, nil)
				return
			}
			val := v
			*f.dst = &val
		}
	}
	if c := q.Get("cursor"); c != "" {
		cur, err := domain.DecodePaginationCursor(c)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, "invalid_cursor", "cursor is not valid", correlationID, nil)
			return
		}
		filter.Cursor = cur
	}
	items, next, err := h.store.ListEmergencyApprovals(r.Context(), tenantScope, filter)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "ListEmergencyApprovals")
		return
	}
	if items == nil {
		items = []*domain.EmergencyApproval{}
	}
	resp := map[string]any{"records": items}
	if next != nil {
		if s, err := domain.EncodePaginationCursor(next); err == nil {
			resp["next_cursor"] = s
		}
	}
	writeJSON(w, r, http.StatusOK, resp)
}

// GetEmergencyApproval handles GET /v1/emergency-approvals/{id}.
func (h *Handler) GetEmergencyApproval(w http.ResponseWriter, r *http.Request) {
	correlationID := r.Header.Get("X-Correlation-ID")
	id := chi.URLParam(r, "emergency_approval_id")
	if !isValidUUID(id) {
		writeError(w, r, http.StatusBadRequest, "invalid_uuid", "emergency_approval_id must be a valid UUID", correlationID, nil)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	if !h.authorizeRead(w, r, nil, principalID, correlationID, "GetEmergencyApproval") {
		return
	}
	ea, err := h.store.GetEmergencyApproval(r.Context(), id)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "GetEmergencyApproval")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, ea, ea.RowVersion)
}
