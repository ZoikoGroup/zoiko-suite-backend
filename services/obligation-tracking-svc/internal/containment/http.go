package containment

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"zoiko.io/obligation-tracking-svc/internal/middleware"
)

// Operator actions, registered deny-by-default by access-control-svc migration 000091.
const (
	ActionRequest = "CONTAINMENT_SWITCH_REQUEST"
	ActionApprove = "CONTAINMENT_SWITCH_APPROVE"
	ActionReview  = "CONTAINMENT_SWITCH_REVIEW"
	ActionRestore = "CONTAINMENT_SWITCH_RESTORE"
	ActionRead    = "CONTAINMENT_SWITCH_READ"
)

// ErrDenied is what an Authorize function returns for an explicit refusal; any other error means the decision could
// not be made, and that is refused too (503), never allowed.
var ErrDenied = errors.New("containment: authorization denied")

// Backend is the part of Store the HTTP API uses (an interface so handler tests need no database).
type Backend interface {
	Propose(ctx context.Context, req ProposeRequest, a Audit) (*Switch, error)
	Approve(ctx context.Context, id string, expected int64, a Audit) (*Switch, error)
	Cancel(ctx context.Context, id string, expected int64, a Audit) (*Switch, error)
	Review(ctx context.Context, id string, expected int64, evidenceRef, reviewRef string, a Audit) (*Switch, error)
	Restore(ctx context.Context, id string, expected int64, reconciliationRef string, a Audit) (*Switch, error)
	Get(ctx context.Context, id string) (*Switch, error)
	List(ctx context.Context, legalEntityID string) ([]Switch, error)
	History(ctx context.Context, id string) ([]AuditEntry, error)
}

var _ Backend = (*Store)(nil)

// API serves /v1/containment-switches. A zero API (no Backend) answers 503 containment_unavailable.
type API struct {
	Backend   Backend
	Authorize func(ctx context.Context, principalID, legalEntityID, action string) error
	// Publish is called after a change has committed, for services without a transactional outbox. May be nil.
	Publish func(ctx context.Context, eventType string, sw *Switch, a Audit)
}

func Routes(r chi.Router, api *API) {
	r.Route("/v1/containment-switches", func(r chi.Router) {
		r.Post("/", api.propose)
		r.Get("/", api.list)
		r.Get("/{id}", api.get)
		r.Get("/{id}/history", api.history)
		r.Post("/{id}/approve", api.approve)
		r.Post("/{id}/cancel", api.cancel)
		r.Post("/{id}/review", api.review)
		r.Post("/{id}/restore", api.restore)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeCoded(w http.ResponseWriter, c *Coded) {
	writeJSON(w, c.Status, map[string]string{"error": c.Msg, "code": c.Code})
}

// Refuse answers a command that a switch contains and reports whether it did. Call it after authorization and before the
// command's own checks. A nil guard is treated as unavailable, so a service that forgot to wire the guard fails closed.
func Refuse(w http.ResponseWriter, ctx context.Context, g Guard, legalEntityID string, class CommandClass) bool {
	var err error = ErrUnavailable
	if g != nil {
		err = g.Check(ctx, legalEntityID, class)
	}
	if err == nil {
		return false
	}
	var ce *ContainedError
	if errors.As(err, &ce) {
		if ce.Scope == ScopeTenantWide {
			writeJSON(w, http.StatusLocked, map[string]string{
				"error": "this tenant is contained by a tenant-wide emergency switch; every command class is refused until it is restored",
				"code":  "containment_active", "scope": ScopeTenantWide, "tenant_switch_id": ce.SwitchID, "command_class": string(ce.Class)})
			return true
		}
		writeJSON(w, http.StatusLocked, map[string]string{
			"error": "this command class is contained by an emergency switch; it is refused until the switch is restored",
			"code":  "containment_active", "switch_id": ce.SwitchID, "command_class": string(ce.Class)})
		return true
	}
	writeCoded(w, ErrUnavailable)
	return true
}

func (a *API) writeErr(w http.ResponseWriter, err error) {
	var c *Coded
	var cf *ConflictError
	switch {
	case errors.As(err, &c):
		writeCoded(w, c)
	case errors.As(err, &cf):
		writeJSON(w, http.StatusConflict, map[string]any{"error": cf.Error(), "code": "version_conflict", "expected_version": cf.Expected, "current_version": cf.Current})
	default:
		writeCoded(w, ErrUnavailable)
	}
}

// begin resolves principal and tenant and checks the backend is wired.
func (a *API) begin(w http.ResponseWriter, r *http.Request) (string, bool) {
	principal := r.Header.Get("X-Principal-Id")
	if principal == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "principal identity missing"})
		return "", false
	}
	if middleware.GetTenantID(r.Context()) == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "tenant scope missing"})
		return "", false
	}
	if a == nil || a.Backend == nil || a.Authorize == nil {
		writeCoded(w, ErrUnavailable)
		return "", false
	}
	return principal, true
}

func (a *API) authorize(w http.ResponseWriter, r *http.Request, principal, entity, action string) bool {
	if err := a.Authorize(r.Context(), principal, entity, action); err != nil {
		if errors.Is(err, ErrDenied) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		} else {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "authorization service unavailable"})
		}
		return false
	}
	return true
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body", "code": "validation_failed"})
		return false
	}
	return true
}

