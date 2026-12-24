package containment

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"zoiko.io/obligation-tracking-svc/internal/middleware"
)

// Operator actions of the tenant-wide flow. PROPOSED permissions: registered deny-by-default by access-control-svc
// migration 000096 (a separate change). Per-entity CONTAINMENT_SWITCH_* actions never confer them.
const (
	ActionTenantRequest        = "CONTAINMENT_TENANT_WIDE_REQUEST"
	ActionTenantApprove        = "CONTAINMENT_TENANT_WIDE_APPROVE"
	ActionTenantReview         = "CONTAINMENT_TENANT_WIDE_REVIEW"
	ActionTenantRestoreApprove = "CONTAINMENT_TENANT_WIDE_RESTORE_APPROVE"
	ActionTenantRestore        = "CONTAINMENT_TENANT_WIDE_RESTORE"
	ActionTenantRead           = "CONTAINMENT_TENANT_WIDE_READ"
)

// TenantBackend is the part of Store the tenant-wide API uses (an interface so handler tests need no database).
type TenantBackend interface {
	TenantPropose(ctx context.Context, req TenantProposeRequest, a Audit) (*TenantSwitch, error)
	TenantApprove(ctx context.Context, id string, expected int64, confirmTenantID string, a Audit) (*TenantSwitch, error)
	TenantCancel(ctx context.Context, id string, expected int64, a Audit) (*TenantSwitch, error)
	TenantReview(ctx context.Context, id string, expected int64, evidenceRef, reviewRef string, a Audit) (*TenantSwitch, error)
	TenantRestoreApprove(ctx context.Context, id string, expected int64, confirmTenantID string, a Audit) (*TenantSwitch, error)
	TenantRestore(ctx context.Context, id string, expected int64, confirmTenantID, reconciliationRef string, a Audit) (*TenantSwitch, error)
	TenantGet(ctx context.Context, id string) (*TenantSwitch, error)
	TenantList(ctx context.Context) ([]TenantSwitch, error)
	TenantHistory(ctx context.Context, id string) ([]TenantAuditEntry, error)
}

var _ TenantBackend = (*Store)(nil)

// TenantAPI serves /v1/tenant-containment. A zero TenantAPI (no Backend or Authorize) answers 503 containment_unavailable.
// The routes are never gated by containment (a contained tenant must still be able to restore) and every one of them
// authorizes first: an authorization error that is not ErrDenied is 503, never allowed.
type TenantAPI struct {
	Backend TenantBackend
	// Authorize decides whether principalID may perform action on the tenant (scopeID is the tenant id: a tenant-level
	// scope, not a legal entity).
	Authorize func(ctx context.Context, principalID, scopeID, action string) error
}

func TenantRoutes(r chi.Router, api *TenantAPI) {
	r.Route("/v1/tenant-containment", func(r chi.Router) {
		r.Post("/", api.propose)
		r.Get("/", api.list)
		r.Get("/{id}", api.get)
		r.Get("/{id}/history", api.history)
		r.Post("/{id}/approve", api.approve)
		r.Post("/{id}/cancel", api.cancel)
		r.Post("/{id}/review", api.review)
		r.Post("/{id}/restore-approve", api.restoreApprove)
		r.Post("/{id}/restore", api.restore)
	})
}

// begin resolves principal and tenant, checks the API is wired, and authorizes the action on the tenant.
func (a *TenantAPI) begin(w http.ResponseWriter, r *http.Request, action string) (principal string, ok bool) {
	principal = r.Header.Get("X-Principal-Id")
	if principal == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "principal identity missing"})
		return "", false
	}
	tenant := middleware.GetTenantID(r.Context())
	if tenant == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "tenant scope missing"})
		return "", false
	}
	if a == nil || a.Backend == nil || a.Authorize == nil {
		writeCoded(w, ErrUnavailable)
		return "", false
	}
	if err := a.Authorize(r.Context(), principal, tenant, action); err != nil {
		if errors.Is(err, ErrDenied) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		} else {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "authorization service unavailable"})
		}
		return "", false
	}
	return principal, true
}

func (a *TenantAPI) writeErr(w http.ResponseWriter, err error) {
	(&API{}).writeErr(w, err)
}

func tenantAudit(r *http.Request, principal string) Audit {
	return Audit{ActorID: principal, CorrelationID: r.Header.Get("X-Correlation-ID")}
}

func (a *TenantAPI) propose(w http.ResponseWriter, r *http.Request) {
	principal, ok := a.begin(w, r, ActionTenantRequest)
	if !ok {
		return
	}
	var b TenantProposeRequest
	if !decode(w, r, &b) {
		return
	}
	sw, err := a.Backend.TenantPropose(r.Context(), b, tenantAudit(r, principal))
	if err != nil {
		a.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, sw)
}