func (a *API) audit(r *http.Request, principal string) Audit {
	return Audit{ActorID: principal, CorrelationID: r.Header.Get("X-Correlation-ID")}
}

func (a *API) published(r *http.Request, eventType string, sw *Switch, au Audit) {
	if a.Publish != nil && sw != nil {
		a.Publish(r.Context(), eventType, sw, au)
	}
}

type proposeBody struct {
	LegalEntityID string       `json:"legal_entity_id"`
	CommandClass  CommandClass `json:"command_class"`
	Purpose       string       `json:"purpose"`
	ExpiresAt     time.Time    `json:"expires_at"`
}

func (a *API) propose(w http.ResponseWriter, r *http.Request) {
	principal, ok := a.begin(w, r)
	if !ok {
		return
	}
	var b proposeBody
	if !decode(w, r, &b) {
		return
	}
	if strings.TrimSpace(b.LegalEntityID) == "" {
		writeCoded(w, coded(400, "validation_failed", "legal_entity_id is required"))
		return
	}
	if !a.authorize(w, r, principal, b.LegalEntityID, ActionRequest) {
		return
	}
	au := a.audit(r, principal)
	sw, err := a.Backend.Propose(r.Context(), ProposeRequest(b), au)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	a.published(r, EventRequested, sw, au)
	writeJSON(w, http.StatusCreated, sw)
}

type versionBody struct {
	ExpectedVersion *int64 `json:"expected_version"`
}

type transition func(ctx context.Context, id string, expected int64, a Audit) (*Switch, error)

// command is the shared shape of approve and cancel: load (for the scope), authorize, change under expected_version.
func (a *API) command(w http.ResponseWriter, r *http.Request, action, eventType string, do transition) {
	principal, ok := a.begin(w, r)
	if !ok {
		return
	}
	var b versionBody
	if !decode(w, r, &b) {
		return
	}
	a.run(w, r, principal, action, eventType, b.ExpectedVersion, do)
}

func (a *API) run(w http.ResponseWriter, r *http.Request, principal, action, eventType string, expected *int64, do transition) {
	id := chi.URLParam(r, "id")
	cur, err := a.Backend.Get(r.Context(), id)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	if !a.authorize(w, r, principal, cur.LegalEntityID, action) {
		return
	}
	if expected == nil {
		writeCoded(w, ErrExpectedVersionRequired)
		return
	}
	au := a.audit(r, principal)
	sw, err := do(r.Context(), id, *expected, au)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	a.published(r, eventType, sw, au)
	writeJSON(w, http.StatusOK, sw)
}

func (a *API) approve(w http.ResponseWriter, r *http.Request) {
	a.command(w, r, ActionApprove, EventEngaged, func(ctx context.Context, id string, v int64, au Audit) (*Switch, error) {
		return a.Backend.Approve(ctx, id, v, au)
	})
}

func (a *API) cancel(w http.ResponseWriter, r *http.Request) {
	a.command(w, r, ActionRequest, EventCancelled, func(ctx context.Context, id string, v int64, au Audit) (*Switch, error) {
		return a.Backend.Cancel(ctx, id, v, au)
	})
}

func (a *API) review(w http.ResponseWriter, r *http.Request) {
	principal, ok := a.begin(w, r)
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
	a.run(w, r, principal, ActionReview, EventReviewed, b.ExpectedVersion, func(ctx context.Context, id string, v int64, au Audit) (*Switch, error) {
		return a.Backend.Review(ctx, id, v, b.EvidenceRef, b.ReviewRef, au)
	})
}

func (a *API) restore(w http.ResponseWriter, r *http.Request) {
	principal, ok := a.begin(w, r)
	if !ok {
		return
	}
	var b struct {
		ExpectedVersion   *int64 `json:"expected_version"`
		ReconciliationRef string `json:"reconciliation_ref"`
	}
	if !decode(w, r, &b) {
		return
	}
	a.run(w, r, principal, ActionRestore, EventRestored, b.ExpectedVersion, func(ctx context.Context, id string, v int64, au Audit) (*Switch, error) {
		return a.Backend.Restore(ctx, id, v, b.ReconciliationRef, au)
	})
}

func (a *API) get(w http.ResponseWriter, r *http.Request) {
	principal, ok := a.begin(w, r)
	if !ok {
		return
	}
	sw, err := a.Backend.Get(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		a.writeErr(w, err)
		return
	}
	if !a.authorize(w, r, principal, sw.LegalEntityID, ActionRead) {
		return
	}
	writeJSON(w, http.StatusOK, sw)
}

func (a *API) history(w http.ResponseWriter, r *http.Request) {
	principal, ok := a.begin(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "id")
	sw, err := a.Backend.Get(r.Context(), id)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	if !a.authorize(w, r, principal, sw.LegalEntityID, ActionRead) {
		return
	}
	h, err := a.Backend.History(r.Context(), id)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, h)
}

func (a *API) list(w http.ResponseWriter, r *http.Request) {
	principal, ok := a.begin(w, r)
	if !ok {
		return
	}
	entity := strings.TrimSpace(r.URL.Query().Get("legal_entity_id"))
	if entity == "" {
		writeCoded(w, coded(400, "validation_failed", "legal_entity_id is required"))
		return
	}
	if !a.authorize(w, r, principal, entity, ActionRead) {
		return
	}
	out, err := a.Backend.List(r.Context(), entity)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