// run is the shared tail of every transition: expected_version is mandatory, then the change is made under it.
func (a *TenantAPI) run(w http.ResponseWriter, r *http.Request, principal string, expected *int64, do func(ctx context.Context, id string, expected int64, au Audit) (*TenantSwitch, error)) {
	if expected == nil {
		writeCoded(w, ErrExpectedVersionRequired)
		return
	}
	sw, err := do(r.Context(), chi.URLParam(r, "id"), *expected, tenantAudit(r, principal))
	if err != nil {
		a.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sw)
}

type tenantConfirmBody struct {
	ExpectedVersion *int64 `json:"expected_version"`
	ConfirmTenantID string `json:"confirm_tenant_id"`
}

func (a *TenantAPI) approve(w http.ResponseWriter, r *http.Request) {
	principal, ok := a.begin(w, r, ActionTenantApprove)
	if !ok {
		return
	}
	var b tenantConfirmBody
	if !decode(w, r, &b) {
		return
	}
	a.run(w, r, principal, b.ExpectedVersion, func(ctx context.Context, id string, v int64, au Audit) (*TenantSwitch, error) {
		return a.Backend.TenantApprove(ctx, id, v, b.ConfirmTenantID, au)
	})
}

func (a *TenantAPI) restoreApprove(w http.ResponseWriter, r *http.Request) {
	principal, ok := a.begin(w, r, ActionTenantRestoreApprove)
	if !ok {
		return
	}
	var b tenantConfirmBody
	if !decode(w, r, &b) {
		return
	}
	a.run(w, r, principal, b.ExpectedVersion, func(ctx context.Context, id string, v int64, au Audit) (*TenantSwitch, error) {
		return a.Backend.TenantRestoreApprove(ctx, id, v, b.ConfirmTenantID, au)
	})
}

func (a *TenantAPI) cancel(w http.ResponseWriter, r *http.Request) {
	principal, ok := a.begin(w, r, ActionTenantRequest)
	if !ok {
		return
	}
	var b versionBody
	if !decode(w, r, &b) {
		return
	}
	a.run(w, r, principal, b.ExpectedVersion, func(ctx context.Context, id string, v int64, au Audit) (*TenantSwitch, error) {
		return a.Backend.TenantCancel(ctx, id, v, au)
	})
}

func (a *TenantAPI) review(w http.ResponseWriter, r *http.Request) {
	principal, ok := a.begin(w, r, ActionTenantReview)
	if !ok {
		return
	}
	var b struct {
		ExpectedVersion *int64 `json:"expected_version"`
		EvidenceRef     string `json:"evidence_ref"`
		ReviewRef       string `json:"review_ref"`
	}
	if !decode(w, r, &b) {
		return
	}
	a.run(w, r, principal, b.ExpectedVersion, func(ctx context.Context, id string, v int64, au Audit) (*TenantSwitch, error) {
		return a.Backend.TenantReview(ctx, id, v, b.EvidenceRef, b.ReviewRef, au)
	})
}

func (a *TenantAPI) restore(w http.ResponseWriter, r *http.Request) {
	principal, ok := a.begin(w, r, ActionTenantRestore)
	if !ok {
		return
	}
	var b struct {
		ExpectedVersion   *int64 `json:"expected_version"`
		ConfirmTenantID   string `json:"confirm_tenant_id"`
		ReconciliationRef string `json:"reconciliation_ref"`
	}
	if !decode(w, r, &b) {
		return
	}
	a.run(w, r, principal, b.ExpectedVersion, func(ctx context.Context, id string, v int64, au Audit) (*TenantSwitch, error) {
		return a.Backend.TenantRestore(ctx, id, v, b.ConfirmTenantID, b.ReconciliationRef, au)
	})
}

func (a *TenantAPI) get(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.begin(w, r, ActionTenantRead); !ok {
		return
	}
	sw, err := a.Backend.TenantGet(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		a.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sw)
}

func (a *TenantAPI) history(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.begin(w, r, ActionTenantRead); !ok {
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if _, err := a.Backend.TenantGet(r.Context(), id); err != nil {
		a.writeErr(w, err)
		return
	}
	h, err := a.Backend.TenantHistory(r.Context(), id)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, h)
}

func (a *TenantAPI) list(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.begin(w, r, ActionTenantRead); !ok {
		return
	}
	out, err := a.Backend.TenantList(r.Context())
	if err != nil {
		a.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
